//go:build !windows

package server

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Verify a typed line runs in the shell found by its name or its path with the arguments of that shell's kind, and in the login shell
// when the chosen one is not on this computer.
func TestTheLineShellGetsTheArgumentsOfItsKind(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"fish", "pwsh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"PATH": dir, "SHELL": filepath.Join(dir, "fish")}
	for shell, want := range map[string][]string{
		"fish":                     {filepath.Join(dir, "fish"), "-c", "ls"},
		filepath.Join(dir, "pwsh"): {filepath.Join(dir, "pwsh"), "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "ls"},
		"":                         {filepath.Join(dir, "fish"), "-c", "ls"},
		"missing-shell":            {filepath.Join(dir, "fish"), "-c", "ls"},
	} {
		if got := shellCommand(shell, "ls", env).Args; !slices.Equal(got, want) {
			t.Errorf("shellCommand(%q) = %q, want %q", shell, got, want)
		}
	}
}
