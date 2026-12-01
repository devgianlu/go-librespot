//go:build test_unit

package daemon

import (
	"testing"
	"time"
)

func TestKeyRefusalsBackOffOnceTheyRunOn(t *testing.T) {
	want := []time.Duration{
		0,                // no refusal yet
		0,                // a gated track is ordinary
		0,                // so is a second one
		time.Second,      // a third in a row looks like throttling
		2 * time.Second,  //
		4 * time.Second,  //
		8 * time.Second,  //
		16 * time.Second, //
		16 * time.Second, // capped from here on
		16 * time.Second,
	}
	for refusals, w := range want {
		if got := keyRefusalBackoff(refusals); got != w {
			t.Errorf("keyRefusalBackoff(%d) = %s, want %s", refusals, got, w)
		}
	}
	if got := keyRefusalBackoff(1000); got != keyRefusalBackoffMax {
		t.Errorf("keyRefusalBackoff(1000) = %s, want %s", got, keyRefusalBackoffMax)
	}
}
