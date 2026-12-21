package git

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestACopyThatCannotFinishLeavesTheIndexAsItWas checks a copy whose writing fails part way, as it does on a full disk, leaves the index
// it was to replace as it was, and no lock file: an index cut short is one git refuses to read, so every later command on it would fail.
// The disk is filled for the copy by a file size limit, under which writing past the limit fails.
func TestACopyThatCannotFinishLeavesTheIndexAsItWas(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "index")
	written := heldAt(t, to, []byte("the index as git left it"), time.Now().Add(-time.Hour).Truncate(time.Second))
	kept := Index{data: bytes.Repeat([]byte("a longer index than the limit lets through "), 4), written: written.Add(-time.Hour)}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 16, Max: limit.Max})
	if err != nil {
		t.Fatal(err)
	}
	copied := kept.CopyTo(to)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(copied, syscall.EFBIG) {
		t.Fatalf("copying past the file size limit gave %v, want it to fail as a full disk does", copied)
	}
	reads(t, to, []byte("the index as git left it"), written)
	if _, err := os.Lstat(to + ".lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a copy that could not finish left the lock file: %v", err)
	}
}
