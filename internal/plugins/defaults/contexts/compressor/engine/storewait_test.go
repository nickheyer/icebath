package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// shortStoreWait is the store call timeout configured on compressors in storewait tests.
const shortStoreWait = 50 * time.Millisecond

// silentStore wraps guardStore and blocks all store calls until ctx expires once silenced.
type silentStore struct {
	*guardStore
	silent atomic.Bool
	mu     sync.Mutex
	calls  []silentCall
}

// silentCall records a store call blocked until context timeout/cancellation.
type silentCall struct {
	method  string
	bounded bool
	allowed time.Duration
	ended   error
}

// silence enables blocking mode for all subsequent store calls.
func (s *silentStore) silence() {
	s.silent.Store(true)
}

// hush blocks until ctx expires when silenced, recording the call's timeout and error.
func (s *silentStore) hush(ctx context.Context, method string) (bool, error) {
	if !s.silent.Load() {
		return false, nil
	}
	deadline, bounded := ctx.Deadline()
	allowed := time.Until(deadline)
	<-ctx.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, silentCall{method: method, bounded: bounded, allowed: allowed, ended: ctx.Err()})
	return true, ctx.Err()
}

// unanswered returns recorded blocked calls.
func (s *silentStore) unanswered() []silentCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func (s *silentStore) PatchAtTip(ctx context.Context, id string, patch map[string]any) (string, error) {
	if hushed, err := s.hush(ctx, "PatchAtTip"); hushed {
		return "", err
	}
	return s.guardStore.PatchAtTip(ctx, id, patch)
}

func (s *silentStore) ConfigValue(ctx context.Context, id, key string) (json.RawMessage, error) {
	if hushed, err := s.hush(ctx, "ConfigValue "+key); hushed {
		return nil, err
	}
	return s.guardStore.ConfigValue(ctx, id, key)
}

func (s *silentStore) RecordCooldown(ctx context.Context, id string, until time.Time, failure string) {
	if hushed, _ := s.hush(ctx, "RecordCooldown"); hushed {
		return
	}
	s.guardStore.RecordCooldown(ctx, id, until, failure)
}

func (s *silentStore) ClearCooldown(ctx context.Context, id string) {
	if hushed, _ := s.hush(ctx, "ClearCooldown"); hushed {
		return
	}
	s.guardStore.ClearCooldown(ctx, id)
}

func (s *silentStore) ActiveCooldown(ctx context.Context, id string, at time.Time) (time.Time, string, error) {
	if hushed, err := s.hush(ctx, "ActiveCooldown"); hushed {
		return time.Time{}, "", err
	}
	return s.guardStore.ActiveCooldown(ctx, id, at)
}

func (s *silentStore) CooldownSnapshot(ctx context.Context, id string) (sessions.CooldownSnapshot, error) {
	if hushed, err := s.hush(ctx, "CooldownSnapshot"); hushed {
		return sessions.CooldownSnapshot{}, err
	}
	return s.guardStore.CooldownSnapshot(ctx, id)
}

func (s *silentStore) RestoreCooldown(ctx context.Context, id string, snapshot sessions.CooldownSnapshot) error {
	if hushed, err := s.hush(ctx, "RestoreCooldown"); hushed {
		return err
	}
	return s.guardStore.RestoreCooldown(ctx, id, snapshot)
}

func (s *silentStore) Counters(ctx context.Context, id string) (sessions.Counters, error) {
	if hushed, err := s.hush(ctx, "Counters"); hushed {
		return sessions.Counters{}, err
	}
	return s.guardStore.Counters(ctx, id)
}

func (s *silentStore) SetCounter(ctx context.Context, id string, counter sessions.Counter, value int) error {
	if hushed, err := s.hush(ctx, "SetCounter"); hushed {
		return err
	}
	return s.guardStore.SetCounter(ctx, id, counter, value)
}

func (s *silentStore) Overloaded(ctx context.Context, id string) (int, bool, error) {
	if hushed, err := s.hush(ctx, "Overloaded"); hushed {
		return 0, false, err
	}
	return s.guardStore.Overloaded(ctx, id)
}

func (s *silentStore) SetRecovery(ctx context.Context, id string, deadline time.Time) error {
	if hushed, err := s.hush(ctx, "SetRecovery"); hushed {
		return err
	}
	return s.guardStore.SetRecovery(ctx, id, deadline)
}

// waitRig creates a compressor with store timeout set to shortStoreWait, bound to session s1 on store.
func waitRig(t *testing.T, store *silentStore, values map[string]any) (contexts.Engine, *contexts.Env) {
	t.Helper()
	settings := compressorSettings(t, values)
	limited := defaultLimits()
	limited.store = shortStoreWait
	engine := kinds{slots: make(chan struct{}, preparedPasses), limits: limited}.Kinds()[0].New()
	env := &contexts.Env{Config: settings, Session: "s1", Store: store, Route: provider.Route{Provider: "acme", Model: "big-1"},
		Window: 200_000}
	engine.Bind(env)
	return engine, env
}

