package runtimes

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Verify that DeleteProfile and MoveProfile remove filtered plugins copies beside external plugins files while preserving the source file.
func TestProfileDeleteAndMoveRemoveExternalFilteredCopies(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	nemorelayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	externalDir := t.TempDir()
	external := filepath.Join(externalDir, "plugins.toml")
	if err := os.WriteFile(external, []byte("[[components]]\nkind = \"guard\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := New(cfg, nil, nil)

	// Delete: capture external plugins path in StopProfile, remove profile dir, then verify DeleteProfile cleans up the external copy.
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.In("work").Set(nemorelayconfig.PluginsFile, external); err != nil {
		t.Fatal(err)
	}
	workCopy, err := Copied(external, "work", []string{"guard"}, bridge.Report{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.StopProfile("work"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(cfg.ProfileDir("work")); err != nil {
		t.Fatal(err)
	}
	cfg.Forget("work")
	if err := rt.DeleteProfile("work"); err != nil {
		t.Fatal(err)
	}
	if fsx.Exists(workCopy) {
		t.Fatalf("external filtered copy %s still exists after DeleteProfile", workCopy)
	}
	if !fsx.Exists(external) {
		t.Fatalf("source plugins file %s was removed by DeleteProfile", external)
	}

	// Move: verify MoveProfile removes the old profile's filtered copy beside the renamed profile's plugins file.
	if err := os.MkdirAll(cfg.ProfileDir("team"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.In("team").Set(nemorelayconfig.PluginsFile, external); err != nil {
		t.Fatal(err)
	}
	oldCopy, err := Copied(external, "old", []string{"guard"}, bridge.Report{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.MoveProfile("old", "team"); err != nil {
		t.Fatal(err)
	}
	if fsx.Exists(oldCopy) {
		t.Fatalf("old external filtered copy %s still exists after MoveProfile", oldCopy)
	}
	if !fsx.Exists(external) {
		t.Fatalf("source plugins file %s was removed by MoveProfile", external)
	}
}
