//go:build test_unit && cgo && !android && !darwin && !js && !windows && !nintendosdk

package output

import (
	"math"
	"testing"
)

func TestFloatLeToS32Le(t *testing.T) {
	belowOne := math.Nextafter32(1, 0)
	in := []float32{-1.25, -1, -belowOne, -0.5, 0, 0.5, belowOne, 1, 1.25}
	want := []int32{
		math.MinInt32, math.MinInt32, math.MinInt32 + 128,
		-1 << 30, 0, 1 << 30,
		math.MaxInt32 - 127, math.MaxInt32, math.MaxInt32,
	}

	got := floatLeToS32Le(in)
	for i, f := range in {
		if int32(got[i]) != want[i] {
			t.Errorf("sample %g: got %d, want %d", f, got[i], want[i])
		}
	}
}
