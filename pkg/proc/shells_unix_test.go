//go:build !windows

package proc

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Verify the list of login shells gives each interactive shell it names once, sorted by name: comments, blank lines, programs that give
// no interactive shell, restricted shells, missing files and a second spelling through a linked folder are left out.
func TestShellsAreTheInteractiveShellsOfTheList(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"zsh", "bash", "nologin", "git-shell", "rbash", "fish"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	linked := filepath.Join(dir, "usr-bin")
	if err := os.Symlink(bin, linked); err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(dir, "shells")
	text := "# /etc/shells: valid login shells\n\n" + filepath.Join(bin, "zsh") + "\n" + filepath.Join(bin, "bash") + "\n" +
		filepath.Join(linked, "bash") + "\n" + filepath.Join(bin, "nologin") + "\n" + filepath.Join(bin, "git-shell") + "\n" +
		filepath.Join(bin, "rbash") + "\n" + filepath.Join(bin, "missing") + "\n  " + filepath.Join(bin, "fish") + "  \n"
	if err := os.WriteFile(list, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	got, ok := shellsIn(list)
	want := []string{filepath.Join(bin, "bash"), filepath.Join(bin, "fish"), filepath.Join(bin, "zsh")}
	if !ok || !slices.Equal(got, want) {
		t.Errorf("shellsIn = (%q, %v), want %q", got, ok, want)
	}
	if got, ok := shellsIn(filepath.Join(dir, "absent")); ok || got != nil {
		t.Errorf("shellsIn of a missing list = (%q, %v), want nothing", got, ok)
	}
	for _, shell := range Shells() {
		if info, err := os.Stat(shell); err != nil || info.IsDir() {
			t.Errorf("Shells gave %s, which is no file", shell)
		}
	}
}
