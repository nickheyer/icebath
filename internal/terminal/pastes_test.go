package terminal

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Verify a sandbox mounts the pastes folder ProfileService.CollapsePaste writes to, that a sandbox path in it maps back to the file on
// this computer, and that a message naming a paste by its path on this computer names it where the sandbox sees it.
func TestASandboxReadsTheCollapsedPastes(t *testing.T) {
	if !slices.Contains(CacheDirs, "pastes") || slices.Contains(CacheDirs, "composer-pastes") {
		t.Fatalf("CacheDirs = %q, want the pastes folder mounted", CacheDirs)
	}
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := New(cfg, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	profile := cfg.ProfileDir("default")
	pastes := filepath.Join(profile, "pastes")
	_, folders := Handed(cfg, SandboxProfile, Skills{})
	if !slices.ContainsFunc(folders, func(m Mount) bool { return m.Sandbox == SandboxProfile+"/pastes" && m.Host == pastes }) {
		t.Errorf("Handed mounts %v, want %s at %s", folders, pastes, SandboxProfile+"/pastes")
	}
	if got := cached(profile, SandboxProfile, SandboxProfile+"/pastes/paste_1_120000.txt"); got != filepath.Join(pastes, "paste_1_120000.txt") {
		t.Errorf("cached(sandbox paste) = %q", got)
	}
	message := "Look at this. [Pasted text #1: 40 lines → " + filepath.Join(pastes, "paste_1_120000.txt") + "]"
	want := "Look at this. [Pasted text #1: 40 lines → " + SandboxProfile + "/pastes/paste_1_120000.txt]"
	if got := visibleIn(message, profile, SandboxProfile); got != want {
		t.Errorf("visibleIn(message) = %q, want %q", got, want)
	}
	if got := visibleIn("Nothing to map in "+profile+"/notes.txt", profile, SandboxProfile); got != "Nothing to map in "+profile+"/notes.txt" {
		t.Errorf("visibleIn rewrote a path outside the cache folders: %q", got)
	}
	if got := host.VisibleIn(cfg, message); got != message {
		t.Errorf("VisibleIn on this computer = %q, want the message unchanged", got)
	}
}
