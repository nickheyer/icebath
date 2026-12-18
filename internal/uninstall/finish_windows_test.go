//go:build windows

package uninstall

import (
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func runWindowsFinishScript(t *testing.T, work finish) error {
	t.Helper()
	shell, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("powershell.exe not available")
	}
	script := "$log = " + quoted(work.log) + "\n$wait = 0\n$paths = " + array(work.paths) + "\n$prune = " +
		array(work.prune) + "\n" + finishScript
	var encoded []byte
	for _, unit := range utf16.Encode([]rune(script)) {
		encoded = append(encoded, byte(unit), byte(unit>>8))
	}
	cmd := exec.Command(shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand",
		base64.StdEncoding.EncodeToString(encoded))
	cmd.Stdin = strings.NewReader("")
	return cmd.Run()
}

func TestFinishScriptRemovesDanglingJunction(t *testing.T) {
	if strings.Contains(finishScript, "Test-Path") {
		t.Fatalf("finishScript still contains Test-Path, which misses dangling links")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "gone-target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(dir, "dangling-junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, target).CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cleanup.log")

	if err := runWindowsFinishScript(t, finish{log: logPath, paths: []string{junction}}); err != nil {
		t.Fatalf("finish script failed: %v", err)
	}
	if _, err := os.Lstat(junction); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Lstat(%s) = %v, want fs.ErrNotExist", junction, err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Removed "+junction) {
		t.Fatalf("cleanup log = %q, want Removed %s", string(raw), junction)
	}
}
