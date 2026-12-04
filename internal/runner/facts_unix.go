//go:build !windows

package runner

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Facts of the regular file at the path, through links, its version taken first. false for a path that is no regular file or can't be
// looked at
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
