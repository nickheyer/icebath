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

// TestCopyIsPrivateUnderAnyUmask verifies Copy produces a 0600 file even when process umask clears owner write permission.
func TestCopyIsPrivateUnderAnyUmask(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "delete", 10)
	old := unix.Umask(0o277)
	err := Copy(t.Context(), src, dst, time.Second)
	unix.Umask(old)
	if err != nil {
		t.Fatalf("Copy under restrictive umask failed: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("copy permissions = %v; expected 0600", info.Mode().Perm())
	}
	if got := copyCount(t, dst); got != 10 {
		t.Fatalf("copy row count = %d; expected 10", got)
	}
}

// TestCopyRefusesALinkAtItsName verifies Copy refuses to overwrite or follow symlinks at dst.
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
			t.Fatalf("Copy followed symlink to %s", to)
		}
		if info, err := os.Lstat(link); err != nil || info.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("symlink at dst was modified: %v", err)
		}
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "kept" {
		t.Fatalf("symlink target = %q (err=%v); expected \"kept\"", got, err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Copy created dangling symlink target: %v", err)
	}
}

// TestHeaderOfKeepsTheLocksOfThisProcess verifies headerOf reads through an existing descriptor so POSIX locks stay intact.
func TestHeaderOfKeepsTheLocksOfThisProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	copyDatabase(t, path, "delete", 10)
	head, ok := headerOf(path, len(headerMagic))
	if _, listed := OwnDescriptors(); !listed {
		if ok {
			t.Fatal("headerOf succeeded when OwnDescriptors is unsupported")
		}
		return
	}
	if !ok || string(head) != headerMagic {
		t.Fatalf("headerOf on unlocked file = (%q, %v)", head, ok)
	}
	conn, release := walConnect(t, path, "_pragma=busy_timeout(0)")
	defer release()
	walExec(t, conn, "BEGIN IMMEDIATE")
	defer walExec(t, conn, "ROLLBACK")
	held, listed := WriteLocks(path)
	if head, ok := headerOf(path, 20); !ok || len(head) < 20 || string(head[:len(headerMagic)]) != headerMagic || head[18] != 1 {
		t.Fatalf("headerOf on locked file = (%q, %v)", head, ok)
	}
	if after, _ := WriteLocks(path); listed && len(after) != len(held) {
		t.Fatalf("headerOf released locks: before=%v, after=%v", held, after)
	}
	plain, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if head, ok := headerOf(path, len(headerMagic)); !ok || string(head) != headerMagic {
		t.Fatalf("headerOf with plain descriptor = (%q, %v)", head, ok)
	}
}

// TestHeldHereSeesTheFilesOfThisProcess verifies heldHere detects open descriptors in this process on the database or its journals.
func TestHeldHereSeesTheFilesOfThisProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	copyDatabase(t, path, "delete", 1)
	writeFiles(t, map[string]string{path + "-journal": "journal"})
	if _, listed := OwnDescriptors(); !listed {
		if held, known := heldHere(path); held || known {
			t.Fatalf("heldHere without descriptor listing = (%v, %v); expected (false, false)", held, known)
		}
		return
	}
	if held, known := heldHere(path); held || !known {
		t.Fatalf("heldHere on unlocked database = (%v, %v); expected (false, true)", held, known)
	}
	for _, name := range []string{path, path + "-journal"} {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		held, known := heldHere(path)
		f.Close()
		if !held || !known {
			t.Fatalf("heldHere with %s open = (%v, %v); expected (true, true)", filepath.Base(name), held, known)
		}
	}
}

// TestCheckLeavesTheVerdictToSQLiteWhenTheHeaderCantBeRead verifies Check delegates to SQLite when headerOf cannot read without dropping locks.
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
		t.Fatalf("headerOf succeeded with write-only descriptor: %q", head)
	}
	verdict := Check(ctx, path, true, true, 0)
	if verdict.Valid != Good || !strings.Contains(verdict.Message, "could not be read") || !strings.Contains(verdict.Message, "passed") {
		t.Fatalf("Check with unreadable header = (%v, %q); expected Good", verdict.Valid, verdict.Message)
	}
	if verdict := Check(ctx, path, true, false, 0); verdict.Valid != Unknown {
		t.Fatalf("Check without pragma and unreadable header = (%v, %q); expected Unknown", verdict.Valid, verdict.Message)
	}
}

// TestCheckOfFilesThisProcessMayNotRead verifies Check returns Unknown for unreadable files and Bad (unsized) for unsearchable directories.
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
		t.Fatalf("Check(closed) = (%v, %q, sized=%v); expected (%v, sized=%v)", verdict.Valid, verdict.Message, verdict.Sized, want, sized)
	}
	want, sized = Bad, false
	if _, err := os.Stat(hidden); err == nil {
		want, sized = Good, true
	}
	if verdict := Check(ctx, hidden, true, true, 0); verdict.Valid != want || verdict.Sized != sized {
		t.Fatalf("Check(hidden) = (%v, %q, sized=%v); expected (%v, sized=%v)", verdict.Valid, verdict.Message, verdict.Sized, want, sized)
	}
}
