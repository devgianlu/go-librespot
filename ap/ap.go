package ap

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/dh"
	pb "github.com/devgianlu/go-librespot/proto/spotify"
	"golang.org/x/crypto/pbkdf2"
	"golang.org/x/exp/slices"
	"golang.org/x/net/proxy"
	"google.golang.org/protobuf/proto"
)

// The accesspoint pings the device about every pongAckInterval, at times a
// little later, and answers each Pong with a PongAck. pongAckMargin is the
// only slack for that lateness: a connection that has carried no PongAck for
// pongAckInterval+pongAckMargin, and that long since it was established, has
// gone silent.
const (
	pongAckInterval = 120 * time.Second
	pongAckMargin   = 20 * time.Second
)

// handshakeTimeout bounds the key exchange, challenge and authentication when the caller's
// context has no deadline: an accesspoint that stops answering mid-handshake would otherwise
// hold the connection until it drops it, minutes later.
var handshakeTimeout = 30 * time.Second

var ErrAccesspointClosed = errors.New("accesspoint closed")

type AccesspointLoginError struct {
	Message *pb.APLoginFailed
}

func (e *AccesspointLoginError) Error() string {
	return fmt.Sprintf("accesspoint login failed: %s %v", e.Message.ErrorCode.String(), e.Message.ErrorDescription)
}

// ConnID identifies one connection to the accesspoint. A reconnection replaces
// it with a connection of another ConnID.
type ConnID uint64

type Accesspoint struct {
	log librespot.Logger

	addr librespot.GetAddressFunc

	nonce    []byte
	deviceId string

	dh *dh.DiffieHellman

	conn    net.Conn
	encConn *shannonConn

	ctx    context.Context
	cancel context.CancelFunc

	done            chan struct{}
	closeOnce       sync.Once
	recvLoopOnce    sync.Once
	recvChans       map[PacketType][]chan Packet
	recvChansLock   sync.RWMutex
	lastPongAck     time.Time
	pongAckConn     ConnID
	lastPongAckLock sync.Mutex

	// connMu protects conn, encConn, connID, replaced, and welcome pointer state.
	connMu  sync.RWMutex
	connID  ConnID
	welcome *pb.APWelcome
	// replaced is closed when the connection connID is replaced.
	replaced chan struct{}
	// closedConn is the last connection this side closed, which recvLoop is
	// replacing unless the accesspoint is closing.
	closedConn atomic.Uint64
}

func NewAccesspoint(log librespot.Logger, addr librespot.GetAddressFunc, deviceId string) *Accesspoint {
	ctx, cancel := context.WithCancel(context.Background())
	return &Accesspoint{
		log:       log,
		addr:      addr,
		deviceId:  deviceId,
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
		recvChans: make(map[PacketType][]chan Packet),
	}
}

func (ap *Accesspoint) Done() <-chan struct{} {
	return ap.done
}

func (ap *Accesspoint) init(ctx context.Context) (err error) {
	// read 16 nonce bytes
	ap.nonce = make([]byte, 16)
	if _, err = rand.Read(ap.nonce); err != nil {
		return fmt.Errorf("failed reading random nonce: %w", err)
	}

	// init diffiehellman parameters
	if ap.dh, err = dh.NewDiffieHellman(); err != nil {
		return fmt.Errorf("failed initializing diffiehellman: %w", err)
	}

	// open connection to accesspoint
	attempts := 0
	for {
		attempts++
		ctx_, cancel := context.WithTimeout(ctx, time.Second*30)
		addr := ap.addr(ctx_)
		conn, err := proxy.Dial(ctx_, "tcp", addr)
		cancel()
		if err == nil {
			// we assign to ap.conn after because if Dial fails we'll have a nil ap.conn which we don't want
			ap.setConn(conn)
			ap.log.Debugf("connected to %s", addr)
			return nil
		} else if attempts >= 6 {
			// Only try a few times before giving up.
			return fmt.Errorf("failed to connect to AP %v: %w", addr, err)
		}
		// Try again with a different AP.
		ap.log.WithError(err).Warnf("failed to connect to AP %v, retrying with a different AP", addr)
	}
}

