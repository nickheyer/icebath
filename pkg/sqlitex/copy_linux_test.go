//go:build linux

package sqlitex

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// copyRebuilding takes the locks a connection of another process holds on the shared memory beside the database at path while it rebuilds
// the index of the log, through a descriptor of its own: the dead-man byte shared, and the write lock and the recovery lock alone. They are
// open file description locks, which SQLite's own locks in this process meet as they would the locks of another process. The release
// closes the descriptor, which ends the rebuild
func copyRebuilding(t *testing.T, path string) func() {
	t.Helper()
	shm, err := os.OpenFile(path+"-shm", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, lock := range []unix.Flock_t{
		{Type: unix.F_RDLCK, Whence: io.SeekStart, Start: 128, Len: 1},
		{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: 120, Len: 1},
		{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: 122, Len: 1},
	} {
		if err := guardFcntl(int(shm.Fd()), unix.F_OFD_SETLK, &lock); err != nil {
			shm.Close()
			t.Fatalf("Locking byte %d of the shared memory failed: %v", lock.Start, err)
		}
	}
	return func() { shm.Close() }
}

// A copy of a write-ahead log database waits for another process that rebuilds the index of its log, which SQLite answers with
// SQLITE_BUSY_RECOVERY: a rebuild that never ends gives the copy up at its wait, with nothing left at its name, and once the rebuild ended
// the copy goes through whole (upstream test_a_wal_snapshot_waits_out_another_process_rebuilding_the_wal_index)
func TestLoggedCopyWaitsOutARebuildOfTheLogIndex(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "wal", 10)
	// The index a connection left half rebuilt: every byte zero
	writeFiles(t, map[string]string{src + "-shm": string(make([]byte, 32768))})
	release := copyRebuilding(t, src)
	err := Copy(ctx, src, dst, 200*time.Millisecond)
	release()
	if err == nil || !strings.Contains(err.Error(), "stayed busy") {
		t.Fatalf("a copy during a rebuild that never ends answered %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the copy that gave up left %s: %v", dst, err)
	}
	if err := Copy(ctx, src, dst, time.Second); err != nil {
		t.Fatalf("the copy failed once the rebuild ended: %v", err)
	}
	if got := copyCount(t, dst); got != 10 {
		t.Fatalf("the copy holds %d rows", got)
	}
}

// A file another process holds open is never replaced, and the refusal names that process: the file stays byte for byte as it was, and no
// staged copy is left (upstream test_fallback_restore_refuses_when_holder_scan_is_inconclusive, with a holder the scan finds)
func TestRestoreWillNotReplaceAFileAnotherProcessHolds(t *testing.T) {
	ctx := t.Context()
	dir := foreignTestFolder(t)
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, snapshot, "delete", 1)
	writeFiles(t, map[string]string{live: strings.Repeat("not a database ", 300)})
	opened := foreignTestOpen(t, live)
	pid := foreignTestChild(t, opened)
	// Only the child holds the file from here on
	opened.Close()
	before := mustDigest(t, live)
	if err := Restore(ctx, snapshot, live, time.Second); err == nil || !strings.Contains(err.Error(), strconv.Itoa(pid)) {
		t.Fatalf("a restore over a file the process %d holds answered %v", pid, err)
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("the refused restore changed the file")
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("the refused restore left %v", left)
	}
}
