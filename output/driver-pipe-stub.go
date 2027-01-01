//go:build windows

package output

import (
	"fmt"
)

func newPipeOutput(opts *NewOutputOptions) (Output, error) {
	return nil, fmt.Errorf("pipe output is not supported on Windows")
}

// writePipe is never called on Windows, where the pipe output is unsupported.
func (out *pipeOutput) writePipe(b []byte) error {
	_, err := out.file.Write(b)
	return err
}