// setConn replaces the connection. Its caller holds connMu for writing.
func (ap *Accesspoint) setConn(conn net.Conn) {
	if ap.conn != nil {
		_ = ap.conn.Close()
	}
	if ap.replaced != nil {
		close(ap.replaced)
	}

	ap.conn = conn
	ap.connID++
	ap.replaced = make(chan struct{})
}

func (ap *Accesspoint) ConnectSpotifyToken(ctx context.Context, username, token string) error {
	creds := &pb.LoginCredentials{
		Typ:      pb.AuthenticationType_AUTHENTICATION_SPOTIFY_TOKEN.Enum(),
		AuthData: []byte(token),
	}
	// The device authorization flow's token response carries no username. Leave
	// the field unset in that case and let the accesspoint derive it from the
	// token, rather than sending an empty string.
	if username != "" {
		creds.Username = proto.String(username)
	}
	return ap.Connect(ctx, creds)
}

func (ap *Accesspoint) ConnectStored(ctx context.Context, username string, data []byte) error {
	return ap.Connect(ctx, &pb.LoginCredentials{
		Typ:      pb.AuthenticationType_AUTHENTICATION_STORED_SPOTIFY_CREDENTIALS.Enum(),
		Username: proto.String(username),
		AuthData: data,
	})
}

func (ap *Accesspoint) ConnectBlob(ctx context.Context, username string, encryptedBlob64 []byte) error {
	creds, err := decodeBlob(ap.deviceId, username, encryptedBlob64)
	if err != nil {
		return err
	}

	return ap.Connect(ctx, creds)
}

// decodeBlob decrypts and parses the credentials blob received through zeroconf.
// Its keys derive from public values, so the content is controlled by anyone on
// the network and none of its lengths can be trusted.
func decodeBlob(deviceId, username string, encryptedBlob64 []byte) (*pb.LoginCredentials, error) {
	encryptedBlob := make([]byte, base64.StdEncoding.DecodedLen(len(encryptedBlob64)))
	written, err := base64.StdEncoding.Decode(encryptedBlob, encryptedBlob64)
	if err != nil {
		return nil, fmt.Errorf("failed decoding encrypted blob: %w", err)
	}

	// ignore an incomplete last block, it cannot be decrypted
	encryptedBlob = encryptedBlob[:written-written%aes.BlockSize]

	secret := sha1.Sum([]byte(deviceId))
	baseKey := pbkdf2.Key(secret[:], []byte(username), 256, 20, sha1.New)

	key := make([]byte, 24)
	copy(key, func() []byte { sum := sha1.Sum(baseKey); return sum[:] }())
	binary.BigEndian.PutUint32(key[20:], 20)

	bc, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("failed initializing AES cipher: %w", err)
	}

	decryptedBlob := make([]byte, len(encryptedBlob))
	for i := 0; i < len(encryptedBlob); i += aes.BlockSize {
		bc.Decrypt(decryptedBlob[i:], encryptedBlob[i:])
	}

	for i := 0; i < len(decryptedBlob)-16; i++ {
		decryptedBlob[len(decryptedBlob)-i-1] ^= decryptedBlob[len(decryptedBlob)-i-17]
	}

	blob := bytes.NewReader(decryptedBlob)

	// discard first byte
	_, _ = blob.Seek(1, io.SeekCurrent)

	// discard some more bytes
	discardLen, err := binary.ReadUvarint(blob)
	if err != nil {
		return nil, fmt.Errorf("failed reading blob discard length: %w", err)
	} else if discardLen > uint64(blob.Len()) {
		return nil, fmt.Errorf("invalid blob discard length: %d", discardLen)
	}
	_, _ = blob.Seek(int64(discardLen), io.SeekCurrent)

	// discard another byte
	_, _ = blob.Seek(1, io.SeekCurrent)

	// read authentication type
	authTyp, err := binary.ReadUvarint(blob)
	if err != nil {
		return nil, fmt.Errorf("failed reading blob authentication type: %w", err)
	}

	// discard another byte
	_, _ = blob.Seek(1, io.SeekCurrent)

	// read auth data
	authDataLen, err := binary.ReadUvarint(blob)
	if err != nil {
		return nil, fmt.Errorf("failed reading blob auth data length: %w", err)
	} else if authDataLen > uint64(blob.Len()) {
		return nil, fmt.Errorf("invalid blob auth data length: %d", authDataLen)
	}

	authData := make([]byte, authDataLen)
	if _, err := io.ReadFull(blob, authData); err != nil {
		return nil, fmt.Errorf("failed reading blob auth data: %w", err)
	}

	return &pb.LoginCredentials{
		Typ:      pb.AuthenticationType(authTyp).Enum(),
		Username: proto.String(username),
		AuthData: authData,
	}, nil
}

