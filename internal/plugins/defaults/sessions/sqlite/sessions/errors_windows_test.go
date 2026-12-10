//go:build windows

package sessions

import (
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The system's errors for a full disk, a full disk behind a handle and a used up quota are a full disk in the disk bucket, and a refused
// access is neither
func TestSystemFullMeansNoSpaceOrNoQuota(t *testing.T) {
	t.Parallel()
	for _, errno := range []syscall.Errno{windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL, windows.ERROR_DISK_QUOTA_EXCEEDED} {
		err := &os.PathError{Op: "write", Path: `C:\data\sessions.db-wal`, Err: errno}
		if !systemFull(err) || !diskFull(err) {
			t.Errorf("%v is not taken for a full disk", err)
		}
		if got := classify(err); got != fault.CauseDisk {
			t.Errorf("%v classifies as %s, want %s", err, got, fault.CauseDisk)
		}
	}
	denied := &os.PathError{Op: "write", Path: `C:\data\sessions.db-wal`, Err: windows.ERROR_ACCESS_DENIED}
	if systemFull(denied) || diskFull(denied) {
		t.Errorf("%v is taken for a full disk", denied)
	}
}
