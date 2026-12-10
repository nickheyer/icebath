//go:build !windows

package sessions

import (
	"os"
	"syscall"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The system's errors for no space and for a used up quota are a full disk in the disk bucket, and a refused permission is neither
func TestSystemFullMeansNoSpaceOrNoQuota(t *testing.T) {
	t.Parallel()
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT} {
		err := &os.PathError{Op: "write", Path: "/data/sessions.db-wal", Err: errno}
		if !systemFull(err) || !diskFull(err) {
			t.Errorf("%v is not taken for a full disk", err)
		}
		if got := classify(err); got != fault.CauseDisk {
			t.Errorf("%v classifies as %s, want %s", err, got, fault.CauseDisk)
		}
	}
	denied := &os.PathError{Op: "write", Path: "/data/sessions.db-wal", Err: syscall.EACCES}
	if systemFull(denied) || diskFull(denied) {
		t.Errorf("%v is taken for a full disk", denied)
	}
}
