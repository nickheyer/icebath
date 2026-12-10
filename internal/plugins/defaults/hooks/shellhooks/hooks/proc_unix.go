//go:build !windows

package hooks

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// detach places the hook process in its own process group so timeouts terminate child processes too.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// interpreter returns nil on Unix because scripts run directly via shebang.
func (r *Registrant) interpreter(context.Context, []string, string, map[string]string) ([]string, error) {
	return nil, nil
}

// executable resolves name against env["PATH"], preferring permission errors over not-found errors.
func executable(name string, env map[string]string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	path, ok := env["PATH"]
	if !ok {
		path = ":/bin:/usr/bin"
	}
	var refused error
	for _, dir := range filepath.SplitList(path) {
		candidate := filepath.Join(dir, name)
		if dir == "" {
			candidate = name
		}
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		if info.IsDir() || unix.Access(candidate, unix.X_OK) != nil {
			if refused == nil {
				refused = &os.PathError{Op: "exec", Path: candidate, Err: syscall.EACCES}
			}
			continue
		}
		return candidate, nil
	}
	if refused != nil {
		return "", refused
	}
	return "", &os.PathError{Op: "exec", Path: name, Err: syscall.ENOENT}
}

// badFormat always returns false on Unix.
func badFormat(error) bool { return false }

// usable reports whether path is executable (when run is true) or readable.
func usable(path string, run bool) bool {
	mode := uint32(unix.R_OK)
	if run {
		mode = unix.X_OK
	}
	return unix.Access(path, mode) == nil
}
