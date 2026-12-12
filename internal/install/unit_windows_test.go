//go:build windows

package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsLauncherReloadStopMarkAndStartupPath(t *testing.T) {
	temp := t.TempDir()
	canonical := filepath.Clean(temp)
	exe := `C:\Program Files\icebath\icebath.exe`
	name := taskName(canonical)

	script := launcher(canonical, exe, name)
	if !strings.Contains(script, "WScript.ScriptFullName") || !strings.Contains(script, "startup-once") {
		t.Fatalf("launcher does not reload WScript.ScriptFullName on each run:\n%s", script)
	}
	if !strings.Contains(script, filepath.Join(canonical, stopMark)) {
		t.Fatalf("launcher does not check stopMark:\n%s", script)
	}

	if err := os.MkdirAll(filepath.Join(canonical, "service"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonical, launcherName), wide(script), 0o600); err != nil {
		t.Fatal(err)
	}
	folder, gotExe, gotTask, ok := launched(canonical + `\.`)
	if !ok || folder != canonical || gotExe != exe || gotTask != name {
		t.Fatalf("launched() = (%q, %q, %q, %v), want (%q, %q, %q, true)", folder, gotExe, gotTask, ok, canonical, exe, name)
	}
}