func (ap *Accesspoint) Connect(ctx context.Context, creds *pb.LoginCredentials) error {
	ap.connMu.Lock()
	defer ap.connMu.Unlock()

	select {
	case <-ap.done:
		return ErrAccesspointClosed
	default:
	}

	return backoff.Retry(func() error {
		err := ap.connect(ctx, creds)
		if err != nil {
			ap.log.WithError(err).Warnf("failed connecting to accesspoint, retrying")
		}

		return err
	}, backoff.WithContext(backoff.WithMaxRetries(backoff.NewConstantBackOff(500*time.Millisecond), 5), ctx))
}

func (ap *Accesspoint) connect(ctx context.Context, creds *pb.LoginCredentials) error {
	if err := ap.init(ctx); err != nil {
		return err
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(handshakeTimeout)
	}
	_ = ap.conn.SetDeadline(deadline)
	defer func() { _ = ap.conn.SetDeadline(time.Time{}) }()

	// perform key exchange with diffiehellman
	exchangeData, err := ap.performKeyExchange()
	if err != nil {
		return fmt.Errorf("failed performing keyexchange: %w", err)
	}

	// solve challenge and complete connection
	if err := ap.solveChallenge(exchangeData); err != nil {
		return fmt.Errorf("failed solving challenge: %w", err)
	}

	// do authentication with credentials
	if err := ap.authenticate(ctx, creds); err != nil {
		return fmt.Errorf("failed authenticating: %w", err)
	}

	return nil
}

func (ap *Accesspoint) Close() {
	ap.closeOnce.Do(func() {
		close(ap.done)
		ap.closeConn()
		ap.cancel()
	})
}

func (ap *Accesspoint) Send(ctx context.Context, pktType PacketType, payload []byte) error {
	_, err := ap.SendConn(ctx, pktType, payload)
	return err
}

// SendConn is Send, and also returns the connection the packet was written to,
// for DropConn.
//
// A packet written to a connection this side has closed is sent again on its
// replacement: recvLoop takes connMu for the reconnection only once its read
// has failed, so a packet sent right after DropConn or closeConn would
// otherwise fail on the closed socket.
func (ap *Accesspoint) SendConn(ctx context.Context, pktType PacketType, payload []byte) (ConnID, error) {
	for {
		ap.connMu.RLock()
		select {
		case <-ap.done:
			ap.connMu.RUnlock()
			return 0, ErrAccesspointClosed
		default:
		}

		encConn, id, replaced := ap.encConn, ap.connID, ap.replaced
		ap.connMu.RUnlock()

		err := encConn.sendPacket(ctx, pktType, payload)
		if err == nil {
			return id, nil
		}

		select {
		case <-ap.done:
			return id, ErrAccesspointClosed
		default:
		}

		if id == 0 || ConnID(ap.closedConn.Load()) != id {
			return id, err
		}

		select {
		case <-replaced:
		case <-ap.done:
			return id, ErrAccesspointClosed
		case <-ctx.Done():
			return id, ctx.Err()
		}
	}
}

// DropConn closes the connection id when an answer expected on it did not
// come, so that it is replaced. It does nothing if that connection was already
// replaced, and never waits: only a connection in progress (Connect, or
// recvLoop's reconnection) holds connMu for writing, and it is already
// replacing the connection.
func (ap *Accesspoint) DropConn(id ConnID) {
	if !ap.connMu.TryRLock() {
		return
	}
	conn, current := ap.conn, ap.connID
	ap.connMu.RUnlock()

	if conn != nil && current == id {
		ap.closedConn.Store(uint64(id))
		_ = conn.Close()
	}
}

