//go:build !windows

package uninstall

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func runFinishScript(t *testing.T, logPath, wait string, items ...string) error {
	t.Helper()
	args := append([]string{"-c", finishScript, "sh", logPath, wait}, items...)
	cmd := exec.Command("/bin/sh", args...)
	return cmd.Run()
}

func TestFinishScriptRemovesDeferredPaths(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "nested", "leaf.txt"), []byte("leaf"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "missing-target"), link); err != nil {
		t.Fatal(err)
	}
	emptyDir := filepath.Join(dir, "empty")
	if err := os.Mkdir(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cleanup.log")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := runFinishScript(t, logPath, "0", "rm:"+file, "rm:"+tree, "rm:"+link, "rmdir:"+emptyDir); err != nil {
		t.Fatalf("finish script failed: %v", err)
	}
	for _, path := range []string{file, tree, link, emptyDir} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(%s) = %v, want fs.ErrNotExist", path, err)
		}
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.HasPrefix(text, "Uninstall cleanup on ") {
		t.Errorf("log does not start with header: %q", text)
	}
	for _, want := range []string{
		"Removed " + file + "\n",
		"Removed " + tree + "\n",
		"Removed " + link + "\n",
		"Removed empty folder " + emptyDir + "\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("log missing %q:\n%s", want, text)
		}
	}
}

func TestFinishScriptSymlinkedLog(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.log")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logLink := filepath.Join(dir, "cleanup.log")
	if err := os.Symlink(target, logLink); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "remove-me")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := runFinishScript(t, logLink, "0", "rm:"+file); err != nil {
		t.Fatalf("finish script failed: %v", err)
	}
	if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("temp file still exists: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Fatalf("wrote through symlinked log: %q", string(data))
	}
}

func TestFinishScriptLeavesSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	kept := filepath.Join(dir, "kept")
	if err := os.Mkdir(kept, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(kept, "stay.txt")
	if err := os.WriteFile(inside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(kept, link); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cleanup.log")

	if err := runFinishScript(t, logPath, "0", "rm:"+link); err != nil {
		t.Fatalf("finish script failed: %v", err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("symlink was not removed: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("symlink target folder missing: %v", err)
	}
	if _, err := os.Stat(inside); err != nil {
		t.Fatalf("file inside symlink target missing: %v", err)
	}
}

func TestFinishScriptAlreadyRemoved(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "gone.txt")
	nonEmpty := filepath.Join(dir, "nonempty")
	if err := os.Mkdir(nonEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "keep"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cleanup.log")

	if err := runFinishScript(t, logPath, "0", "rm:"+missing, "rmdir:"+nonEmpty); err != nil {
		t.Fatalf("finish script failed: %v", err)
	}
	if _, err := os.Stat(nonEmpty); err != nil {
		t.Fatalf("non-empty folder should remain: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, missing+" was already removed\n") {
		t.Errorf("log missing already-removed line:\n%s", text)
	}
	if strings.Contains(text, "Removed empty folder") {
		t.Errorf("log unexpectedly reported removing non-empty folder:\n%s", text)
	}
}

func TestFinishScriptWaitsForProcess(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "deferred.txt")
	if err := os.WriteFile(file, []byte("wait"), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cleanup.log")

	child := exec.Command("/bin/sh", "-c", "exec sleep 30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})

	cmd := exec.Command("/bin/sh", "-c", finishScript, "sh", logPath, strconv.Itoa(child.Process.Pid), "rm:"+file)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err := <-done:
		t.Fatalf("finish script returned while child process was still running: %v", err)
	default:
	}
	if _, err := os.Lstat(file); err != nil {
		t.Fatalf("file removed before waited process exited: %v", err)
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	reaped = true

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("finish script failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("finish script did not exit after waited process ended")
	}
	if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("file still exists after waited process exited: %v", err)
	}
}
