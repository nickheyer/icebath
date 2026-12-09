//go:build windows

package sessions

import (
	"errors"

	"golang.org/x/sys/windows"
)

// retriedRemoval reports whether a removal that failed with err is worth trying again in a moment. Windows refuses to remove a file while
// a handle to it is open, and it keeps the handle of a SQLite connection that just closed for a few ticks of its scheduler, so a removal
// right after the close can fail with a sharing violation or a denied access that clears on its own
func retriedRemoval(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
