package packages

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// GitBashEnv names an explicit bash.exe for Windows, tried before any Git for Windows install.
const GitBashEnv = "ICEBATH_GIT_BASH_PATH"

// PATH folders whose bash.exe is not a shell: System32 holds the WSL launcher stub (it reports no installed distributions and exits 1),
// and WindowsApps holds app execution aliases that fail from an arbitrary process.
var windowsBashStubs = []string{`\system32\`, `\windowsapps\`}

// WindowsBashCandidates returns bash.exe candidates for a Windows host in order: the explicit override, the Git for Windows installs
// (Program Files, its 32-bit twin, the per-user install), then onPath (the bash found on PATH) unless it is a stub. System32 comes
// before Git on most PATHs, which is why PATH is consulted last.
func WindowsBashCandidates(override, onPath string, getenv func(string) string) []string {
	var candidates []string
	if override != "" {
		candidates = append(candidates, override)
	}
	programFiles := getenv("ProgramFiles")
	if programFiles == "" {
		programFiles = `C:\Program Files`
	}
	roots := []string{programFiles + `\Git`}
	if x86 := getenv("ProgramFiles(x86)"); x86 != "" {
		roots = append(roots, x86+`\Git`)
	}
	if local := getenv("LOCALAPPDATA"); local != "" {
		roots = append(roots, local+`\Programs\Git`)
	}
	for _, root := range roots {
		candidates = append(candidates, root+`\bin\bash.exe`, root+`\usr\bin\bash.exe`)
	}
	if onPath != "" {
		folded := strings.ToLower(strings.ReplaceAll(filepath.Clean(onPath), "/", `\`))
		if !slices.ContainsFunc(windowsBashStubs, func(stub string) bool { return strings.Contains(folded, stub) }) {
			candidates = append(candidates, onPath)
		}
	}
	return strs.Unique(candidates)
}

// posixBashDirs lists where bash lives when PATH does not name it: the distribution's own folders, then the Nix profiles, since NixOS
// and nix-darwin have no /usr/bin/bash and a service unit's PATH names none of them.
var posixBashDirs = []string{"/usr/bin", "/bin", "/run/current-system/sw/bin", "/etc/profiles/per-user/$USER/bin", "$HOME/.nix-profile/bin",
	"/nix/var/nix/profiles/default/bin"}

// PosixBashCandidates returns bash candidates for a POSIX host whose PATH has no bash (a systemd, launchd, or cron launch). The login
// shell counts only when it is bash: commands are bash syntax, and zsh or dash read a redirection on a descriptor above 9 differently.
func PosixBashCandidates(getenv func(string) string) []string {
	var candidates []string
	for _, dir := range posixBashDirs {
		unset := false
		expanded := os.Expand(dir, func(name string) string {
			value := getenv(name)
			unset = unset || value == ""
			return value
		})
		// A folder naming an unset variable would point somewhere else entirely.
		if !unset {
			candidates = append(candidates, filepath.Join(expanded, "bash"))
		}
	}
	if shell := getenv("SHELL"); filepath.Base(shell) == "bash" {
		candidates = append(candidates, shell)
	}
	return strs.Unique(candidates)
}

// bashStarts reports whether an existing bash actually runs: a file can still be broken or a launcher stub.
func bashStarts(candidate string) bool {
	out, err := run(context.Background(), command{argv: []string{candidate, "-c", "exit 0"}, env: proc.Machine(), timeout: 5 * time.Second})
	return err == nil && out.code == 0
}

// Bash resolves the bash binary icebath runs commands with, or "" when there is none. On Windows icebath's own Git for Windows comes
// first, then the override (or ICEBATH_GIT_BASH_PATH), the Git for Windows installs, and PATH without its stubs, each started once to
// prove it works. Elsewhere PATH comes first, then the distribution and Nix folders, then the login shell when it is bash.
func (h *Packages) Bash(override, path string) string {
	onPath := Which("bash", path)
	if runtime.GOOS == "windows" {
		// The staged copy is started too: a damaged or blocked bash.exe falls through to the other installs.
		if staged := h.GitBash(); staged != "" && bashStarts(staged) {
			return staged
		}
		if override == "" {
			override = strings.TrimSpace(os.Getenv(GitBashEnv))
		}
		for _, candidate := range WindowsBashCandidates(override, onPath, os.Getenv) {
			if fsx.IsFile(candidate) && bashStarts(candidate) {
				return candidate
			}
		}
		return ""
	}
	if override != "" && fsx.Executable(override) {
		return override
	}
	if onPath != "" {
		return onPath
	}
	for _, candidate := range PosixBashCandidates(os.Getenv) {
		if fsx.Executable(candidate) {
			return candidate
		}
	}
	return ""
}
