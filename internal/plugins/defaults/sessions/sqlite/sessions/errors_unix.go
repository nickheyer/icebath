//go:build !windows

package sessions

import (
	"errors"
	"syscall"
)

// systemFull reports whether err holds the system's own error for a disk with no space left, ENOSPC, or for a user quota that is used up,
// EDQUOT, which is a full disk for that user
func systemFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
