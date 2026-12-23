//go:build windows

package hooks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// detach starts the hook without a console window in its own process group so terminal.Watch can place it in a job object
// and terminate the entire process tree on timeout.
func detach(cmd *exec.Cmd) {
	terminal.NewSession(cmd)
}

// interpreters returns the interpreter binary that runs a script extension on Windows, or false for an extension that needs none.
func interpreters(ext string) (string, bool) {
	switch ext {
	case ".sh", ".bash":
		return "bash", true
	case ".py":
		return "python", true
	}
	return "", false
}

// searchPath returns the PATH value from env.
func searchPath(env map[string]string) string {
	if key, ok := terminal.PathKey(env); ok {
		return env[key]
	}
	return ""
}

// interpreter resolves the required bash or python binary for script extensions on Windows.
func (r *Registrant) interpreter(_ context.Context, argv []string, shown string, env map[string]string) ([]string, error) {
	kind, ok := interpreters(strings.ToLower(filepath.Ext(argv[0])))
	if !ok || !fsx.IsFile(argv[0]) {
		return nil, nil
	}
	if kind == "python" {
		if path := packages.Which("python", searchPath(env)); path != "" {
			return []string{path}, nil
		}
		return nil, errors.New("The hook " + shown + " is a Python script, and Python is missing from the profile PATH.")
	}
	// icebath's own Git bash first, then the Git for Windows installs, then PATH without the WSL and app alias stubs.
	if bash := r.packages.Bash("", searchPath(env)); bash != "" {
		return []string{bash}, nil
	}
	return nil, errors.New("icebath runs hooks with bash, which is not installed. Install Git with /programs install git, or install Git for Windows.")
}

// executable resolves name against the PATH in env.
func executable(name string, env map[string]string) (string, error) {
	if path := packages.Which(name, searchPath(env)); path != "" {
		return path, nil
	}
	return "", &os.PathError{Op: "exec", Path: name, Err: exec.ErrNotFound}
}

// badFormat reports whether err indicates an invalid Windows executable format.
func badFormat(err error) bool { return errors.Is(err, windows.ERROR_BAD_EXE_FORMAT) }

// usable reports whether path exists as a regular file on Windows.
func usable(path string, _ bool) bool { return fsx.IsFile(path) }
