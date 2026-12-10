package sessions

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Another process that holds a rollback journal database refuses the repair, forced or not, before anything is probed, copied or
// counted, even though such a holder takes no lock SQLite's own probe would see, and the damaged file stays as it was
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
			t.Fatalf("a file the child %s holds answered %+v, %v with force %v", pid, repaired, err, force)
		}
		if repaired.Backup != "" || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) || fileSum(t, path) != sum {
			t.Fatalf("a repair refused with force %v changed the file, made a backup or counted a failure", force)
		}
	}
}

// Another process that keeps the write-ahead log and the shared memory of the file open after their names were removed writes a
// generation of the file that the path no longer names, and refuses the repair before anything is copied or counted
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
		t.Fatalf("a file whose removed log the child %s holds answered %+v, %v", pid, repaired, err)
	}
	if repaired.Backup != "" || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("a refused repair made a backup or counted a failure")
	}
}

// A journal whose size can't be read for a reason other than its absence stops the copy before it starts, so the repair never copies a
// database whose files it can't account for
func TestSnapshotDeadlineOfAnUnreadableJournal(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(path, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A link that leads to itself can't be followed to a file
	if err := os.Symlink(path+"-wal", path+"-wal"); err != nil {
		t.Fatal(err)
	}
	if got, err := snapshotDeadline(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a journal that can't be read gives %s, %v", got, err)
	}
}
