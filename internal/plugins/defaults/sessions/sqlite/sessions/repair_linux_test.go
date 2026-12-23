package sessions

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Another process holding an open rollback-journal database must cause repair to refuse (with or without force)
// before probing, copying, or incrementing attempts, leaving the file unmodified even without an active SQLite lock.
func TestRepairRefusesAFileAnotherProcessHolds(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	rawRun(t, path, "PRAGMA journal_mode=DELETE")
	doubleSearchEntry(t, path)
	sum := fileSum(t, path)
	file := reapTestFile(t, path)
	child := reapTestChild(t, file)
	file.Close()
	pid := strconv.Itoa(child.Process.Pid)
	for _, force := range []bool{false, true} {
		repaired, err := st.surgery(t.Context(), path, true, force)
		if !errors.Is(err, fault.ErrContention) || !strings.Contains(err.Error(), pid) || repaired.Repaired {
			t.Fatalf("surgery with holder PID %s (force=%v) = %+v, %v", pid, force, repaired, err)
		}
		if repaired.Backup != "" || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) || fileSum(t, path) != sum {
			t.Fatalf("refused repair (force=%v) modified file, wrote backup, or recorded attempt", force)
		}
	}
}

// Another process holding unlinked WAL and SHM descriptors can still write to a replaced generation,
// so repair must refuse before copying or recording an attempt.
func TestRepairRefusesWhileAnotherProcessHoldsARemovedLog(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	logs := []*os.File{reapTestFile(t, path+"-wal"), reapTestFile(t, path+"-shm")}
	child := reapTestChild(t, logs...)
	for _, sidecar := range logs {
		sidecar.Close()
		if err := os.Remove(sidecar.Name()); err != nil {
			t.Fatal(err)
		}
	}
	pid := strconv.Itoa(child.Process.Pid)
	repaired, err := st.surgery(t.Context(), path, true, false)
	if !errors.Is(err, fault.ErrContention) || !strings.Contains(err.Error(), pid) || repaired.Repaired {
		t.Fatalf("surgery with unlinked WAL/SHM holder PID %s = %+v, %v", pid, repaired, err)
	}
	if repaired.Backup != "" || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("refused repair created backup or recorded attempt")
	}
}

// Sidecars with unstatable sizes for reasons other than ENOENT must abort snapshotting before copying begins.
func TestSnapshotDeadlineOfAnUnreadableJournal(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(path, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Self-referential symlink causes ELOOP when stating the sidecar.
	if err := os.Symlink(path+"-wal", path+"-wal"); err != nil {
		t.Fatal(err)
	}
	if got, err := snapshotDeadline(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("snapshotDeadline on unreadable sidecar = %s, %v", got, err)
	}
}
