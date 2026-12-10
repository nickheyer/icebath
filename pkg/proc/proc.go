// Package proc provides cross-platform process, hardware, and service helpers.
package proc

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
)

// Baseline OS environment variables allowed for profile-independent helper processes (uppercased for Windows matching).
var machine = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LANGUAGE", "TZ", "TMPDIR", "TMP", "TEMP", "PREFIX", "SYSTEMROOT", "WINDIR",
	"SYSTEMDRIVE", "COMSPEC", "PATHEXT", "USERPROFILE", "USERNAME", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA",
	"PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432", "COMMONPROGRAMFILES", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE", "OS"}

// Machined reports whether name is a baseline machine environment variable or LC_* locale setting.
func Machined(name string) bool {
	folded := fold(name)
	return slices.Contains(machine, folded) || strings.HasPrefix(folded, "LC_")
}

// Machine returns a filtered environment map containing baseline machine variables and any explicitly requested names.
func Machine(names ...string) map[string]string {
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[fold(name)] = true
	}
	out := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			continue
		}
		if _, seen := out[name]; !seen && (wanted[fold(name)] || Machined(name)) {
			out[name] = value
		}
	}
	return out
}

// Helper constructs an exec.Cmd with a sanitized Machine environment and hidden console window.
func Helper(ctx context.Context, names []string, argv ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = Environ(Machine(names...))
	HideWindow(cmd)
	return cmd
}

// fold normalizes an environment variable name for OS-appropriate comparison.
func fold(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

// Environ formats env as sorted NAME=value strings.
func Environ(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for _, name := range slices.Sorted(maps.Keys(env)) {
		out = append(out, name+"="+env[name])
	}
	return out
}
