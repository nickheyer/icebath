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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// shortStoreWait is the store wait of the compressors of these tests, short enough that a test waits it out at once
const shortStoreWait = 50 * time.Millisecond

// silentStore is the guard store that stops answering once silenced: each call then waits for its caller's context to end and returns
// that end, the way a store stuck behind another writer answers. It keeps each call it did not answer
type silentStore struct {
	*guardStore
	silent atomic.Bool
	mu     sync.Mutex
	calls  []silentCall
}

// One call the silenced store did not answer: the method, whether its context had a deadline and how long that left the call when it was
// made, and how the context ended
type silentCall struct {
	method  string
	bounded bool
	allowed time.Duration
	ended   error
}

// silence has the store answer no call from now on
func (s *silentStore) silence() {
	s.silent.Store(true)
}

// hush holds a call of the silenced store until its context ends, and reports whether it held it, with the end of the context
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

// unanswered returns the calls the silenced store did not answer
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

// waitRig returns the built-in compressor as its kind makes it with the store wait shortStoreWait, bound, while the store still answers,
// to the session s1 of the store on acme/big-1 with a 200,000-token window and the settings given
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

// endsWithin runs the call on a goroutine of its own and fails the test when it does not return while the store does not answer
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
		t.Fatalf("%s did not return while the store never answered", what)
	}
}

// heldToTheWait fails the test unless the silenced store was asked each method named, and each call it did not answer was bounded by the
// store wait of the compressor and ended at that bound
func heldToTheWait(t *testing.T, store *silentStore, methods ...string) {
	t.Helper()
	calls := store.unanswered()
	for _, method := range methods {
		if !slices.ContainsFunc(calls, func(call silentCall) bool { return call.method == method }) {
			t.Errorf("the store was never asked %s, only %+v", method, calls)
		}
	}
	for _, call := range calls {
		if !call.bounded || call.allowed > shortStoreWait {
			t.Errorf("%s was given %s (bounded %v), more than the store wait %s", call.method, call.allowed, call.bounded, shortStoreWait)
		}
		if !errors.Is(call.ended, context.DeadlineExceeded) {
			t.Errorf("%s ended with %v, not at the store wait", call.method, call.ended)
		}
	}
}

// Due, held off by a failure cooldown it reads the store again for, returns once the store wait passed when the store never answers, the
// cooldown it holds still holding compressions off, while the caller's context goes on (RV4 fault 3: the reads of the gate have the store
// wait as their limit; upstream bounds every store call of the compressor by the session database's own timeout)
func TestAStoreThatNeverAnswersHoldsDueNoLongerThanTheStoreWait(t *testing.T) {
	t.Parallel()
	store := &silentStore{guardStore: newGuardStore()}
	store.RecordCooldown(t.Context(), "s1", time.Now().Add(10*time.Minute), "The summary model failed.")
	engine, _ := waitRig(t, store, nil)
	tokens := engine.Status().Threshold
	if tokens <= 0 {
		t.Fatalf("the compressor triggers at %d tokens", tokens)
	}
	store.silence()
	var due bool
	var why string
	endsWithin(t, "Due", func() { due, why = engine.Due(t.Context(), tokens) })
	if due || !strings.HasPrefix(why, "cooldown:") {
		t.Errorf("Due came to %v (%q), not held off by the cooldown it holds", due, why)
	}
	heldToTheWait(t, store, "ActiveCooldown")
}

// A trim on an expired cache reads the credit of the trims before it from the store once; a store that never answers holds it the store wait
// at most, and the trim goes on as one with no credit stored, freeing and crediting what a trim on a store that holds no credit does (RV4
// fault 3: the prune's credit read has the store wait as its limit)
func TestAStoreThatNeverAnswersHoldsThePrunesCreditReadNoLongerThanTheStoreWait(t *testing.T) {
	t.Parallel()
	values := map[string]any{contextsconfig.ProtectLastN: 4, contextsconfig.PruneTokens: 64_000, contextsconfig.PruneMinChars: 200,
		contextsconfig.PruneMinReclaim: 64_000}
	how := contexts.Pruning{Cold: true, TurnStart: -1}
	answering, answeringEnv := waitRig(t, &silentStore{guardStore: newGuardStore()}, values)
	_, wanted, wantedPatch := answering.Prune(t.Context(), answeringEnv, creditHistory(), 100_000, how)
	if wanted == 0 {
		t.Fatal("the trim on a store that answers cut nothing")
	}
	store := &silentStore{guardStore: newGuardStore()}
	engine, env := waitRig(t, store, values)
	store.silence()
	var count int
	var patch map[string]any
	endsWithin(t, "Prune", func() { _, count, patch = engine.Prune(t.Context(), env, creditHistory(), 100_000, how) })
	if count != wanted {
		t.Errorf("the trim on a store that never answered cut %d results, not the %d of one on a store that answers", count, wanted)
	}
	if got, want := patch[pruneCreditKey], wantedPatch[pruneCreditKey]; got != want {
		t.Errorf("the trim on a store that never answered credits %v, not the %v of one on a store that holds no credit", got, want)
	}
	heldToTheWait(t, store, "ConfigValue "+pruneCreditKey)
	if calls := store.unanswered(); len(calls) != 1 {
		t.Errorf("the trim asked the store %+v, not the one read of the credit", calls)
	}
}

// A summary that failed for an overloaded provider counts the overload in the store in one write; a store that never answers holds the count
// the store wait at most, and the compressor then counts the overload itself, the attempt still its own (RV4 fault 3: countOverload has the
// store wait as its limit; upstream _record_overload_abort counts in the session database and falls back to the count it holds)
func TestAStoreThatNeverAnswersHoldsTheOverloadCountNoLongerThanTheStoreWait(t *testing.T) {
	t.Parallel()
	store := &silentStore{guardStore: newGuardStore()}
	engine, env := waitRig(t, store, nil)
	held := engine.(*compressor)
	store.silence()
	overloaded := &provider.APIError{Provider: "acme", Model: "big-1", StatusCode: 529, Kind: provider.ErrServer,
		Message: "The model is overloaded."}
	var summary string
	var err error
	var before, after int
	var marked bool
	endsWithin(t, "The count of the overload", func() {
		held.mu.Lock()
		defer held.mu.Unlock()
		before = held.overloadAborts
		summary, err = held.failed(t.Context(), env, held.attempt, overloaded, nil, "", "", false)
		after, marked = held.overloadAborts, held.terminal["overload"]
	})
	if summary != "" || err != nil {
		t.Errorf("the failed summary came to %q (%v), not to the fallback", summary, err)
	}
	if after != before+1 || !marked {
		t.Errorf("the overload count went from %d to %d, marked %v, not up by one the compressor counted itself", before, after, marked)
	}
	heldToTheWait(t, store, "Overloaded")
}
