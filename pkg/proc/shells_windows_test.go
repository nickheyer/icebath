//go:build windows

package proc

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Verify the shells of a Windows computer include its command interpreter, each once and each a file, sorted by name.
func TestShellsOfWindowsHoldTheCommandInterpreter(t *testing.T) {
	shells := Shells()
	if !slices.ContainsFunc(shells, func(shell string) bool { return ShellKind(shell) == ShellCmd }) {
		t.Errorf("Shells = %q, want the command interpreter among them", shells)
	}
	seen := map[string]bool{}
	for _, shell := range shells {
		if info, err := os.Stat(shell); err != nil || info.IsDir() {
			t.Errorf("Shells gave %s, which is no file", shell)
		}
		if key := strings.ToLower(shell); seen[key] {
			t.Errorf("Shells gave %s twice", shell)
		} else {
			seen[key] = true
		}
	}
	if !slices.IsSortedFunc(shells, func(a, b string) int {
		return strings.Compare(strings.ToLower(filepath.Base(a)), strings.ToLower(filepath.Base(b)))
	}) {
		t.Errorf("Shells = %q, want them sorted by name", shells)
	}
}
