package engine

import (
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// guardEnv builds a compressor Env bound to session on acme/<model> with a 200K context window.
func guardEnv(settings *config.Config, store *guardStore, session, model string) *contexts.Env {
	return &contexts.Env{Config: settings, Session: session, Store: store, Route: provider.Route{Provider: "acme", Model: model},
		Window: 200_000}
}

// guarded populates persisted counters, recovery deadline, cooldown, pruneRearm, and cold credit for session.
func guarded(t *testing.T, store *guardStore, session string, counters sessions.Counters, failure string) {
	t.Helper()
	ctx := t.Context()
	for counter, value := range map[sessions.Counter]int{sessions.CounterFallback: counters.Fallback,
		sessions.CounterIneffective: counters.Ineffective, sessions.CounterOverload: counters.Overload} {
		if err := store.SetCounter(ctx, session, counter, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetRecovery(ctx, session, counters.Recovery); err != nil {
		t.Fatal(err)
	}
	if failure != "" {
		store.RecordCooldown(ctx, session, time.Now().Add(10*time.Minute), failure)
	}
	if _, err := store.PatchAtTip(ctx, session, map[string]any{pruneRearmKey: contexts.Sized{Tokens: 90_000, Image: provider.ImageTokens},
		pruneCreditKey: contexts.Sized{Tokens: 20_000, Image: provider.ImageTokens}}); err != nil {
		t.Fatal(err)
	}
}

// Verify that Snapshot rollback on a side engine does not overwrite streaks, recovery deadlines, or prune state persisted by the turn engine.
func TestASideEnginesRestoreLeavesTheTurnsStoredGuards(t *testing.T) {
	t.Parallel()
	settings := compressorSettings(t, nil)
	store := newGuardStore()
	side := newCompressor()
	side.Bind(guardEnv(settings, store, "s1", "big-1"))
	restore := side.(contexts.Snapshotter).Snapshot()
	// Simulate the turn engine persisting updated guards while the side attempt runs.
	guarded(t, store, "s1", sessions.Counters{Fallback: 2, Ineffective: 1, Recovery: time.Now().Add(5 * time.Minute)}, "")
	turn := store.heldOf("s1")
	restore()
	if after := store.heldOf("s1"); after != turn {
		t.Errorf("side restore overwrote turn guards: %s -> %s", turn, after)
	}
}

// Verify that Settled{Refused} and Settled{Failure} restore pruneRearm in memory only without overwriting persisted store state.
func TestARefusedOrFailedCompactionPutsTheRunwayBackInMemoryOnly(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		outcome contexts.Outcome
	}{
		{name: "refused for growing transcript", outcome: contexts.Outcome{Refused: true}},
		{name: "store commit failed", outcome: contexts.Outcome{Failure: "session database error"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			settings := compressorSettings(t, nil)
			store := newGuardStore()
			runway := contexts.Sized{Tokens: 90_000, Image: provider.ImageTokens}
			if _, err := store.PatchAtTip(t.Context(), "s1", map[string]any{pruneRearmKey: runway}); err != nil {
				t.Fatal(err)
			}
			env := guardEnv(settings, store, "s1", "big-1")
			engine := newCompressor()
			engine.Bind(env)
			result, err := engine.Compress(t.Context(), env, &contexts.Request{Messages: microTranscript(), Deterministic: true, Bypass: true})
			if err != nil || result == nil {
				t.Fatalf("Compress = (%v, %v)", result, err)
			}
			other := contexts.Sized{Tokens: 120_000, Image: provider.ImageTokens}
			if _, err := store.PatchAtTip(t.Context(), "s1", map[string]any{pruneRearmKey: other}); err != nil {
				t.Fatal(err)
			}
			engine.Settled(c.outcome)
			if stored, _ := store.setting("s1", pruneRearmKey); stored != any(other) {
				t.Errorf("Settled overwrote stored pruneRearm %v with %v", other, stored)
			}
			held := engine.(*compressor)
			held.mu.Lock()
			kept := held.pruneRearm
			held.mu.Unlock()
			if kept != runway {
				t.Errorf("in-memory pruneRearm = %v, want %v", kept, runway)
			}
		})
	}
}

// Verify that Snapshot rollback after binding to a different session does not leak guards into the new session or alter the old session.
func TestARestoreAfterABindToAnotherSessionLeavesTheNewSessionsGuards(t *testing.T) {
	t.Parallel()
	settings := compressorSettings(t, nil)
	store := newGuardStore()
	guarded(t, store, "s1", sessions.Counters{Ineffective: 2}, "Summary model failed.")
	engine := newCompressor()
	engine.Bind(guardEnv(settings, store, "s1", "big-1"))
	held := engine.(*compressor)
	held.mu.Lock()
	held.timeoutFailures = 2
	held.mu.Unlock()
	if status := engine.Status(); !status.Cooldown || status.Blocked == "" || status.Stalls != 2 {
		t.Fatalf("initial s1 guards not loaded: cooldown=%v blocked=%q stalls=%d", status.Cooldown, status.Blocked, status.Stalls)
	}
	restore := engine.(contexts.Snapshotter).Snapshot()
	left := store.heldOf("s1")
	engine.Bind(guardEnv(settings, store, "s2", "big-1"))
	restore()
	if status := engine.Status(); status.Cooldown || status.Blocked != "" || status.Stalls != 0 {
		t.Errorf("restore leaked s1 guards onto s2: cooldown=%v blocked=%q stalls=%d", status.Cooldown,
			status.Blocked, status.Stalls)
	}
	if after, untouched := store.heldOf("s2"), newGuardStore().heldOf("s2"); after != untouched {
		t.Errorf("restore mutated s2 store state: %s", after)
	}
	if after := store.heldOf("s1"); after != left {
		t.Errorf("restore mutated s1 store state: %s -> %s", left, after)
	}
}

// Verify that binding to both a new session and a new model resets guards on the new session without touching the previous session.
func TestARouteChangeWithASessionChangeStartsTheNewSessionOver(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	settings := compressorSettings(t, nil)
	store := newGuardStore()
	guarded(t, store, "s1", sessions.Counters{Fallback: 3, Ineffective: 2, Overload: 1}, "Summary model failed.")
	guarded(t, store, "s2", sessions.Counters{Fallback: 1, Ineffective: 1, Overload: 2}, "Summary model timed out.")
	engine := newCompressor()
	engine.Bind(guardEnv(settings, store, "s1", "big-1"))
	left := store.heldOf("s1")
	engine.Bind(guardEnv(settings, store, "s2", "other-2"))
	if after := store.heldOf("s1"); after != left {
		t.Errorf("route change mutated s1 store state: %s -> %s", left, after)
	}
	counters, err := store.Counters(ctx, "s2")
	if err != nil {
		t.Fatal(err)
	}
	if counters.Fallback != 0 || counters.Ineffective != 0 || counters.Overload != 0 {
		t.Errorf("s2 retained counters after route change: %+v", counters)
	}
	if until, failure, _ := store.ActiveCooldown(ctx, "s2", time.Now()); !until.IsZero() {
		t.Errorf("s2 retained cooldown %q after route change", failure)
	}
	for _, key := range []string{pruneRearmKey, pruneCreditKey} {
		if value, ok := store.setting("s2", key); ok {
			t.Errorf("s2 retained %s=%v after route change", key, value)
		}
	}
	if status := engine.Status(); status.Cooldown || status.Blocked != "" {
		t.Errorf("engine retained blocks after route change: cooldown=%v blocked=%q", status.Cooldown, status.Blocked)
	}
}
