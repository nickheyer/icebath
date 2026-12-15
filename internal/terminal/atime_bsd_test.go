//go:build darwin || freebsd || openbsd || netbsd || dragonfly

package terminal

import (
	"io/fs"
	"syscall"
	"time"
)

func fileAtime(info fs.FileInfo) (time.Time, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	sec, nsec := st.Atimespec.Unix()
	return time.Unix(sec, nsec), true
}
