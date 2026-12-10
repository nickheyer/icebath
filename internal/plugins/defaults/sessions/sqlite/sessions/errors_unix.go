//go:build !windows

package sessions

import (
	"errors"
	"syscall"
)

// systemFull reports whether err is a disk-space exhaustion error (ENOSPC) or disk quota exceeded error (EDQUOT).
func systemFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
