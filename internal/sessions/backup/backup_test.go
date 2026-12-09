package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// A restore over the session database of a copy taken while this process held an epoch on it leaves that epoch live in the restored
// file. Once the stores take the files up again, this process holds a new epoch above every one handed out, which took the copy's over
// (upstream test_restore_refuses_live_authority_without_changing_data: the epoch after a restore is above the one before it)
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
		t.Fatalf("the copy answered %v, %v", copied, err)
	}
	second, err := store.Epochs().BeginEpoch(ctx, "second")
	if err != nil {
		t.Fatal(err)
	}
	if restored, err := store.Admin().RestoreFrom(ctx, snapshot, nil); err != nil || !restored {
		t.Fatalf("the restore answered %v, %v", restored, err)
	}
	if held, ok, err := store.Epochs().CurrentEpoch(ctx); err != nil || !ok || held != first {
		t.Fatalf("the restored file holds the epoch %d, %v, %v of this process; want %d, the one the copy held", held, ok, err, first)
	}
	if err := (kept{sessions: host}).Restored(backup.Scope{Shared: true}); err != nil {
		t.Fatal(err)
	}
	now, ok, err := store.Epochs().CurrentEpoch(ctx)
	if err != nil || !ok || now <= second {
		t.Fatalf("after the restore this process holds the epoch %d, %v, %v; want one above %d", now, ok, err, second)
	}
}
