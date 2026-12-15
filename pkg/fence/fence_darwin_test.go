//go:build darwin

package fence

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Verify profile() uses subpath for folders and non-existent paths, literal for regular files,
// escapes quotes and backslashes, and denies file-write-unlink on writable ancestors.
func TestProfileGeneration(t *testing.T) {
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	folder := filepath.Join(dir, `dir"with\chars`)
	file := filepath.Join(dir, "kept-file")
	missing := filepath.Join(dir, "not-yet-created")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("locked"), 0o600); err != nil {
		t.Fatal(err)
	}

	got := profile([]string{folder, file, missing})
	for _, want := range []string{
		`(deny file-write* (subpath ` + quoted(folder) + `))`,
		`(deny file-write* (literal ` + quoted(file) + `))`,
		`(deny file-write* (subpath ` + quoted(missing) + `))`,
		`(deny file-write-unlink (literal ` + quoted(dir) + `))`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("profile missing %q:\n%s", want, got)
		}
	}
	if !strings.Contains(quoted(`a"b\c`), `\"`) || !strings.Contains(quoted(`a"b\c`), `\\`) {
		t.Errorf("quoted did not escape quotes and backslashes: %s", quoted(`a"b\c`))
	}
}

// Verify macOS sandbox enforcement blocks writes to kept folders (including after double fork),
// kept regular files, and absent kept paths, and restores writes after unkeeping.
func TestSandboxBlocksKeptWrites(t *testing.T) {
	Arm()
	if Read().Mode != Sandbox {
		t.Skip("sandbox-exec unavailable: " + Read().Why)
	}
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	keptDir := filepath.Join(dir, "kept")
	keptFile := filepath.Join(keptDir, "file")
	single := filepath.Join(dir, "single")
	beside := filepath.Join(dir, "beside")
	absent := filepath.Join(dir, "absent")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for p, text := range map[string]string{keptFile: "original", single: "locked", beside: "free"} {
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	Keep("darwin-test", []string{keptDir, single, absent})
	t.Cleanup(func() { Keep("darwin-test", nil) })

	if err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", keptFile)); err == nil {
		t.Fatal("child wrote to kept folder")
	}
	_ = Run(exec.Command("/bin/sh", "-c", `(/bin/sh -c ': > "$1"' sh "$1" &) ; sleep 0.2`, "sh", keptFile))
	if got, _ := os.ReadFile(keptFile); string(got) != "original" {
		t.Fatalf("double-forked child changed kept file to %q", got)
	}
	if err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", single)); err == nil {
		t.Fatal("child wrote to kept file")
	}
	if err := Run(exec.Command("/bin/sh", "-c", `mkdir -p "$1" && : > "$1/x"`, "sh", absent)); err == nil {
		t.Fatal("child created entry under absent kept path")
	}
	if err := Run(exec.Command("/bin/sh", "-c", `printf ok > "$1"`, "sh", beside)); err != nil {
		t.Fatalf("child could not write sibling file: %v", err)
	}

	Keep("darwin-test", nil)
	if err := Run(exec.Command("/bin/sh", "-c", `printf after > "$1"`, "sh", keptFile)); err != nil {
		t.Fatalf("child could not write after unkeep: %v", err)
	}
}
