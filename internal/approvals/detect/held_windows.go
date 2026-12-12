//go:build windows

package detect

import (
	"os"
	"syscall"
)

// heldOpen reports false on Windows, where file locks belong to the handle that took them, so reading a file another handle of this
// process holds open cannot drop them.
func heldOpen(string) bool { return false }

// openScript opens path for readScript, and done closes it: closing a handle on Windows releases only the locks that handle took.
func openScript(path string) (*os.File, func(head []byte), error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	return f, func([]byte) { f.Close() }, nil
}
