//go:build linux

package sqlitex

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// foreignTestChild spawns a sleep subprocess inheriting files and returns its PID.
func foreignTestChild(t *testing.T, files ...*os.File) int {
	t.Helper()
	child := exec.Command("sleep", "600")
	child.ExtraFiles = files
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		child.Process.Kill()
		child.Wait()
	})
	return child.Process.Pid
}

// foreignTestFolder returns a temporary directory resolved past symlinks to match /proc paths.
func foreignTestFolder(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// foreignTestOpen opens or creates path for read/write and registers cleanup to close it.
func foreignTestOpen(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

// foreignTestTargets returns non-unsure Holder.Target paths reported for pid.
func foreignTestTargets(holders []Holder, pid int) []string {
	var out []string
	for _, holder := range holders {
		if holder.PID == pid && !holder.Unsure {
			out = append(out, holder.Target)
		}
	}
	return out
}

// TestForeignFindsAProcessHoldingTheDatabase verifies Foreign detects child descriptors by inode across symlinks and ignores unrelated files.
func TestForeignFindsAProcessHoldingTheDatabase(t *testing.T) {
	real := foreignTestFolder(t)
	path := filepath.Join(real, "held.db")
	foreignTestDatabase(t, path, "held")
	other := filepath.Join(real, "held.db.notes")
	pid := foreignTestChild(t, foreignTestOpen(t, path), foreignTestOpen(t, path+"-wal"), foreignTestOpen(t, other))
	linked := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, linked); err != nil {
		t.Fatal(err)
	}
	for _, asked := range []string{path, filepath.Join(linked, "held.db")} {
		targets := foreignTestTargets(Foreign(asked, nil), pid)
		slices.Sort(targets)
		if want := []string{path, path + "-wal"}; !slices.Equal(targets, want) {
			t.Errorf("Foreign(%s) = %v; expected %v", asked, targets, want)
		}
	}
}

// TestForeignFindsARemovedGeneration verifies Foreign detects unlinked or replaced WAL files still open in another process.
func TestForeignFindsARemovedGeneration(t *testing.T) {
	path := filepath.Join(foreignTestFolder(t), "gone.db")
	foreignTestDatabase(t, path, "gone")
	pid := foreignTestChild(t, foreignTestOpen(t, path+"-wal"))
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if targets := foreignTestTargets(Foreign(path, nil), pid); !slices.Equal(targets, []string{path + "-wal" + foreignDeleted}) {
		t.Fatalf("Foreign for unlinked WAL = %v; expected deleted WAL", targets)
	}
	if err := os.WriteFile(path+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if targets := foreignTestTargets(Foreign(path, nil), pid); !slices.Equal(targets, []string{path + "-wal" + foreignDeleted}) {
		t.Fatalf("Foreign for replaced WAL = %v; expected deleted generation", targets)
	}
	free := foreignTestChild(t)
	if targets := foreignTestTargets(Foreign(path, nil), free); len(targets) > 0 {
		t.Fatalf("Foreign for idle child = %v; expected empty", targets)
	}
}

// TestWriteLocksNamesTheLocks verifies WriteLocks reports POSIX lock owners and OFD locks from /proc/locks.
func TestWriteLocksNamesTheLocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locked.db")
	foreignTestDatabase(t, path, "locked")
	file := foreignTestOpen(t, path)
	posix := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: pendingByte + 1, Len: 1}
	if err := unix.FcntlFlock(file.Fd(), unix.F_SETLK, &posix); err != nil {
		t.Fatal(err)
	}
	lines, ok := WriteLocks(path)
	if !ok {
		t.Fatal("WriteLocks could not read /proc/locks")
	}
	want := Describe(os.Getpid()) + " has the RESERVED lock on locked.db"
	if !slices.Contains(lines, want) {
		t.Fatalf("WriteLocks = %q; expected %q", lines, want)
	}
	posix.Type = unix.F_UNLCK
	if err := unix.FcntlFlock(file.Fd(), unix.F_SETLK, &posix); err != nil {
		t.Fatal(err)
	}
	description := foreignTestOpen(t, path)
	ofd := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: sharedFirst, Len: sharedSize}
	if err := unix.FcntlFlock(description.Fd(), unix.F_OFD_SETLK, &ofd); err != nil {
		t.Fatal(err)
	}
	lines, _ = WriteLocks(path)
	want = "An open file description lock (owner PID unavailable) has the SHARED range lock on locked.db"
	if !slices.Contains(lines, want) {
		t.Fatalf("WriteLocks = %q; expected %q", lines, want)
	}
	if slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "PID "+strconv.Itoa(os.Getpid())) }) {
		t.Fatalf("WriteLocks = %q; released POSIX lock still listed", lines)
	}
}