// recvChanSize buffers each receiver so that recvLoop can keep draining the
// socket while a consumer is busy. recvLoop is also the goroutine that answers
// pings and hands audio keys to the key provider, so a consumer that blocks it
// stalls key delivery to every other consumer — and a consumer waiting on a key
// then cannot make progress either.
const recvChanSize = 32

func (ap *Accesspoint) Receive(types ...PacketType) <-chan Packet {
	ch := make(chan Packet, recvChanSize)
	ap.connMu.RLock()
	select {
	case <-ap.done:
		ap.connMu.RUnlock()
		close(ch)
		return ch
	default:
	}

	ap.recvChansLock.Lock()
	for _, type_ := range types {
		ll, _ := ap.recvChans[type_]
		ll = append(ll, ch)
		ap.recvChans[type_] = ll
	}
	ap.recvChansLock.Unlock()

	// start the recv loop if necessary
	ap.startReceiving()
	ap.connMu.RUnlock()

	return ch
}

func (ap *Accesspoint) startReceiving() {
	ap.recvLoopOnce.Do(func() {
		ap.log.Tracef("starting accesspoint recv loop")
		ap.resetPongAckDeadline()
		go ap.pongAckTicker()
		go ap.recvLoop()
	})
}

func (ap *Accesspoint) recvLoop() {
loop:
	for {
		select {
		case <-ap.done:
			break loop
		default:
			// no need to hold the connMu since reconnection happens in this routine
			pkt, payload, err := ap.encConn.receivePacket(ap.ctx)
			if err != nil {
				select {
				case <-ap.done:
				default:
					ap.log.WithError(err).Errorf("failed receiving packet")
				}

				break loop
			}

			switch pkt {
			case PacketTypePing:
				// Not Send: recvLoop is what replaces a closed connection, so
				// it must not wait for that.
				if err := ap.encConn.sendPacket(ap.ctx, PacketTypePong, payload); err != nil {
					ap.log.WithError(err).Errorf("failed sending Pong packet")
					break loop
				}
			case PacketTypePongAck:
				ap.notePongAck()
				continue
			default:
				ap.recvChansLock.RLock()
				ll, _ := ap.recvChans[pkt]
				ap.recvChansLock.RUnlock()

				handled := false
				for _, ch := range ll {
					select {
					case ch <- Packet{Type: pkt, Payload: payload}:
					case <-ap.done:
						break loop
					}
					handled = true
				}

				if !handled {
					ap.log.Debugf("skipping packet %v, len: %d", pkt, len(payload))
				}
			}
		}
	}

	// always close as we might end up here because of application errors
	ap.closeConn()

	select {
	case <-ap.done:
	default:
		ap.connMu.Lock()
		if err := backoff.Retry(ap.reconnect, backoff.WithContext(backoff.NewExponentialBackOff(), ap.ctx)); err != nil {
			ap.log.WithError(err).Errorf("failed reconnecting accesspoint")
			ap.connMu.Unlock()

			// something went very wrong, give up
			ap.Close()
		} else {
			ap.connMu.Unlock()

			// reconnection was successful, do not close receivers
			return
		}
	}

	ap.recvChansLock.RLock()
	defer ap.recvChansLock.RUnlock()

	var closedChannels []chan Packet
	for _, ll := range ap.recvChans {
		for _, ch := range ll {
			// call close on each channel only once
			if !slices.Contains(closedChannels, ch) {
				closedChannels = append(closedChannels, ch)
				close(ch)
			}
		}
	}
}

func (ap *Accesspoint) pongAckTicker() {
	const timeout = pongAckInterval + pongAckMargin
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-ap.done:
			return
		case <-timer.C:
			conn, timePassed := ap.sinceLastPongAck()
			if timePassed < timeout {
				timer.Reset(timeout - timePassed)
				continue
			}

			ap.log.Errorf("did not receive last pong ack from accesspoint, %.0fs passed", timePassed.Seconds())

			// closing the connection should make the read on the "recvLoop" fail,
			// continue hoping for a new connection
			ap.DropConn(conn)
			timer.Reset(timeout)
		}
	}
}

