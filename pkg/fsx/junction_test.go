package fsx

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRelink(t *testing.T) {
	dir := Resolved(t.TempDir())
	inner := filepath.Join(dir, "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	fileTarget := filepath.Join(dir, "file.txt")
	want := []byte("file contents")
	if err := os.WriteFile(fileTarget, want, 0o600); err != nil {
		t.Fatal(err)
	}

	probe := filepath.Join(dir, "probe-link")
	err := os.Symlink("file.txt", probe)
	if err == nil {
		_ = os.Remove(probe)
		link := filepath.Join(dir, "made-link")
		if err := Relink("file.txt", link); err != nil {
			t.Fatalf("Relink: %v", err)
		}
		got, err := os.Readlink(link)
		if err != nil {
			t.Fatalf("Readlink: %v", err)
		}
		if got != "file.txt" {
			t.Fatalf("Readlink = %q, want %q", got, "file.txt")
		}
		return
	}

	if runtime.GOOS != "windows" || !LinkRefused(err) {
		t.Skipf("symlinks unavailable for another reason: %v", err)
	}

	// Folder target becomes a junction carrying the relative link text.
	dirLink := filepath.Join(dir, "dir-link")
	if err := Relink("inner", dirLink); err != nil {
		t.Fatalf("Relink(folder): %v", err)
	}
	folder, text, ok := Joint(dirLink)
	if !ok || !strings.EqualFold(folder, inner) || text != "inner" {
		t.Fatalf("Joint(dir-link) = (%q, %q, %v), want (%q, \"inner\", true)", folder, text, ok, inner)
	}

	// File target becomes a regular copy of the target file.
	fileLink := filepath.Join(dir, "file-link")
	if err := Relink("file.txt", fileLink); err != nil {
		t.Fatalf("Relink(file): %v", err)
	}
	info, err := os.Lstat(fileLink)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("Lstat(file-link) = (%v, %v), want regular file", info, err)
	}
	got, err := os.ReadFile(fileLink)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadFile(file-link) = (%q, %v), want %q", got, err, want)
	}

	// Missing target fails with ErrDangling.
	dangling := filepath.Join(dir, "dangling")
	if err := Relink("missing", dangling); !errors.Is(err, ErrDangling) {
		t.Fatalf("Relink(missing) = %v, want ErrDangling", err)
	}
	if _, err := os.Lstat(dangling); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("dangling link path should not exist, got %v", err)
	}
}
