//go:build !windows

package detect

import (
	"os"
	"slices"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// heldOpen reports whether this process already holds the regular file at path open, as a live database connection does. POSIX
// record locks belong to the process, so opening and closing another descriptor on that file would drop the connection's locks;
// such a file is never read.
func heldOpen(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	descriptors, listed := sqlitex.OwnDescriptors()
	if !listed {
		return false
	}
	return slices.ContainsFunc(descriptors, func(d sqlitex.Descriptor) bool { return d.Dev == uint64(st.Dev) && d.Ino == uint64(st.Ino) })
}
