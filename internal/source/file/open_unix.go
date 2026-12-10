//go:build unix

package file

import (
	"os"
	"syscall"
)

// O_NONBLOCK lets Read inspect and reject a FIFO even when no writer is present.
func openPath(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
