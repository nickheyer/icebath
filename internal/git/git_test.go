package git

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestInstalledHonorsExplicitPath verifies Installed and Run respect an explicit PATH in env without falling back to the ambient PATH.
func TestInstalledHonorsExplicitPath(t *testing.T) {
	empty := t.TempDir()
	for _, env := range []map[string]string{{"PATH": empty}, {"PATH": ""}} {
		if Installed(env) {
			t.Errorf("Installed(%v) returned true without git on explicit PATH", env)
		}
		if _, err := Run(context.Background(), empty, env, 0, nil, "--version"); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("Run(%v) err = %v, want exec.ErrNotFound", env, err)
		}
	}
	if runtime.GOOS == "windows" {
		env := map[string]string{"Path": empty}
		if Installed(env) {
			t.Errorf("Installed(%v) returned true without git on explicit Path", env)
		}
	}
	if hostGit, err := exec.LookPath("git"); err == nil && guard(hostGit, nil) == nil {
		if !Installed(map[string]string{"PATH": filepath.Dir(hostGit)}) {
			t.Errorf("Installed returned false when explicit PATH contains %s", filepath.Dir(hostGit))
		}
	}
}
