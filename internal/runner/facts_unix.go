//go:build !windows

package runner

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// factsOf returns metadata for the regular file at path (following symlinks), or false if missing or not a regular file.
func factsOf(path string) (facts, bool) {
	version, settled := fsx.Settled(path)
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, &st)
	}
	if err != nil || version == "" || uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		return facts{}, false
	}
	return facts{version: version, settled: settled, modified: time.Unix(0, st.Mtim.Nano())}, true
}