func (ap *Accesspoint) reconnect() (err error) {
	if ap.welcome == nil {
		return backoff.Permanent(fmt.Errorf("cannot reconnect without APWelcome"))
	}

	if err = ap.connect(ap.ctx, &pb.LoginCredentials{
		Typ:      ap.welcome.ReusableAuthCredentialsType,
		Username: ap.welcome.CanonicalUsername,
		AuthData: ap.welcome.ReusableAuthCredentials,
	}); err != nil {
		return err
	}

	ap.resetPongAckDeadline()

	// if we are here the "recvLoop" has already died, restart it
	go ap.recvLoop()

	ap.log.Debugf("re-established accesspoint connection")
	return nil
}

// resetPongAckDeadline counts a new connection as a PongAck. Its caller holds
// connMu.
func (ap *Accesspoint) resetPongAckDeadline() {
	ap.lastPongAckLock.Lock()
	ap.lastPongAck = time.Now()
	ap.pongAckConn = ap.connID
	ap.lastPongAckLock.Unlock()
}

func (ap *Accesspoint) notePongAck() {
	ap.lastPongAckLock.Lock()
	ap.lastPongAck = time.Now()
	ap.lastPongAckLock.Unlock()
}

func (ap *Accesspoint) sinceLastPongAck() (ConnID, time.Duration) {
	ap.lastPongAckLock.Lock()
	defer ap.lastPongAckLock.Unlock()
	return ap.pongAckConn, time.Since(ap.lastPongAck)
}

func (ap *Accesspoint) closeConn() {
	ap.connMu.RLock()
	conn, id := ap.conn, ap.connID
	ap.connMu.RUnlock()

	if conn != nil {
		ap.closedConn.Store(uint64(id))
		_ = conn.Close()
	}
}

func (ap *Accesspoint) performKeyExchange() ([]byte, error) {
	// accumulate transferred data for challenge
	cc := &connAccumulator{Conn: ap.conn}

	var productFlags []pb.ProductFlags
	if librespot.VersionNumberString() == "dev" {
		productFlags = []pb.ProductFlags{pb.ProductFlags_PRODUCT_FLAG_DEV_BUILD}
	} else {
		productFlags = []pb.ProductFlags{pb.ProductFlags_PRODUCT_FLAG_NONE}
	}

	// send ClientHello message
	if err := writeMessage(cc, true, &pb.ClientHello{
		BuildInfo: &pb.BuildInfo{
			Product:      pb.Product_PRODUCT_CLIENT.Enum(),
			ProductFlags: productFlags,
			Platform:     librespot.GetPlatform().Enum(),
			Version:      proto.Uint64(librespot.SpotifyVersionCode),
		},
		CryptosuitesSupported: []pb.Cryptosuite{pb.Cryptosuite_CRYPTO_SUITE_SHANNON},
		ClientNonce:           ap.nonce,
		Padding:               []byte{0x1e},
		LoginCryptoHello: &pb.LoginCryptoHelloUnion{
			DiffieHellman: &pb.LoginCryptoDiffieHellmanHello{
				Gc:              ap.dh.PublicKeyBytes(),
				ServerKeysKnown: proto.Uint32(1),
			},
		},
	}); err != nil {
		return nil, fmt.Errorf("failed writing ClientHello message: %w", err)
	}

	// receive APResponseMessage message
	var apResponse pb.APResponseMessage
	if err := readMessage(cc, -1, &apResponse); err != nil {
		return nil, fmt.Errorf("failed reading APResponseMessage message: %w", err)
	}

	// verify signature
	if !verifySignature(apResponse.Challenge.LoginCryptoChallenge.DiffieHellman.Gs, apResponse.Challenge.LoginCryptoChallenge.DiffieHellman.GsSignature) {
		return nil, fmt.Errorf("failed verifying signature")
	}

	// exchange keys and compute shared secret
	ap.dh.Exchange(apResponse.Challenge.LoginCryptoChallenge.DiffieHellman.Gs)

	ap.log.Debugf("completed keyexchange")
	return cc.Dump(), nil
}

