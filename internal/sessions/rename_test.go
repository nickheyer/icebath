package sessions_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestRenameProfileRefusesQueuedAdmissionBeforeMovingFolder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	profiles := profile.New(cfg)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	profiles.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	profiles.Register(host)

	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(cfg.ProfileDir("work"), "marker.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})

	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	sess, err := store.Create(ctx, &sessionsv1.Session{Profile: "work", Source: "tui", Title: "Active task"})
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := store.Epochs().BeginEpoch(ctx, "rename-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Ledger().Admit(ctx, authority.Input{
		Epoch:     epoch,
		Principal: authority.PrincipalLocal.With(host.Key()),
		Session:   sess.GetId(),
		Request:   "queued-1",
		Payload:   map[string]any{"text": "still waiting"},
	}); err != nil {
		t.Fatal(err)
	}

	_, err = profiles.Rename("work", "renamed", profile.Asking{})
	if err == nil {
		t.Fatal("expected Rename to refuse profile with queued admission")
	}
	if !strings.Contains(err.Error(), sess.GetId()) {
		t.Fatalf("Rename error = %q, want busy session ID %q", err.Error(), sess.GetId())
	}
	if !fsx.IsDir(cfg.ProfileDir("work")) || fsx.Lexists(cfg.ProfileDir("renamed")) {
		t.Fatalf("folders changed after refused rename: work exists=%v renamed exists=%v",
			fsx.IsDir(cfg.ProfileDir("work")), fsx.Lexists(cfg.ProfileDir("renamed")))
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "keep" {
		t.Fatalf("marker after refused rename = (%q, %v), want keep", got, err)
	}
}
