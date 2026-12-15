//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package terminal

import (
	"io/fs"
	"time"
)

func fileAtime(fs.FileInfo) (time.Time, bool) {
	return time.Time{}, false
}
