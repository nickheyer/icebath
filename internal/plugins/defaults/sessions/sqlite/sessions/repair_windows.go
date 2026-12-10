//go:build windows

package sessions

import (
	"errors"

	"golang.org/x/sys/windows"
)

// retriedRemoval reports whether a failed file removal should be retried after a short wait.
// Windows returns sharing violations or access denied while recently closed SQLite handles drain.
func retriedRemoval(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
