//go:build test_unit

package daemon

import (
	"errors"
	"fmt"
	"testing"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/ap"
	"github.com/devgianlu/go-librespot/login5"
	pb "github.com/devgianlu/go-librespot/proto/spotify"
	login5pb "github.com/devgianlu/go-librespot/proto/spotify/login5/v3"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Only Spotify refusing the credentials themselves counts as a rejection:
// anything that may pass, such as an outage or a rate limit, must not cost
// the device its stored credentials.
func TestRejectedCredentials(t *testing.T) {
	wrap := func(err error) error {
		// the way session.NewSessionFromOptions and newAppPlayer pass it on
		return fmt.Errorf("failed authenticating with login5: %w", err)
	}
	apErr := func(code pb.ErrorCode) error {
		return &ap.AccesspointLoginError{Message: &pb.APLoginFailed{ErrorCode: &code}}
	}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"login5 invalid credentials", wrap(&login5.LoginError{Code: login5pb.LoginError_INVALID_CREDENTIALS}), true},
		{"accesspoint bad credentials", fmt.Errorf("failed connecting to accesspoint: %w", apErr(pb.ErrorCode_BadCredentials)), true},
		{"login5 try again later", wrap(&login5.LoginError{Code: login5pb.LoginError_TRY_AGAIN_LATER}), false},
		{"login5 too many attempts", wrap(&login5.LoginError{Code: login5pb.LoginError_TOO_MANY_ATTEMPTS}), false},
		{"login5 http error", wrap(&login5.HTTPError{StatusCode: 503}), false},
		{"accesspoint try another", apErr(pb.ErrorCode_TryAnotherAP), false},
		{"accesspoint without message", &ap.AccesspointLoginError{}, false},
		{"network error", errors.New("dial tcp: connection refused"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, rejectedCredentials(tt.err))
		})
	}
}

// Forgetting the credentials saves the state without them, and leaves the
// rest of it alone.
func TestForgetCredentials(t *testing.T) {
	volume := uint32(1234)
	state := &librespot.AppState{DeviceId: "device", LastVolume: &volume}
	state.Credentials.Username = "user"
	state.Credentials.Data = []byte("stored")

	store := librespot.NewMockStateStore(t)
	store.EXPECT().Save(mock.Anything).RunAndReturn(func(s *librespot.AppState) error {
		require.Empty(t, s.Credentials.Username)
		require.Empty(t, s.Credentials.Data)
		require.Equal(t, "device", s.DeviceId)
		require.Equal(t, volume, *s.LastVolume)
		return nil
	}).Once()

	app := &App{log: &librespot.NullLogger{}, stateStore: store, state: state}
	require.NoError(t, app.forgetCredentials())
}
