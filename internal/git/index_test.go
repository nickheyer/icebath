package git

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// heldAt writes data as the file at path, last written at the time written, and returns that time.
func heldAt(t *testing.T, path string, data []byte, written time.Time) time.Time {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, written, written); err != nil {
		t.Fatal(err)
	}
	return written
}

// reads fails the test unless the file at path holds data and was last written at written.
func reads(t *testing.T, path string, data []byte, written time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if held, _ := os.ReadFile(path); !bytes.Equal(held, data) || !info.ModTime().Equal(written) {
		t.Fatalf("%s holds %q written at %v, want %q written at %v", path, held, info.ModTime(), data, written)
	}
}

// TestACopiedIndexKeepsItsBytesAndTime checks a copy of an index carries the bytes and the time of the index it was read from, whenever
// it is written and whether or not a file was there before, leaves no lock file, and that a missing index is reported as missing.
func TestACopiedIndexKeepsItsBytesAndTime(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "index"), filepath.Join(dir, "copy")
	written := heldAt(t, from, []byte("an index"), time.Now().Add(-90*time.Minute).Truncate(time.Second))
	kept, err := ReadIndex(from)
	if err != nil {
		t.Fatal(err)
	}
	if !kept.written.Equal(written) || !bytes.Equal(kept.data, []byte("an index")) {
		t.Fatalf("read %q written at %v, want the index's bytes and its time, %v", kept.data, kept.written, written)
	}
	for _, before := range []string{"no file", "a newer file"} {
		if before == "a newer file" {
			heldAt(t, to, []byte("a newer index, longer"), time.Now())
		}
		if err := kept.CopyTo(to); err != nil {
			t.Fatalf("copying over %s: %v", before, err)
		}
		reads(t, to, []byte("an index"), written)
		if _, err := os.Lstat(to + ".lock"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("copying over %s left the lock file: %v", before, err)
		}
	}
	if _, err := ReadIndex(filepath.Join(dir, "none")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading an index that is not there gave %v, want it reported as missing", err)
	}
}

// TestACopyLeavesAnIndexAGitHoldsAlone checks an index whose lock file a git holds is neither copied over nor unlocked: the git that
// holds it is about to put its own index in place.
func TestACopyLeavesAnIndexAGitHoldsAlone(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "index")
	written := heldAt(t, to, []byte("the index git holds"), time.Now().Add(-time.Hour).Truncate(time.Second))
	heldAt(t, to+".lock", []byte("the index git writes"), written)
	kept := Index{data: []byte("a copy"), written: time.Now().Add(-2 * time.Hour).Truncate(time.Second)}
	if err := kept.CopyTo(to); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("copying over an index a git holds gave %v, want it refused", err)
	}
	reads(t, to, []byte("the index git holds"), written)
	reads(t, to+".lock", []byte("the index git writes"), written)
}
