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

// foreignTestChild starts a child process that keeps the files open until the test ends, and returns its pid. The files are passed to it as
// descriptors, so the child has them open from the moment it starts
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

// foreignTestFolder returns a new folder for the test with its links followed, the way /proc names the files in it
func foreignTestFolder(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// foreignTestOpen opens the file at path for reading and writing, made when it is missing, and closes it when the test ends
func foreignTestOpen(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

// foreignTestTargets returns the targets Foreign lists for the pid
func foreignTestTargets(holders []Holder, pid int) []string {
	var out []string
	for _, holder := range holders {
		if holder.PID == pid && !holder.Unsure {
			out = append(out, holder.Target)
		}
	}
	return out
}

// A process holding the database and its log is listed with each file, by the identity of the file and through a folder reached by a
// link, and a file of another name is not a holder (upstream test_foreign_holder_uses_device_and_inode_not_path)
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
			t.Errorf("Foreign(%s) listed %v for the child; want %v", asked, targets, want)
		}
	}
}

// A process keeping a removed or a replaced log open holds a generation the path no longer names, and is listed with the mark Linux gives
// the removed name, while a process that closed it is not (upstream deleted sidecar on the database's device)
func TestForeignFindsARemovedGeneration(t *testing.T) {
	path := filepath.Join(foreignTestFolder(t), "gone.db")
	foreignTestDatabase(t, path, "gone")
	pid := foreignTestChild(t, foreignTestOpen(t, path+"-wal"))
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if targets := foreignTestTargets(Foreign(path, nil), pid); !slices.Equal(targets, []string{path + "-wal" + foreignDeleted}) {
		t.Fatalf("Foreign listed %v for the child holding a removed log; want the removed log", targets)
	}
	if err := os.WriteFile(path+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if targets := foreignTestTargets(Foreign(path, nil), pid); !slices.Equal(targets, []string{path + "-wal" + foreignDeleted}) {
		t.Fatalf("Foreign listed %v for the child holding a replaced log; want the replaced generation", targets)
	}
	free := foreignTestChild(t)
	if targets := foreignTestTargets(Foreign(path, nil), free); len(targets) > 0 {
		t.Fatalf("Foreign listed %v for a child holding nothing", targets)
	}
}

// The lock table names the owner and the meaning of each write lock on the database: a process lock by its process, an open file
// description lock as one whose owner the kernel does not name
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
		t.Fatalf("WriteLocks = %q; want a line %q", lines, want)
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
	want = "An open file description lock, whose owner the kernel does not name, has the SHARED range lock on locked.db"
	if !slices.Contains(lines, want) {
		t.Fatalf("WriteLocks = %q; want a line %q", lines, want)
	}
	if slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "PID "+strconv.Itoa(os.Getpid())) }) {
		t.Fatalf("WriteLocks = %q; the process lock given back is still listed", lines)
	}
}
