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

func TestFloatLeToS16LeSaturates(t *testing.T) {
	in := []float32{-1.25, -1, 1, 1.25}
	want := []int16{math.MinInt16, math.MinInt16, math.MaxInt16, math.MaxInt16}

	got := floatLeToS16Le(in)
	for i, f := range in {
		if int16(got[i]) != want[i] {
			t.Errorf("sample %g: got %d, want %d", f, got[i], want[i])
		}
	}
}

func TestFloatLeToS16LePreserves16BitSamples(t *testing.T) {
	var in []float32
	for s := math.MinInt16; s <= math.MaxInt16; s++ {
		in = append(in, float32(s)/(1<<15))
	}

	for i, got := range floatLeToS16Le(in) {
		if want := int16(math.MinInt16 + i); int16(got) != want {
			t.Fatalf("sample %g: got %d, want %d", in[i], got, want)
		}
	}
}
