//go:build !windows

package sqlitex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A copy is made for its owner alone and goes through under a umask that takes the owner's own write away, because the mode is set again
// through the new file's descriptor
func TestCopyIsPrivateUnderAnyUmask(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "delete", 10)
	old := unix.Umask(0o277)
	err := Copy(t.Context(), src, dst, time.Second)
	unix.Umask(old)
	if err != nil {
		t.Fatalf("the copy under a umask without the owner's write failed: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the copy is made %v", info.Mode().Perm())
	}
	if got := copyCount(t, dst); got != 10 {
		t.Fatalf("the copy holds %d rows", got)
	}
}

// A copy refuses a symbolic link at its name, one to a file and one to nothing, and writes through neither
func TestCopyRefusesALinkAtItsName(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "state.db")
	copyDatabase(t, src, "delete", 1)
	target, missing := filepath.Join(dir, "target.txt"), filepath.Join(dir, "missing.txt")
	writeFiles(t, map[string]string{target: "kept"})
	for _, to := range []string{target, missing} {
		link := filepath.Join(dir, filepath.Base(to)+".db")
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
		if err := Copy(t.Context(), src, link, time.Second); err == nil {
			t.Fatalf("a copy wrote through a link to %s", to)
		}
		if info, err := os.Lstat(link); err != nil || info.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("the link at the copy's name is gone: %v", err)
		}
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "kept" {
		t.Fatalf("the link's target holds %q: %v", got, err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a copy made the missing target of a link: %v", err)
	}
}

// The header of a database another connection of this process holds a write lock on is read through a descriptor already open on it,
// so the lock the kernel lists stays where it was. A file nobody holds and a file a plain descriptor holds read the same
func TestHeaderOfKeepsTheLocksOfThisProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	copyDatabase(t, path, "delete", 10)
	head, ok := headerOf(path, len(headerMagic))
	if _, listed := OwnDescriptors(); !listed {
		if ok {
			t.Fatal("the header was read where the descriptors of this process can't be listed")
		}
		return
	}
	if !ok || string(head) != headerMagic {
		t.Fatalf("the header of a file nobody holds reads %q, %v", head, ok)
	}
	conn, release := walConnect(t, path, "_pragma=busy_timeout(0)")
	defer release()
	walExec(t, conn, "BEGIN IMMEDIATE")
	defer walExec(t, conn, "ROLLBACK")
	held, listed := WriteLocks(path)
	if head, ok := headerOf(path, 20); !ok || len(head) < 20 || string(head[:len(headerMagic)]) != headerMagic || head[18] != 1 {
		t.Fatalf("the header of a held database reads %q, %v", head, ok)
	}
	if after, _ := WriteLocks(path); listed && len(after) != len(held) {
		t.Fatalf("the read of the header released locks: %v before it, %v after", held, after)
	}
	plain, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if head, ok := headerOf(path, len(headerMagic)); !ok || string(head) != headerMagic {
		t.Fatalf("the header of a file a plain descriptor holds reads %q, %v", head, ok)
	}
}

// A database is held by this process while a descriptor of it is open on the file or on a journal beside it, and free otherwise
func TestHeldHereSeesTheFilesOfThisProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	copyDatabase(t, path, "delete", 1)
	writeFiles(t, map[string]string{path + "-journal": "journal"})
	if _, listed := OwnDescriptors(); !listed {
		if held, known := heldHere(path); held || known {
			t.Fatalf("a system without a descriptor listing answered held %v, known %v", held, known)
		}
		return
	}
	if held, known := heldHere(path); held || !known {
		t.Fatalf("a database nothing holds answered held %v, known %v", held, known)
	}
	for _, name := range []string{path, path + "-journal"} {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		held, known := heldHere(path)
		f.Close()
		if !held || !known {
			t.Fatalf("a database with %s open answered held %v, known %v", filepath.Base(name), held, known)
		}
	}
}

// A header this process can't read without closing a descriptor of its own on the file, as with a descriptor already open for writing
// only, leaves the verdict to SQLite: a whole database is Good with the reason noted, and without the integrity check the verdict is
// Unknown, never Bad (upstream test_locked_live_db_is_never_rolled_back)
func TestCheckLeavesTheVerdictToSQLiteWhenTheHeaderCantBeRead(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	copyDatabase(t, path, "delete", 10)
	held, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if head, ok := headerOf(path, len(headerMagic)); ok {
		t.Fatalf("the header was read as %q beside a descriptor open for writing only", head)
	}
	verdict := Check(ctx, path, true, true, 0)
	if verdict.Valid != Good || !strings.Contains(verdict.Message, "could not be read") || !strings.Contains(verdict.Message, "passed") {
		t.Fatalf("a whole database whose header can't be read answered %v, %q", verdict.Valid, verdict.Message)
	}
	if verdict := Check(ctx, path, true, false, 0); verdict.Valid != Unknown {
		t.Fatalf("a header that can't be read, with no integrity check, answered %v, %q", verdict.Valid, verdict.Message)
	}
}

// A file this process may not open is Unknown, since nothing about its bytes is known, and a file in a folder this process may not search
// can't be measured, which is Bad with no size. A process that reads every file, as root does, finds both the whole databases they are
// (upstream test_unreadable_and_unopenable_db_is_indeterminate, test_live_db_that_could_not_be_stat_is_never_rolled_back)
func TestCheckOfFilesThisProcessMayNotRead(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	closed, hidden := filepath.Join(dir, "closed.db"), filepath.Join(dir, "hidden", "state.db")
	copyDatabase(t, closed, "delete", 10)
	copyDatabase(t, hidden, "delete", 10)
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(closed, 0o600)
	if err := os.Chmod(filepath.Dir(hidden), 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(hidden), 0o700)
	want, sized := Unknown, true
	if f, err := os.Open(closed); err == nil {
		f.Close()
		want = Good
	}
	if verdict := Check(ctx, closed, true, true, 0); verdict.Valid != want || verdict.Sized != sized {
		t.Fatalf("a file this process may not open answered %v, %q, sized %v", verdict.Valid, verdict.Message, verdict.Sized)
	}
	want, sized = Bad, false
	if _, err := os.Stat(hidden); err == nil {
		want, sized = Good, true
	}
	if verdict := Check(ctx, hidden, true, true, 0); verdict.Valid != want || verdict.Sized != sized {
		t.Fatalf("a file in a folder this process may not search answered %v, %q, sized %v", verdict.Valid, verdict.Message, verdict.Sized)
	}
}
