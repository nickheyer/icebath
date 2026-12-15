//go:build windows

package terminal

import (
	"io/fs"
	"syscall"
	"time"
)

func fileAtime(info fs.FileInfo) (time.Time, bool) {
	st, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(0, st.LastAccessTime.Nanoseconds()), true
}
