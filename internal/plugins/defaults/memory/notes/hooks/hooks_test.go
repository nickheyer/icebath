package hooks

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	review "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

type waitingDriver struct {
	waited chan string
	hold   chan struct{}
}

func (*waitingDriver) Sources() []runner.Source { return nil }

func (*waitingDriver) Drive(ctx context.Context, _ *runner.Run) (runner.Reply, error) {
	<-ctx.Done()
	return runner.Reply{Stopped: true}, ctx.Err()
}

func (*waitingDriver) Note(context.Context, string, string) error { return nil }
func (*waitingDriver) Idle(string) bool                           { return false }

func (d *waitingDriver) Quiet(session string) <-chan struct{} {
	select {
	case d.waited <- session:
	default:
	}
	return d.hold
}

func deletedHook(t *testing.T, cfg *config.Config, reviews *review.Reviews) hooks.Hook {
	t.Helper()
	hs := hookset{memory: &memory.Registry{}, sessions: &sessions.Registry{}, reviews: reviews}
	for _, hk := range hs.Hooks(cfg) {
		if hk.Point == hooks.SessionDelete {
			return hk
		}
	}
	t.Fatal("SessionDelete hook not found")
	return hooks.Hook{}
}

func TestSessionDeleteHookStopsReviewsForHardDeletesOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	deferAgeKey := auxiliary.Task{Name: memoryconfig.ReviewTask}.Key(memoryconfig.ReviewDeferAge)
	if err := cfg.Set(deferAgeKey, "10m"); err != nil {
		t.Fatal(err)
	}
	stores := &sessions.Registry{}
	host := runner.New(cfg, nil, stores, nil)
	drv := &waitingDriver{waited: make(chan string, 16), hold: make(chan struct{})}
	host.Register(drv)
	reviews := review.Register(&host.Registry, nil, stores, nil, nil)
	t.Cleanup(func() {
		close(drv.hold)
		_ = host.Close()
		cfg.Close()
	})
	hk := deletedHook(t, cfg, reviews)

	startAndPark := func(t *testing.T, id string) {
		t.Helper()
		started, err := reviews.Start(cfg, id, review.Memory, "", false)
		if err != nil || !started {
			t.Fatalf("Start(%q) = (%v, %v), want (true, nil)", id, started, err)
		}
		deadline := time.After(5 * time.Second)
		for {
			select {
			case got := <-drv.waited:
				if got == id {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for review %q to park", id)
			}
		}
	}

	waitFreed := func(t *testing.T, id string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			started, err := reviews.Start(cfg, id, review.Memory, "", false)
			if err != nil {
				t.Fatalf("Start(%q) error = %v", id, err)
			}
			if started {
				// Cancel the probe review we just started so the slot stays clean.
				reviews.Deleted([]string{id})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("review for %q was not stopped after delete hook", id)
	}

	for _, reason := range []string{"delete", "prune", "empty_sweep"} {
		t.Run("stops review on "+reason, func(t *testing.T) {
			mainID := "main-" + reason
			extraID := "extra-" + reason
			startAndPark(t, mainID)
			startAndPark(t, extraID)

			if _, err := hk.Run(t.Context(), hooks.Deleted{Session: mainID, IDs: []string{extraID}, Reason: reason}); err != nil {
				t.Fatalf("hook.Run(%q) error = %v", reason, err)
			}
			waitFreed(t, mainID)
			waitFreed(t, extraID)
		})
	}

	t.Run("archive leaves review running", func(t *testing.T) {
		startAndPark(t, "arch-main")
		startAndPark(t, "arch-extra")

		if _, err := hk.Run(t.Context(), hooks.Deleted{Session: "arch-main", IDs: []string{"arch-extra"}, Reason: "archive"}); err != nil {
			t.Fatalf("hook.Run(archive) error = %v", err)
		}
		for _, id := range []string{"arch-main", "arch-extra"} {
			if started, err := reviews.Start(cfg, id, review.Memory, "", false); err != nil || started {
				t.Fatalf("Start(%q) after archive = (%v, %v), want (false, nil) (still running)", id, started, err)
			}
		}
		reviews.Deleted([]string{"arch-main", "arch-extra"})
	})
}
