package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// closeStore stubs a sessions.Store with Epochs and Runtime for keepOrphans tests.
type closeStore struct {
	sessions.Store
	mu     sync.Mutex
	live   map[string]bool
	stored map[string][]string
}

type closeEpochs struct{ authority.Epochs }

func (closeEpochs) CurrentEpoch(context.Context) (authority.Epoch, bool, error) {
	return 1, true, nil
}

type closeRuntime struct {
	authority.Runtime
	store *closeStore
}

func (r closeRuntime) StoreViewerClose(_ context.Context, _ authority.Epoch, session, record string) error {
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	if r.store.stored == nil {
		r.store.stored = map[string][]string{}
	}
	r.store.stored[session] = append(r.store.stored[session], record)
	return nil
}

func (s *closeStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s}
}

func (s *closeStore) Epochs() authority.Epochs { return closeEpochs{} }

func (s *closeStore) Runtime() authority.Runtime { return closeRuntime{store: s} }

func (s *closeStore) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	s.mu.Lock()
	ok := s.live[id]
	s.mu.Unlock()
	if !ok {
		return nil, sessions.ErrNotFound
	}
	return &sessionsv1.Session{Id: id, Profile: "default"}, nil
}

func closeTestAgent(t *testing.T, live ...string) (*Agent, *closeStore) {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	emptyChoices := func(*config.Config) func() []config.Option {
		return func() []config.Option { return nil }
	}
	noProviders := func(*config.Config) []provider.Kept { return nil }
	agentconfig.Register(cfg, emptyChoices, emptyChoices, noProviders, emptyChoices)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if grace := cfg.In("default").GetDuration(agentconfig.OrphanEndGrace); grace <= 0 {
		t.Fatalf("OrphanEndGrace = %v, want > 0", grace)
	}
	host := sessions.New(cfg, nil)
	st := &closeStore{live: map[string]bool{}}
	for _, id := range live {
		st.live[id] = true
	}
	host.Register(st)
	a := &Agent{ctx: t.Context(), config: cfg, sessions: &host.Registry}
	t.Cleanup(a.working.Wait)
	return a, st
}

func TestKeepOrphansWithNilPendingAndStoredOrphan(t *testing.T) {
	a, st := closeTestAgent(t, "s1")
	timer := time.NewTimer(time.Hour)
	t.Cleanup(func() { timer.Stop() })
	a.closes.orphans = map[string]*orphanTimer{
		"s1": {timer: timer, at: time.Now().Add(time.Hour), close: newViewerClose(endRestarted, time.Now().Add(time.Hour), false)},
	}
	// a.closes.pending is intentionally nil (no immediate close was ever pended in this process).
	a.keepOrphans(nil)

	if timer.Stop() {
		t.Error("expected orphan timer to be stopped by keepOrphans")
	}
	if a.closes.orphans != nil {
		t.Errorf("expected a.closes.orphans to be nil, got %v", a.closes.orphans)
	}
	if len(st.stored) != 0 {
		t.Errorf("expected no StoreViewerClose calls, got %v", st.stored)
	}
}

func TestKeepOrphansMixedWithNilPending(t *testing.T) {
	a, st := closeTestAgent(t, "stored", "vanished", "heldOnly")
	now := time.Now().Truncate(time.Second)

	storedTimer := time.NewTimer(time.Hour)
	t.Cleanup(func() { storedTimer.Stop() })
	vanishedAt := now.Add(3 * time.Minute)
	vanishedTimer := time.NewTimer(time.Hour)
	t.Cleanup(func() { vanishedTimer.Stop() })

	a.closes.orphans = map[string]*orphanTimer{
		"stored":   {timer: storedTimer, at: now.Add(time.Hour), close: newViewerClose(endRestarted, now.Add(time.Hour), false)},
		"vanished": {timer: vanishedTimer, at: vanishedAt, close: nil},
	}

	storedRun := runFor("stored")
	storedRun.surface = "tui"
	storedRun.life.active = now

	heldOnlyRun := runFor("heldOnly")
	heldOnlyRun.surface = "tui"
	heldOnlyRun.life.active = now

	a.keepOrphans([]*run{storedRun, heldOnlyRun})

	if storedTimer.Stop() || vanishedTimer.Stop() {
		t.Error("expected all orphan timers to be stopped")
	}
	if _, ok := st.stored["stored"]; ok {
		t.Errorf("expected already-stored orphan close not to be overwritten, got %v", st.stored["stored"])
	}
	if got := st.stored["vanished"]; len(got) != 1 {
		t.Fatalf("vanished stored closes = %d, want 1", len(got))
	} else {
		vc := viewerCloseOf(got[0])
		if vc.reason != endRestarted || !vc.at.Equal(vanishedAt) {
			t.Errorf("vanished close = (reason=%q, at=%v), want (reason=%q, at=%v)", vc.reason, vc.at, endRestarted, vanishedAt)
		}
	}
	if got := st.stored["heldOnly"]; len(got) != 1 {
		t.Fatalf("heldOnly stored closes = %d, want 1", len(got))
	} else {
		vc := viewerCloseOf(got[0])
		if vc.reason != endRestarted || vc.at.Before(now.Add(restartIdle)) {
			t.Errorf("heldOnly close = (reason=%q, at=%v), want reason=%q and at >= %v", vc.reason, vc.at, endRestarted, now.Add(restartIdle))
		}
	}
}

func TestKeepOrphansSkipsPending(t *testing.T) {
	a, st := closeTestAgent(t, "pendingHeld", "pendingVanished")
	now := time.Now().Truncate(time.Second)

	vanishedTimer := time.NewTimer(time.Hour)
	t.Cleanup(func() { vanishedTimer.Stop() })

	a.closes.pending = map[string]*viewerClose{
		"pendingHeld":     newViewerClose(EndClientClose, time.Time{}, false),
		"pendingVanished": newViewerClose(EndClientClose, time.Time{}, false),
	}
	a.closes.orphans = map[string]*orphanTimer{
		"pendingVanished": {timer: vanishedTimer, at: now.Add(3 * time.Minute), close: nil},
	}

	r := runFor("pendingHeld")
	r.surface = "tui"
	r.life.active = now

	a.keepOrphans([]*run{r})

	if vanishedTimer.Stop() {
		t.Error("expected vanished timer to be stopped")
	}
	if len(st.stored) != 0 {
		t.Errorf("expected pending closes to be skipped, got %v", st.stored)
	}
}
