package sessions

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func openTestStore(t *testing.T, dir string) (*store, *running.Self) {
	t.Helper()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	host.Running(self)
	sqliteconfig.Register(cfg)
	Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	st, err := host.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		self.Close()
		cfg.Close()
	})
	return st.(*store), self
}

func TestExitedCreatorSessionCanBeReclaimedAndCleanedUp(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()

	// Process 1 creates a session, owns it, then exits (simulating a server restart).
	first, firstSelf := openTestStore(t, dir)
	created, err := first.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "telegram", Surface: "telegram"})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Own(ctx, created.GetId()); err != nil {
		t.Fatal(err)
	}
	// Also create a second idle session to test cleanup after restart.
	oldHistory, err := first.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}

	// Process 2 starts after Process 1 has exited.
	second, _ := openTestStore(t, dir)

	// Reclaiming the chat-app session succeeds once Process 1 is gone.
	if err := second.Own(ctx, created.GetId()); err != nil {
		t.Fatalf("Own() after creator exited failed: %v", err)
	}

	// Cleanup dry-run and real prune both include and delete the exited process's idle session.
	filter := &sessionsv1.Filter{Ids: []string{oldHistory.GetId()}, IncludeEmpty: true}
	dry, err := second.Prune(ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.GetSessions()) != 1 {
		t.Fatalf("dry-run prune listed %d sessions, want 1", len(dry.GetSessions()))
	}
	realPrune, err := second.Prune(ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: false})
	if err != nil {
		t.Fatal(err)
	}
	if realPrune.GetDeleted() != 1 {
		t.Fatalf("real prune deleted %d sessions, want 1", realPrune.GetDeleted())
	}
}

func TestLiveForeignCreatorRemainsIsolatedAndSparedFromCleanup(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()

	first, _ := openTestStore(t, dir)
	created, err := first.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"})
	if err != nil {
		t.Fatal(err)
	}
	// Process 1 is still alive even without an active owner lock.
	second, _ := openTestStore(t, dir)

	if err := second.Own(ctx, created.GetId()); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("Own() while creator is still alive = %v, want *sessions.Elsewhere", err)
	}

	filter := &sessionsv1.Filter{Ids: []string{created.GetId()}, IncludeEmpty: true}
	dry, err := second.Prune(ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.GetSessions()) != 0 || dry.GetOwned() != 1 {
		t.Fatalf("dry-run prune listed %d sessions (owned=%d), want 0 listed and 1 spared", len(dry.GetSessions()), dry.GetOwned())
	}
	dryArch, err := second.Archive(ctx, filter, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(dryArch.GetSessions()) != 0 || dryArch.GetOwned() != 1 {
		t.Fatalf("dry-run archive listed %d sessions (owned=%d), want 0 listed and 1 spared", len(dryArch.GetSessions()), dryArch.GetOwned())
	}
}
