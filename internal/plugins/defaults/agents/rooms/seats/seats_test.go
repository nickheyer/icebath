package seats

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestWatchedAndEndedConcurrency verifies that Watch updates do not block on SQLite writes, persist asynchronously via follow, and never
// race with ended reading g.session.
func TestWatchedAndEndedConcurrency(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	host := runner.New(cfg, &tools.Registry{}, &sessions.Registry{}, nil)
	store := room.New(cfg, host)
	t.Cleanup(func() { store.Close() })
	gate := approvals.New(cfg, &auxiliary.Auxiliary{}, nil)
	s := New(cfg, store, host, nil, gate)

	ctx := t.Context()
	secret, err := store.Secret(ctx)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := store.Authority(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	claims := link.Claims{
		ID:           "grant-test",
		Room:         "room-1",
		Home:         "install:home",
		Authority:    "install:home",
		Epoch:        1,
		Member:       "default",
		Installation: authority,
		Profile:      "default",
		Policy:       strings.Repeat("ab", 32),
		Issued:       now.UnixMilli(),
		Expires:      now.Add(time.Hour).UnixMilli(),
		Horizon:      now.Add(2 * time.Hour).UnixMilli(),
	}
	token, err := link.Issue(secret, claims)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reserve(ctx, claims.Guest()); err != nil {
		t.Fatal(err)
	}

	// Verify Watch overlays live prompt/session state immediately and persists asynchronously before ended finalizes.
	kept, _, err := store.AdmitGuest(ctx, room.GuestRun{
		Scope:      claims.Scope(),
		Task:       "dtask:live",
		Generation: 1,
		Run:        "gr_live",
		Origin:     origin(claims.Scope(), "dtask:live", 1),
		Profile:    "default",
		Room:       claims.Room,
		Member:     claims.Member,
		Epoch:      claims.Epoch,
		Digest:     "digest-live",
		Session:    "sess-initial",
	})
	if err != nil {
		t.Fatal(err)
	}
	kept.Status = room.GuestRunning
	g := &guest{run: kept, settings: cfg, session: kept.Session, changed: make(chan struct{}, 1), done: make(chan struct{}), seq: 1}
	s.mu.Lock()
	s.running[kept.Run] = g
	s.mu.Unlock()

	followCtx, cancelFollow := context.WithCancel(ctx)
	followed := make(chan struct{})
	go func() {
		defer close(followed)
		s.follow(followCtx, g)
	}()
	t.Cleanup(func() {
		cancelFollow()
		<-followed
	})

	s.watched(g, runner.Step{
		Continued: "sess-continued",
		Prompted:  true,
		Approvals: []runner.Approval{{ID: "ask-1", Command: "ls", Choices: []runner.Choice{{Value: approvals.Once}, {Value: approvals.Deny}}}},
	})

	live, err := s.Status(ctx, cfg, token, kept.Run)
	if err != nil {
		t.Fatal(err)
	}
	if live.Status != room.GuestWaiting || live.Session != "sess-continued" || len(live.Approvals) != 1 || live.Approvals[0].ID != "ask-1" {
		t.Fatalf("live Status after watched = %+v, want waiting on ask-1 in sess-continued", live)
	}

	// Wait for background follow to persist the wait state to SQLite.
	deadline := time.Now().Add(5 * time.Second)
	for {
		persisted, err := store.GuestRun(ctx, claims.Scope(), kept.Run)
		if err != nil {
			t.Fatal(err)
		}
		if persisted.Status == room.GuestWaiting && persisted.Session == "sess-continued" && len(persisted.Approvals) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for async TellGuest persistence; last = %+v", persisted)
		}
		time.Sleep(10 * time.Millisecond)
	}

	s.ended(g, runner.Reply{Text: "Done."}, "")
	<-followed

	final, err := store.GuestRun(ctx, claims.Scope(), kept.Run)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != room.GuestCompleted || final.Session != "sess-continued" || final.Output != "Done." || len(final.Approvals) != 0 {
		t.Fatalf("final GuestRun = %+v, want completed in sess-continued with cleared approvals", final)
	}

	// Stress concurrent watched + follow + ended transitions to verify race freedom on g.session and g.asks.
	for i := range 20 {
		runID := fmt.Sprintf("gr_race_%d", i)
		taskID := fmt.Sprintf("dtask:race:%d", i)
		admitted, _, err := store.AdmitGuest(ctx, room.GuestRun{
			Scope:      claims.Scope(),
			Task:       taskID,
			Generation: 1,
			Run:        runID,
			Origin:     origin(claims.Scope(), taskID, 1),
			Profile:    "default",
			Room:       claims.Room,
			Member:     claims.Member,
			Epoch:      claims.Epoch,
			Digest:     fmt.Sprintf("digest-%d", i),
			Session:    "sess-0",
		})
		if err != nil {
			t.Fatal(err)
		}
		admitted.Status = room.GuestRunning
		rg := &guest{run: admitted, settings: cfg, session: "sess-0", changed: make(chan struct{}, 1), done: make(chan struct{}), seq: 1}
		s.mu.Lock()
		s.running[runID] = rg
		s.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			s.follow(ctx, rg)
		}()
		go func() {
			defer wg.Done()
			for step := range 16 {
				s.watched(rg, runner.Step{
					Continued: fmt.Sprintf("sess-%d", step+1),
					Prompted:  step%2 == 0,
					Approvals: []runner.Approval{{ID: fmt.Sprintf("ask-%d", step), Command: "pwd"}},
				})
			}
		}()
		go func() {
			defer wg.Done()
			s.ended(rg, runner.Reply{Text: "Finished."}, "")
		}()
		wg.Wait()

		settled, err := store.GuestRun(ctx, claims.Scope(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if settled.Status != room.GuestCompleted || settled.Session == "" {
			t.Fatalf("iteration %d settled = %+v, want completed with non-empty session", i, settled)
		}
	}
}
