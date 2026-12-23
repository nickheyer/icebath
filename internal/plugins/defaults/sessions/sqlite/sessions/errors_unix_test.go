//go:build !windows

package sessions

import (
	"os"
	"syscall"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// ENOSPC and EDQUOT classify as CauseDisk, while permission errors do not.
func TestSystemFullMeansNoSpaceOrNoQuota(t *testing.T) {
	t.Parallel()
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT} {
		err := &os.PathError{Op: "write", Path: "/data/sessions.db-wal", Err: errno}
		if !systemFull(err) || !diskFull(err) {
			t.Errorf("%v not classified as disk full", err)
		}
		if got := classify(err); got != fault.CauseDisk {
			t.Errorf("classify(%v) = %s, want %s", err, got, fault.CauseDisk)
		}
	}
	denied := &os.PathError{Op: "write", Path: "/data/sessions.db-wal", Err: syscall.EACCES}
	if systemFull(denied) || diskFull(denied) {
		t.Errorf("%v unexpectedly classified as disk full", denied)
	}
}
