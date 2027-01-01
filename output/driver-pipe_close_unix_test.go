//go:build test_unit && !windows

package output

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"os"
	"syscall"
	"testing"
	"time"
)

// endlessReader always returns a full buffer of samples.
type endlessReader struct{}

func (endlessReader) Read(p []float32) (int, error) {
	for i := range p {
		p[i] = 0.5
	}
	return len(p), nil
}

func TestPipeOutputCloseWithFullPipe(t *testing.T) {
	path := mkfifo(t)

	// Open the reader but never read, so the FIFO fills up and the output
	// loop cannot finish writing to it.
	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("failed opening FIFO for reading: %v", err)
	}
	defer reader.Close()

	opts := pipeOutputOptions(path, false)
	opts.Reader = endlessReader{}
	out, err := newPipeOutput(opts)
	if err != nil {
		t.Fatalf("newPipeOutput: %v", err)
	}

	// Give the loop time to fill the pipe.
	time.Sleep(300 * time.Millisecond)

	closed := make(chan struct{})
	go func() {
		_ = out.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close blocked while the pipe output was stuck writing to a full FIFO")
	}
}

// chunkReader yields data in 4096-sample chunks and then reports EOF.
type chunkReader struct {
	data []float32
}

func (r *chunkReader) Read(p []float32) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), 4096)], r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestPipeOutputWritesAllSamplesThroughFullPipe(t *testing.T) {
	path := mkfifo(t)

	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("failed opening FIFO for reading: %v", err)
	}
	defer reader.Close()

	// More samples than the FIFO can hold (65536 bytes, 16384 s32 samples),
	// so the writer has to wait for the reader several times.
	samples := make([]float32, 100000)
	want := make([]byte, 4*len(samples))
	for i := range samples {
		samples[i] = float32(i%2000)/2000 - 0.5
		binary.LittleEndian.PutUint32(want[i*4:], math.Float32bits(samples[i]))
	}

	opts := pipeOutputOptions(path, false)
	opts.Reader = &chunkReader{data: samples}
	opts.OutputPipeFormat = "f32le"
	opts.InitialVolume = 1
	out, err := newPipeOutput(opts)
	if err != nil {
		t.Fatalf("newPipeOutput: %v", err)
	}
	defer out.Close()

	// Let the FIFO fill up before the reader starts draining it.
	time.Sleep(200 * time.Millisecond)

	got := make(chan []byte, 1)
	go func() {
		var buf bytes.Buffer
		b := make([]byte, 3000)
		for buf.Len() < len(want) {
			n, err := reader.Read(b)
			buf.Write(b[:n])
			if err != nil && err != syscall.EAGAIN {
				break
			}
			if n == 0 {
				time.Sleep(5 * time.Millisecond)
			}
		}
		got <- buf.Bytes()
	}()

	select {
	case b := <-got:
		if !bytes.Equal(b, want) {
			t.Fatalf("pipe delivered %d bytes that differ from the %d bytes written", len(b), len(want))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out reading samples from the pipe")
	}
}
