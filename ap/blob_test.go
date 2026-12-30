//go:build test_unit

package ap

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"math"
	"testing"

	librespot "github.com/devgianlu/go-librespot"
	pb "github.com/devgianlu/go-librespot/proto/spotify"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/pbkdf2"
)

const (
	testBlobDeviceId = "0123456789abcdef0123456789abcdef01234567"
	testBlobUsername = "someone"
)

// blobPlaintext lays out a blob, with declaredLen as the auth data length
// whatever the actual length of authData, and pads it to whole blocks.
func blobPlaintext(typ pb.AuthenticationType, declaredLen uint64, authData []byte) []byte {
	plain := []byte{'I'}
	plain = binary.AppendUvarint(plain, uint64(len(testBlobUsername)))
	plain = append(plain, testBlobUsername...)
	plain = append(plain, 'P')
	plain = binary.AppendUvarint(plain, uint64(typ))
	plain = append(plain, 'Q')
	plain = binary.AppendUvarint(plain, declaredLen)
	plain = append(plain, authData...)
	return append(plain, make([]byte, (aes.BlockSize-len(plain)%aes.BlockSize)%aes.BlockSize)...)
}

// encryptBlob encrypts a blob as the Spotify app does, appending tail to the
// ciphertext.
func encryptBlob(t *testing.T, plain, tail []byte) []byte {
	t.Helper()

	secret := sha1.Sum([]byte(testBlobDeviceId))
	baseKey := sha1.Sum(pbkdf2.Key(secret[:], []byte(testBlobUsername), 256, 20, sha1.New))
	bc, err := aes.NewCipher(binary.BigEndian.AppendUint32(baseKey[:], 20))
	require.NoError(t, err)

	encrypted := bytes.Clone(plain)
	for i := aes.BlockSize; i < len(encrypted); i++ {
		encrypted[i] ^= encrypted[i-aes.BlockSize]
	}
	for i := 0; i < len(encrypted); i += aes.BlockSize {
		bc.Encrypt(encrypted[i:], encrypted[i:])
	}

	return []byte(base64.StdEncoding.EncodeToString(append(encrypted, tail...)))
}

// Anyone on the network can hand the device a blob of their choosing.
func TestConnectBlobRejectsMalformedBlobs(t *testing.T) {
	const typ = pb.AuthenticationType_AUTHENTICATION_STORED_SPOTIFY_CREDENTIALS

	hugeDiscard := binary.AppendUvarint([]byte{'I'}, math.MaxUint64)
	hugeDiscard = append(hugeDiscard, make([]byte, 2*aes.BlockSize-len(hugeDiscard))...)

	for name, blob := range map[string][]byte{
		"not base64":                 []byte("!!!!"),
		"empty":                      {},
		"shorter than a block":       encryptBlob(t, nil, make([]byte, 15)),
		"username length too large":  encryptBlob(t, hugeDiscard, nil),
		"auth data length too large": encryptBlob(t, blobPlaintext(typ, math.MaxUint64, nil), nil),
		"auth data length past end":  encryptBlob(t, blobPlaintext(typ, 64, []byte("secret")), nil),
		"auth data in partial block": encryptBlob(t, blobPlaintext(typ, 40, make([]byte, 35)), make([]byte, 15)),
	} {
		t.Run(name, func(t *testing.T) {
			dialed := false
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ap := NewAccesspoint(&librespot.NullLogger{}, func(context.Context) string {
				dialed = true
				cancel()
				return "127.0.0.1:0"
			}, testBlobDeviceId)
			defer ap.Close()

			require.NotPanics(t, func() {
				require.Error(t, ap.ConnectBlob(ctx, testBlobUsername, blob))
			})
			require.False(t, dialed, "a malformed blob must not reach the accesspoint")
		})
	}
}

func TestDecodeBlob(t *testing.T) {
	const typ = pb.AuthenticationType_AUTHENTICATION_STORED_SPOTIFY_CREDENTIALS

	// Long enough for its length to take a two byte varint.
	authData := bytes.Repeat([]byte("secret"), 30)
	plain := blobPlaintext(typ, uint64(len(authData)), authData)

	for name, tail := range map[string][]byte{
		"whole blocks":                nil,
		"one trailing byte":           make([]byte, 1),
		"incomplete trailing block":   make([]byte, 2),
		"trailing block minus a byte": make([]byte, 15),
	} {
		t.Run(name, func(t *testing.T) {
			creds, err := decodeBlob(testBlobDeviceId, testBlobUsername, encryptBlob(t, plain, tail))
			require.NoError(t, err)
			require.Equal(t, typ, creds.GetTyp())
			require.Equal(t, testBlobUsername, creds.GetUsername())
			require.Equal(t, authData, creds.GetAuthData())
		})
	}
}

func FuzzDecodeBlob(f *testing.F) {
	f.Add([]byte(nil))
	f.Add(make([]byte, 15))
	f.Add(make([]byte, 64))
	f.Fuzz(func(t *testing.T, encrypted []byte) {
		_, _ = decodeBlob(testBlobDeviceId, testBlobUsername, []byte(base64.StdEncoding.EncodeToString(encrypted)))
	})
}
