//go:build test_unit

package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAutoplayContextUri(t *testing.T) {
	recent := []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222"}

	for _, tc := range []struct {
		name    string
		context string
		recent  []string
		want    string
		ok      bool
	}{
		{"an album carries on from itself", "spotify:album:4m2880jivSbbyEGAKfITCa", recent, "spotify:album:4m2880jivSbbyEGAKfITCa", true},
		{"a playlist carries on from itself", "spotify:playlist:37i9dQZF1DXcBWIGoYBM5M", recent, "spotify:playlist:37i9dQZF1DXcBWIGoYBM5M", true},
		{"a station carries on from its last track", "spotify:station:track:5sfTya6OQoW2rDLKSVT2Qk", recent, "spotify:track:2222222222222222222222", true},
		{"a station seeded by an artist too", "spotify:station:artist:0cmWgDlu9CwTgxPhf403hb", recent, "spotify:track:2222222222222222222222", true},
		{"a station with nothing played stops", "spotify:station:track:5sfTya6OQoW2rDLKSVT2Qk", nil, "", false},
		{"a station ending on an episode stops", "spotify:station:track:5sfTya6OQoW2rDLKSVT2Qk", []string{"spotify:episode:3333333333333333333333"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := autoplayContextUri(tc.context, tc.recent)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

// A station that runs out asks autoplay for a station of its last track, where
// it used to stop.
func TestAdvanceToCarriesOnFromAStation(t *testing.T) {
	p := newTestAppPlayer(t)
	p.app.cfg = &Config{}
	p.state.player.ContextUri = "spotify:station:track:5sfTya6OQoW2rDLKSVT2Qk"

	called := false
	p.advanceTo(false, []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222"}, false, 0,
		func(bool, error) { called = true })

	require.False(t, called, "stopped instead of resolving a station")
	require.Equal(t, []string{"resolve station for spotify:track:2222222222222222222222"}, queuedNames(p.loader))
}

// With autoplay disabled a station still stops when it runs out.
func TestAdvanceToStopsAStationWithoutAutoplay(t *testing.T) {
	p := newTestAppPlayer(t)
	p.app.cfg = &Config{DisableAutoplay: true}
	p.state.player.ContextUri = "spotify:station:track:5sfTya6OQoW2rDLKSVT2Qk"

	p.advanceTo(false, []string{"spotify:track:2222222222222222222222"}, false, 0, func(bool, error) {})

	for _, name := range queuedNames(p.loader) {
		require.NotContains(t, name, "resolve station")
	}
}
