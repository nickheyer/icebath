//go:build windows

package sessions

import (
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Windows disk-full and quota errors classify as CauseDisk, while access-denied does not.
func TestSystemFullMeansNoSpaceOrNoQuota(t *testing.T) {
	t.Parallel()
	for _, errno := range []syscall.Errno{windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL, windows.ERROR_DISK_QUOTA_EXCEEDED} {
		err := &os.PathError{Op: "write", Path: `C:\data\sessions.db-wal`, Err: errno}
		if !systemFull(err) || !diskFull(err) {
			t.Errorf("%v not classified as disk full", err)
		}
		if got := classify(err); got != fault.CauseDisk {
			t.Errorf("classify(%v) = %s, want %s", err, got, fault.CauseDisk)
		}
	}
	denied := &os.PathError{Op: "write", Path: `C:\data\sessions.db-wal`, Err: windows.ERROR_ACCESS_DENIED}
	if systemFull(denied) || diskFull(denied) {
		t.Errorf("%v unexpectedly classified as disk full", denied)
	}
}
