package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/outages"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Verify that idle caps waits for distant scheduled jobs at wallCheck so suspends or clock jumps do not delay runs.
func TestIdleCapsLongWaitsAtWallCheck(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, nil, &stores.Registry, nil)
	cronconfig.Register(cfg, host)
	host.Serve()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		stores.Close()
		cfg.Close()
	})
	s := New(cfg, host, nil, nil)
	store := storeOf(cfg)
	job := &Job{
		ID:        "later",
		Name:      "Later",
		NoAgent:   true,
		Enabled:   true,
		State:     Scheduled,
		Schedule:  Schedule{Kind: KindInterval, Every: 4 * time.Hour},
		NextRunAt: time.Now().Add(4 * time.Hour),
	}
	if err := store.Change(t.Context(), func([]*Job) ([]*Job, error) { return []*Job{job}, nil }); err != nil {
		t.Fatal(err)
	}
	if wait := s.idle(0); wait <= 0 || wait > wallCheck {
		t.Fatalf("idle(0) = %v, want positive duration at most %v", wait, wallCheck)
	}
}

// Verify that scheduledAt wakes at claim expiry for live claims, returns zero for local runs, and polls at Tick for external locks.
func TestScheduledAtHeldBehavior(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, nil, &stores.Registry, nil)
	cronconfig.Register(cfg, host)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		stores.Close()
		cfg.Close()
	})
	store := storeOf(cfg)
	now := time.Now().Truncate(time.Second)
	holds := &outages.Book{}
	claimAt := now.Add(-time.Minute)
	claimed := &Job{
		ID:        "claimed",
		Enabled:   true,
		State:     Scheduled,
		Schedule:  Schedule{Kind: KindInterval, Every: time.Hour},
		NextRunAt: now.Add(-time.Minute),
		Claim:     &FireClaim{At: claimAt, By: clocks.Claimant("other-host", os.Getpid(), "tok")},
	}
	if got, want := scheduledAt(cfg, store, holds, claimed, now, false, false), claimAt.Add(clocks.Life); !got.Equal(want) {
		t.Fatalf("live claim scheduledAt = %v, want %v", got, want)
	}
	release, ok, err := fsx.TryLock(store.running("busy-job"))
	if err != nil || !ok {
		t.Fatalf("TryLock failed: ok=%v err=%v", ok, err)
	}
	defer release()
	locked := &Job{
		ID:        "busy-job",
		Enabled:   true,
		State:     Scheduled,
		Schedule:  Schedule{Kind: KindInterval, Every: time.Hour},
		NextRunAt: now.Add(-time.Minute),
	}
	if got := scheduledAt(cfg, store, holds, locked, now, false, true); !got.IsZero() {
		t.Fatalf("local busy job scheduledAt = %v, want zero", got)
	}
	wantTick := now.Add(max(cfg.GetDuration(cronconfig.Tick), time.Second))
	if got := scheduledAt(cfg, store, holds, locked, now, false, false); !got.Equal(wantTick) {
		t.Fatalf("external busy job scheduledAt = %v, want %v", got, wantTick)
	}
}
