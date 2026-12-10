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

// copyRebuilding acquires OFD WAL recovery locks on the shared memory file to simulate another process recovering the WAL index.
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
			t.Fatalf("failed to lock SHM byte %d: %v", lock.Start, err)
		}
	}
	return func() { shm.Close() }
}

// TestLoggedCopyWaitsOutARebuildOfTheLogIndex verifies WAL Copy waits out WAL index recovery, fails cleanly on timeout, and succeeds once released.
func TestLoggedCopyWaitsOutARebuildOfTheLogIndex(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "wal", 10)
	// Zeroed SHM simulates a partially rebuilt WAL index.
	writeFiles(t, map[string]string{src + "-shm": string(make([]byte, 32768))})
	release := copyRebuilding(t, src)
	err := Copy(ctx, src, dst, 200*time.Millisecond)
	release()
	if err == nil || !strings.Contains(err.Error(), "stayed busy") {
		t.Fatalf("Copy during persistent recovery returned %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("timed-out Copy left %s: %v", dst, err)
	}
	if err := Copy(ctx, src, dst, time.Second); err != nil {
		t.Fatalf("Copy failed after recovery ended: %v", err)
	}
	if got := copyCount(t, dst); got != 10 {
		t.Fatalf("copy row count = %d; expected 10", got)
	}
}

// TestRestoreWillNotReplaceAFileAnotherProcessHolds verifies Restore refuses to replace a non-SQLite file open in another process and leaves it unchanged.
func TestRestoreWillNotReplaceAFileAnotherProcessHolds(t *testing.T) {
	ctx := t.Context()
	dir := foreignTestFolder(t)
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, snapshot, "delete", 1)
	writeFiles(t, map[string]string{live: strings.Repeat("not a database ", 300)})
	opened := foreignTestOpen(t, live)
	pid := foreignTestChild(t, opened)
	// Close parent descriptor so only the child process has the file open.
	opened.Close()
	before := mustDigest(t, live)
	if err := Restore(ctx, snapshot, live, time.Second); err == nil || !strings.Contains(err.Error(), strconv.Itoa(pid)) {
		t.Fatalf("Restore over file open in PID %d returned %v", pid, err)
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("refused Restore modified file")
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("refused Restore left staging files: %v", left)
	}
}
