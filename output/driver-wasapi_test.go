//go:build windows && test_unit

package output

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

type silenceReader struct{}

func (silenceReader) Read(p []float32) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestWasapiRequiresReader(t *testing.T) {
	_, err := NewOutput(&NewOutputOptions{
		Backend:      "wasapi",
		SampleRate:   44100,
		ChannelCount: 2,
	})
	if err == nil || !strings.Contains(err.Error(), "reader") {
		t.Fatalf("error = %v, want reader required", err)
	}
}

func TestWasapiDefaultDevice(t *testing.T) {
	out, err := NewOutput(&NewOutputOptions{
		Backend:      "wasapi",
		Reader:       silenceReader{},
		SampleRate:   44100,
		ChannelCount: 2,
		VolumeUpdate: make(chan float32, 1),
	})
	if err != nil {
		t.Skipf("no usable default audio endpoint: %v", err)
	}
	defer func() { _ = out.Close() }()

	if err := out.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := out.Drop(); err != nil {
		t.Fatalf("Drop while paused: %v", err)
	}
	if delay, err := out.DelayMs(); err != nil {
		t.Fatalf("DelayMs: %v", err)
	} else if delay != 0 {
		t.Fatalf("DelayMs while paused = %d, want 0", delay)
	}
	if err := out.Resume(); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := out.Drop(); err != nil {
		t.Fatalf("Drop while playing: %v", err)
	}
	out.SetVolume(0.5)
}

type constantReader float32

func (r constantReader) Read(p []float32) (int, error) {
	for i := range p {
		p[i] = float32(r)
	}
	return len(p), nil
}

func TestWasapiWriteAppliesVolume(t *testing.T) {
	const frames, channels = 4, 2

	for _, tc := range []struct {
		name     string
		external bool
		want     float32
	}{
		{"internal volume", false, 0.125},
		{"external volume", true, 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := make([]float32, frames*channels)
			var released uint32

			client := &iAudioClient{vtbl: &iAudioClientVtbl{
				getCurrentPadding: windows.NewCallback(func(_ *iAudioClient, padding *uint32) uintptr {
					*padding = 0
					return 0
				}),
			}}
			render := &iAudioRenderClient{vtbl: &iAudioRenderClientVtbl{
				getBuffer: windows.NewCallback(func(_ *iAudioRenderClient, _ uint32, buf **float32) uintptr {
					*buf = &device[0]
					return 0
				}),
				releaseBuffer: windows.NewCallback(func(_ *iAudioRenderClient, n uint32, _ uint32) uintptr {
					released += n
					return 0
				}),
			}}

			out := &wasapiOutput{
				channels:       channels,
				reader:         constantReader(0.5),
				client:         client,
				render:         render,
				bufFrames:      frames,
				volume:         0.5,
				externalVolume: tc.external,
			}
			if err := out.write(); err != nil {
				t.Fatalf("write: %v", err)
			}

			if released != frames {
				t.Errorf("released %d frames, want %d", released, frames)
			}
			for i, got := range device {
				if got != tc.want {
					t.Errorf("sample %d = %g, want %g", i, got, tc.want)
				}
			}
		})
	}
}
