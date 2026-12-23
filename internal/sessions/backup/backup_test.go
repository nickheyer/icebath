package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// TestRestoredBeginsANewEpoch verifies that restoring a database snapshot holding an older live epoch for this process
// advances the epoch past the pre-restore value.
func TestRestoredBeginsANewEpoch(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	first, err := store.Epochs().BeginEpoch(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if copied, err := store.Admin().BackupTo(ctx, snapshot, 0); err != nil || !copied {
		t.Fatalf("BackupTo = %v, %v", copied, err)
	}
	second, err := store.Epochs().BeginEpoch(ctx, "second")
	if err != nil {
		t.Fatal(err)
	}
	if restored, err := store.Admin().RestoreFrom(ctx, snapshot, nil); err != nil || !restored {
		t.Fatalf("RestoreFrom = %v, %v", restored, err)
	}
	if held, ok, err := store.Epochs().CurrentEpoch(ctx); err != nil || !ok || held != first {
		t.Fatalf("restored CurrentEpoch = %d, %v, %v; want %d", held, ok, err, first)
	}
	if err := (kept{sessions: host}).Restored(backup.Scope{Shared: true}); err != nil {
		t.Fatal(err)
	}
	now, ok, err := store.Epochs().CurrentEpoch(ctx)
	if err != nil || !ok || now <= second {
		t.Fatalf("post-restore CurrentEpoch = %d, %v, %v; want > %d", now, ok, err, second)
	}
}
