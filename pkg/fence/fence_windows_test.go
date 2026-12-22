//go:build windows

package fence

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Verify Windows read-only-share handles and deny-new-entries ACEs block writes, deletes, renames,
// and file creations, allow reads, yield cleanly during Writing (including double-called cleanup),
// and cleanly remove ACEs when unkept.
func TestHandlesRefuseOtherOpens(t *testing.T) {
	arm()
	dir := t.TempDir()
	keptDir := filepath.Join(dir, "kept")
	keptFile := filepath.Join(keptDir, "file.txt")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keptFile, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	Keep("win-handles", []string{keptDir})
	t.Cleanup(func() { Keep("win-handles", nil) })

	if f, err := os.OpenFile(keptFile, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Fatal("opening kept file for write succeeded")
	}
	if err := os.Remove(keptFile); err == nil {
		t.Fatal("removing kept file succeeded")
	}
	if err := os.Rename(keptFile, filepath.Join(dir, "moved.txt")); err == nil {
		t.Fatal("renaming kept file succeeded")
	}
	if got, err := os.ReadFile(keptFile); err != nil || string(got) != "original" {
		t.Fatalf("reading kept file = %q, %v; want original", got, err)
	}
	if err := os.WriteFile(filepath.Join(keptDir, "planted.txt"), []byte("x"), 0o600); err == nil {
		t.Fatal("creating a new file in kept folder succeeded")
	}

	done := Writing()
	if err := os.WriteFile(keptFile, []byte("updated"), 0o600); err != nil {
		done()
		t.Fatalf("write inside Writing() failed: %v", err)
	}
	done()
	// Double-calling cleanup must be idempotent and never decrement lifts below 0.
	done()

	grip.Lock()
	lifts := grip.lifts
	grip.Unlock()
	if lifts != 0 {
		t.Fatalf("grip.lifts = %d after double done(), want 0", lifts)
	}

	if f, err := os.OpenFile(keptFile, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Fatal("kept file stayed writable after Writing() ended")
	}

	Keep("win-handles", nil)
	all, err := everyone()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, found, err := entries(keptDir, all); err != nil || len(found) != 0 {
		t.Fatalf("deny ACE remained after unkeep: found=%v err=%v", found, err)
	}
	if err := os.RemoveAll(keptDir); err != nil {
		t.Fatalf("removing kept folder after unkeep failed: %v", err)
	}
}

// Verify Writing() works even while unarmed, removing an on-disk deny ACE placed externally and
// restoring it on cleanup without taking handles of its own.
func TestUnarmedWritingUnbarsOnDiskACE(t *testing.T) {
	dir := t.TempDir()
	keptDir := filepath.Join(dir, "kept")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := barDir(keptDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unbarDir(keptDir) })

	withUnarmed(t, func() {
		done := Writing(keptDir)
		if err := os.WriteFile(filepath.Join(keptDir, "ok.txt"), []byte("ok"), 0o600); err != nil {
			done()
			t.Fatalf("unarmed Writing() did not unbar folder: %v", err)
		}
		done()
		done()
		grip.Lock()
		handleCount := len(grip.handles)
		grip.Unlock()
		if handleCount != 0 {
			t.Fatalf("unarmed Writing() took %d handles, want 0", handleCount)
		}
		all, err := everyone()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, found, err := entries(keptDir, all); err != nil || len(found) == 0 {
			t.Fatalf("unarmed Writing() did not restore on-disk deny ACE: found=%v err=%v", found, err)
		}
	})
}

// Verify SE_DACL_PROTECTED subfolders inside a kept folder are also barred and unbarred cleanly.
func TestProtectedSubfolderBarredAndUnbarred(t *testing.T) {
	arm()
	dir := t.TempDir()
	keptDir := filepath.Join(dir, "kept")
	subDir := filepath.Join(keptDir, "protected")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Mark subDir with SE_DACL_PROTECTED so it does not inherit ACEs from keptDir.
	sd, err := windows.GetNamedSecurityInfo(subDir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(subDir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}

	Keep("win-protected", []string{keptDir})
	t.Cleanup(func() { Keep("win-protected", nil) })

	if err := os.WriteFile(filepath.Join(subDir, "planted.txt"), []byte("x"), 0o600); err == nil {
		t.Fatal("creating file inside SE_DACL_PROTECTED subfolder succeeded while kept")
	}
	Keep("win-protected", nil)
	if err := os.WriteFile(filepath.Join(subDir, "allowed.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatalf("creating file inside SE_DACL_PROTECTED subfolder failed after unkeep: %v", err)
	}
}