// endsWithin runs call in a goroutine and fails if it blocks past lockWait.
func endsWithin(t *testing.T, what string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	select {
	case <-done:
	case <-time.After(lockWait):
		t.Fatalf("%s did not return while store was blocked", what)
	}
}

// heldToTheWait verifies that every named method was invoked and bounded by shortStoreWait with DeadlineExceeded.
func heldToTheWait(t *testing.T, store *silentStore, methods ...string) {
	t.Helper()
	calls := store.unanswered()
	for _, method := range methods {
		if !slices.ContainsFunc(calls, func(call silentCall) bool { return call.method == method }) {
			t.Errorf("store was not called for %s; calls=%+v", method, calls)
		}
	}
	for _, call := range calls {
		if !call.bounded || call.allowed > shortStoreWait {
			t.Errorf("%s timeout=%s (bounded=%v), exceeded shortStoreWait=%s", call.method, call.allowed, call.bounded, shortStoreWait)
		}
		if !errors.Is(call.ended, context.DeadlineExceeded) {
			t.Errorf("%s ended with %v, want DeadlineExceeded", call.method, call.ended)
		}
	}
}

// Verify that Due returns within storeWait when the store hangs during cooldown refresh, preserving the active local cooldown.
func TestAStoreThatNeverAnswersHoldsDueNoLongerThanTheStoreWait(t *testing.T) {
	t.Parallel()
	store := &silentStore{guardStore: newGuardStore()}
	store.RecordCooldown(t.Context(), "s1", time.Now().Add(10*time.Minute), "Summary model failed.")
	engine, _ := waitRig(t, store, nil)
	tokens := engine.Status().Threshold
	if tokens <= 0 {
		t.Fatalf("compressor threshold=%d, want > 0", tokens)
	}
	store.silence()
	var due bool
	var why string
	endsWithin(t, "Due", func() { due, why = engine.Due(t.Context(), tokens) })
	if due || !strings.HasPrefix(why, "cooldown:") {
		t.Errorf("Due=(%v, %q), want blocked by cooldown", due, why)
	}
	heldToTheWait(t, store, "ActiveCooldown")
}

// Verify that a cold prune bounds its cold-credit store lookup by storeWait and proceeds with zero credit on timeout.
func TestAStoreThatNeverAnswersHoldsThePrunesCreditReadNoLongerThanTheStoreWait(t *testing.T) {
	t.Parallel()
	values := map[string]any{contextsconfig.ProtectLastN: 4, contextsconfig.PruneTokens: 64_000, contextsconfig.PruneMinChars: 200,
		contextsconfig.PruneMinReclaim: 64_000}
	how := contexts.Pruning{Cold: true, TurnStart: -1}
	answering, answeringEnv := waitRig(t, &silentStore{guardStore: newGuardStore()}, values)
	_, wanted, wantedPatch := answering.Prune(t.Context(), answeringEnv, creditHistory(), 100_000, how)
	if wanted == 0 {
		t.Fatal("baseline cold prune cut 0 results")
	}
	store := &silentStore{guardStore: newGuardStore()}
	engine, env := waitRig(t, store, values)
	store.silence()
	var count int
	var patch map[string]any
	endsWithin(t, "Prune", func() { _, count, patch = engine.Prune(t.Context(), env, creditHistory(), 100_000, how) })
	if count != wanted {
		t.Errorf("cold prune on blocked store cut %d results, want %d", count, wanted)
	}
	if got, want := patch[pruneCreditKey], wantedPatch[pruneCreditKey]; got != want {
		t.Errorf("cold prune on blocked store credit=%v, want %v", got, want)
	}
	heldToTheWait(t, store, "ConfigValue "+pruneCreditKey)
	if calls := store.unanswered(); len(calls) != 1 {
		t.Errorf("expected 1 store call, got %+v", calls)
	}
}

// Verify that countOverload bounds its store call by storeWait and falls back to incrementing overloadAborts locally on timeout.
func TestAStoreThatNeverAnswersHoldsTheOverloadCountNoLongerThanTheStoreWait(t *testing.T) {
	t.Parallel()
	store := &silentStore{guardStore: newGuardStore()}
	engine, env := waitRig(t, store, nil)
	held := engine.(*compressor)
	store.silence()
	overloaded := &provider.APIError{Provider: "acme", Model: "big-1", StatusCode: 529, Kind: provider.ErrServer,
		Message: "Model overloaded."}
	var summary string
	var err error
	var before, after int
	var marked bool
	endsWithin(t, "countOverload", func() {
		held.mu.Lock()
		defer held.mu.Unlock()
		before = held.overloadAborts
		summary, err = held.failed(t.Context(), env, held.attempt, overloaded, nil, "", "", false)
		after, marked = held.overloadAborts, held.terminal["overload"]
	})
	if summary != "" || err != nil {
		t.Errorf("failed=(%q, %v), want empty fallback", summary, err)
	}
	if after != before+1 || !marked {
		t.Errorf("overloadAborts=%d->%d marked=%v, want %d and true", before, after, marked, before+1)
	}
	heldToTheWait(t, store, "Overloaded")
}
