package proc

import (
	"path/filepath"
	"strings"
)

// How a shell takes the command line it runs.
const (
	// A POSIX-like shell (sh, bash, zsh, fish and their kind) runs the command after -c.
	ShellPosix = "posix"
	// PowerShell runs the command after -Command.
	ShellPowerShell = "powershell"
	// The Windows command interpreter runs the command after /C.
	ShellCmd = "cmd"
)

// ShellKind returns how the shell at path takes a command line to run: ShellCmd, ShellPowerShell, or ShellPosix for any other shell.
func ShellKind(path string) string {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(path, `\`, "/"))), ".exe")
	switch name {
	case "cmd":
		return ShellCmd
	case "pwsh", "pwsh-preview", "powershell":
		return ShellPowerShell
	}
	return ShellPosix
}

// ShellArgs returns the arguments that make the shell at path run line and exit, without reading a profile of its own where it has
// one to skip.
func ShellArgs(path, line string) []string {
	switch ShellKind(path) {
	case ShellCmd:
		return []string{"/C", line}
	case ShellPowerShell:
		return []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", line}
	}
	return []string{"-c", line}
}
