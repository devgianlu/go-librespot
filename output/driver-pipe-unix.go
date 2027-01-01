//go:build !windows

package output

import (
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
)

func newPipeOutput(opts *NewOutputOptions) (out *pipeOutput, err error) {
	out = &pipeOutput{
		reader:         opts.Reader,
		volume:         opts.InitialVolume,
		err:            make(chan error, 2),
		externalVolume: opts.ExternalVolume,
		volumeUpdate:   opts.VolumeUpdate,
	}

	out.cond = sync.NewCond(&out.lock)

	out.transform, err = newPipeTransform(opts.OutputPipeFormat)
	if err != nil {
		return nil, err
	}

	// Open the FIFO for writing. When not waiting for a reader, open it as
	// non-blocking to cause an error if there is no reader. When waiting for a
	// reader (e.g. snapcast with dryout), the blocking open will wait until a
	// reader connects.
	flags := os.O_WRONLY
	if !opts.OutputPipeWaitForReader {
		flags |= syscall.O_NONBLOCK
	}

	out.file, err = os.OpenFile(opts.OutputPipe, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to open fifo: %w", err)
	}

	// Keep the FIFO non-blocking so a write reports EAGAIN instead of blocking
	// while the reader has stopped draining it; writePipe waits and retries.
	// Use the raw connection because (*os.File).Fd would switch it back to
	// blocking mode. When waiting for a reader the FIFO was opened blocking.
	raw, err := out.file.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("failed to get fifo fd: %w", err)
	}
	var nbErr error
	if err := raw.Control(func(fd uintptr) {
		nbErr = syscall.SetNonblock(int(fd), true)
	}); err != nil {
		return nil, fmt.Errorf("failed to set non-blocking mode on fifo: %w", err)
	} else if nbErr != nil {
		return nil, fmt.Errorf("failed to set non-blocking mode on fifo: %w", nbErr)
	}

	go out.outputLoop()

	return out, nil
}

// pipeWriteRetry is how long writePipe waits before retrying a write that the
// FIFO could not accept because it is full.
const pipeWriteRetry = 50 * time.Millisecond

// writePipe writes b to the FIFO, which is in non-blocking mode. It is called
// with out.lock held and returns with it held. While the FIFO is full it drops
// the lock and waits, so Close, Pause and Resume are not blocked by a reader
// that stopped draining the pipe, and it gives up once the output is closed.
//
// The write goes through SyscallConn so that a full FIFO reports EAGAIN
// instead of parking in the runtime poller, and so that Close does not wait
// for a pending write.
func (out *pipeOutput) writePipe(b []byte) error {
	raw, err := out.file.SyscallConn()
	if err != nil {
		return err
	}

	for len(b) > 0 {
		var n int
		var werr error
		if err := raw.Write(func(fd uintptr) bool {
			n, werr = syscall.Write(int(fd), b)
			return true
		}); err != nil {
			return err
		}

		if n > 0 {
			b = b[n:]
		}
		if werr == nil || werr == syscall.EINTR {
			continue
		}
		if werr != syscall.EAGAIN || out.closed {
			return &os.PathError{Op: "write", Path: out.file.Name(), Err: werr}
		}

		out.lock.Unlock()
		time.Sleep(pipeWriteRetry)
		out.lock.Lock()

		if out.closed {
			return nil
		}
	}

	return nil
}
