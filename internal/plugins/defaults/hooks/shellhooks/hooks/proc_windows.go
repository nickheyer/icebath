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

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// A hook's command starts without a console window
func detach(cmd *exec.Cmd) {
	proc.HideWindow(cmd)
}

// Interpreters of the scripts Windows cannot run by themselves, there being no shebang
var interpreters = map[string]string{".sh": "bash", ".bash": "bash", ".py": "python"}

// Search path of the hook's environment, the profile's own
func searchPath(env map[string]string) string {
	if key, ok := terminal.PathKey(env); ok {
		return env[key]
	}
	return ""
}

// Interpreter a script the command names needs before it, found on the PATH of the hook's environment: bash for a shell script, Python for
// a Python one; none for anything else. Shown is the script as a person is shown it
func (r *Registrant) interpreter(_ context.Context, argv []string, shown string, env map[string]string) ([]string, error) {
	kind, ok := interpreters[strings.ToLower(filepath.Ext(argv[0]))]
	if !ok || !fsx.IsFile(argv[0]) {
		return nil, nil
	}
	if kind == "python" {
		if path := packages.Which("python", searchPath(env)); path != "" {
			return []string{path}, nil
		}
		return nil, errors.New("The hook " + shown + " is a Python script, and there is no Python on the PATH of this profile.")
	}
	if bash := r.packages.GitBash(); bash != "" {
		return []string{bash}, nil
	}
	if bash := packages.Which("bash", searchPath(env)); bash != "" {
		return []string{bash}, nil
	}
	return nil, errors.New("icebath runs hooks with bash, and there is none on this computer. Install Git in /programs, or install Git for Windows, which brings bash.")
}

// Program of a bare command on the PATH of its environment, the way CreateProcess searches it
func executable(name string, env map[string]string) (string, error) {
	if path := packages.Which(name, searchPath(env)); path != "" {
		return path, nil
	}
	return "", &os.PathError{Op: "exec", Path: name, Err: exec.ErrNotFound}
}

// Whether a start failed on a file Windows cannot run
func badFormat(err error) bool { return errors.Is(err, windows.ERROR_BAD_EXE_FORMAT) }

// Whether the file is there, all Windows tells of running or reading it
func usable(path string, _ bool) bool { return fsx.IsFile(path) }
