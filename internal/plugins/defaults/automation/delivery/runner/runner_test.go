package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type stubStore struct {
	sessions.Store
	records  map[string]*sessionsv1.Session
	tips     map[string]string
	tipErr   error
	getCalls int
}

func (s *stubStore) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	s.getCalls++
	if found, ok := s.records[id]; ok {
		return found, nil
	}
	return nil, sessions.ErrNotFound
}

func (s *stubStore) Tip(_ context.Context, id string) (string, error) {
	if s.tipErr != nil {
		return "", s.tipErr
	}
	return s.tips[id], nil
}

type stubSessions struct {
	store sessions.Store
}

func (s stubSessions) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s.store}
}

func deliveryTargets(t *testing.T, store *stubStore) (targets, *config.Config) {
	t.Helper()
	cfg := config.New(t.TempDir())
	stores := sessions.New(cfg, nil)
	stores.Register(stubSessions{store: store})
	host := runner.New(cfg, nil, &stores.Registry, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		stores.Close()
		cfg.Close()
	})
	return targets{registry: &host.Registry}, cfg
}

// Verify that non-failure delivery to the run's own session succeeds as a no-op even after that session was deleted.
func TestNoteSkipsDeletedOwnSession(t *testing.T) {
	store := &stubStore{tips: map[string]string{"parent": "tip"}}
	tgt, cfg := deliveryTargets(t, store)
	ctx := t.Context()
	// Empty target defaults to the run's own session.
	if err := tgt.note(ctx, cfg, "", runner.Delivery{Session: "gone", Text: "done"}); err != nil {
		t.Fatalf("empty rest own-session delivery failed: %v", err)
	}
	// Explicit target matching the deleted run session.
	if err := tgt.note(ctx, cfg, "gone", runner.Delivery{Session: "gone", Text: "done"}); err != nil {
		t.Fatalf("explicit own-session delivery failed: %v", err)
	}
	// Explicit parent target that continues to the deleted run session.
	if err := tgt.note(ctx, cfg, "parent", runner.Delivery{Session: "tip", Text: "done"}); err != nil {
		t.Fatalf("continuation own-session delivery failed: %v", err)
	}
	if store.getCalls != 0 {
		t.Fatalf("store.Get called %d times for own-session no-op, want 0", store.getCalls)
	}
}

// Verify that owned and note return non-ErrNotFound Tip errors instead of falling back to the closed parent session.
func TestOwnedReturnsTipErrors(t *testing.T) {
	errLocked := errors.New("database locked")
	store := &stubStore{
		records: map[string]*sessionsv1.Session{"parent": {Id: "parent", Profile: "default"}},
		tipErr:  errLocked,
	}
	tgt, cfg := deliveryTargets(t, store)
	ctx := t.Context()
	if _, err := tgt.owned(ctx, cfg, "parent"); !errors.Is(err, errLocked) {
		t.Fatalf("owned with Tip error = %v, want %v", err, errLocked)
	}
	if store.getCalls != 0 {
		t.Fatalf("store.Get called %d times after Tip error, want 0", store.getCalls)
	}
	if err := tgt.note(ctx, cfg, "parent", runner.Delivery{Session: "other", Text: "done"}); !errors.Is(err, errLocked) {
		t.Fatalf("note with Tip error = %v, want %v", err, errLocked)
	}
	if store.getCalls != 0 {
		t.Fatalf("store.Get called %d times after note Tip error, want 0", store.getCalls)
	}
}

// TestPullRequestReadsOwnerRepoAndNumber verifies that pullRequest reads owner/repo#number and refuses a missing number or a repository
// outside the owner/repo form.
func TestPullRequestReadsOwnerRepoAndNumber(t *testing.T) {
	if repo, n, err := pullRequest(" acme/web.app_2-x #12 "); err != nil || repo != "acme/web.app_2-x" || n != 12 {
		t.Errorf("pullRequest = %q, %d, %v, want acme/web.app_2-x, 12", repo, n, err)
	}
	for _, rest := range []string{"acme/web", "acme/web#0", "acme/web#x", "acme#3", "/web#3", "acme/#3", "a/b/c#3", "acme/w b#3", "acmé/web#3"} {
		if repo, n, err := pullRequest(rest); err == nil {
			t.Errorf("pullRequest(%q) = %q, %d, want an error", rest, repo, n)
		}
	}
}