func (ap *Accesspoint) solveChallenge(exchangeData []byte) error {
	macData := make([]byte, 0, sha1.Size*5)

	mac := hmac.New(sha1.New, ap.dh.SharedSecretBytes())
	for i := byte(1); i < 6; i++ {
		mac.Reset()
		mac.Write(exchangeData)
		mac.Write([]byte{i})
		macData = mac.Sum(macData)
	}

	mac = hmac.New(sha1.New, macData[:20])
	mac.Write(exchangeData)

	if err := writeMessage(ap.conn, false, &pb.ClientResponsePlaintext{
		PowResponse:    &pb.PoWResponseUnion{},
		CryptoResponse: &pb.CryptoResponseUnion{},
		LoginCryptoResponse: &pb.LoginCryptoResponseUnion{
			DiffieHellman: &pb.LoginCryptoDiffieHellmanResponse{
				Hmac: mac.Sum(nil),
			},
		},
	}); err != nil {
		return fmt.Errorf("failed writing ClientResponsePlaintext message: %w", err)
	}

	// we are not sure if the challenge is actually completed, we check it in authenticate
	ap.encConn = newShannonConn(ap.conn, macData[20:52], macData[52:84])
	ap.log.Debug("completed challenge")
	return nil
}

func (ap *Accesspoint) authenticate(ctx context.Context, credentials *pb.LoginCredentials) error {
	if ap.encConn == nil {
		panic("accesspoint not connected")
	}

	// assemble ClientResponseEncrypted message
	payload, err := proto.Marshal(&pb.ClientResponseEncrypted{
		LoginCredentials: credentials,
		VersionString:    proto.String(librespot.VersionString()),
		SystemInfo: &pb.SystemInfo{
			Os:                      librespot.GetOS().Enum(),
			CpuFamily:               librespot.GetCpuFamily().Enum(),
			SystemInformationString: proto.String(librespot.SystemInfoString()),
			DeviceId:                proto.String(ap.deviceId),
		},
	})
	if err != nil {
		return fmt.Errorf("failed marshalling ClientResponseEncrypted message: %w", err)
	}

	// send Login packet
	if err := ap.encConn.sendPacket(ctx, PacketTypeLogin, payload); err != nil {
		return fmt.Errorf("failed sending Login packet: %w", err)
	}

	// check if we received an APResponseMessage from the challenge
	var challengeResp pb.APResponseMessage
	if peekBytes, err := ap.encConn.peekUnencrypted(9); err != nil {
		return fmt.Errorf("failed peeking unencrypted bytes: %w", err)
	} else if err = readMessage(bytes.NewReader(peekBytes), 9, &challengeResp); err == nil {
		return &AccesspointLoginError{Message: challengeResp.LoginFailed}
	}

	// receive APWelcome or AuthFailure
	recvPkt, recvPayload, err := ap.encConn.receivePacket(ctx)
	if err != nil {
		return fmt.Errorf("failed recevining Login response packet: %w", err)
	}

	if recvPkt == PacketTypeAPWelcome {
		var welcome pb.APWelcome
		if err := proto.Unmarshal(recvPayload, &welcome); err != nil {
			return fmt.Errorf("failed unmarshalling APWelcome message: %w", err)
		}

		ap.welcome = &welcome
		ap.log.WithField("username", librespot.ObfuscateUsername(*welcome.CanonicalUsername)).
			Infof("authenticated AP")

		return nil
	} else if recvPkt == PacketTypeAuthFailure {
		var loginFailed pb.APLoginFailed
		if err := proto.Unmarshal(recvPayload, &loginFailed); err != nil {
			return fmt.Errorf("failed unmarshalling APLoginFailed message: %w", err)
		}

		return &AccesspointLoginError{Message: &loginFailed}
	} else {
		return fmt.Errorf("unexpected command after Login packet: %x", recvPkt)
	}
}

func (ap *Accesspoint) Username() string {
	ap.connMu.RLock()
	defer ap.connMu.RUnlock()

	if ap.welcome == nil {
		panic("accesspoint not authenticated")
	}

	return *ap.welcome.CanonicalUsername
}

func (ap *Accesspoint) StoredCredentials() []byte {
	ap.connMu.RLock()
	defer ap.connMu.RUnlock()

	if ap.welcome == nil {
		panic("accesspoint not authenticated")
	}

	return ap.welcome.ReusableAuthCredentials
}
