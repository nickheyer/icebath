//go:build windows

package proc

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Shells returns the shells of this Windows computer that run a command line, sorted by name, each once: PowerShell 7 on PATH and in
// the Program Files folders, Windows PowerShell, the command interpreter, and the bash of Git for Windows. The bash.exe of the system
// folder starts the Windows Subsystem for Linux, whose commands see other paths, so it is not one of them.
func Shells() []string {
	system, err := windows.GetSystemDirectory()
	if err != nil || system == "" {
		system = filepath.Join(cmp.Or(os.Getenv("SystemRoot"), `C:\Windows`), "System32")
	}
	var found []string
	add := func(path string) {
		if path != "" && fsx.IsFile(path) && !slices.ContainsFunc(found, func(held string) bool { return strings.EqualFold(held, path) }) {
			found = append(found, path)
		}
	}
	if path, err := exec.LookPath("pwsh"); err == nil {
		add(path)
	}
	roots := []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramW6432"), os.Getenv("ProgramFiles(x86)")}
	for _, root := range roots {
		if root == "" {
			continue
		}
		installed, _ := filepath.Glob(filepath.Join(root, "PowerShell", "*", "pwsh.exe"))
		for _, path := range installed {
			add(path)
		}
	}
	add(filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"))
	add(cmp.Or(os.Getenv("ComSpec"), filepath.Join(system, "cmd.exe")))
	if programs := os.Getenv("LOCALAPPDATA"); programs != "" {
		roots = append(roots, filepath.Join(programs, "Programs"))
	}
	for _, root := range roots {
		if root != "" {
			add(filepath.Join(root, "Git", "bin", "bash.exe"))
		}
	}
	if path, err := exec.LookPath("bash"); err == nil && !strings.EqualFold(filepath.Dir(path), system) {
		add(path)
	}
	slices.SortStableFunc(found, func(a, b string) int {
		return strings.Compare(strings.ToLower(filepath.Base(a)), strings.ToLower(filepath.Base(b)))
	})
	return found
}
