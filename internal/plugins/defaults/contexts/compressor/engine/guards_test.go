package engine

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// guardEnv returns what a session of the store on the model acme/<model> with a 200,000-token window binds an engine to
func guardEnv(settings *config.Config, store *guardStore, session, model string) *contexts.Env {
	return &contexts.Env{Config: settings, Session: session, Store: store, Route: provider.Route{Provider: "acme", Model: model},
		Window: 200_000}
}

// guarded stores in the test's store, for the session, the streaks, a failure cooldown, the trim runway and the credit of the trims on an
// expired cache, as an engine that ran the session left them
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

// An engine of its own that tidies the session or works its cache edge beside a running turn, and whose attempt failed, puts back only
// what its attempt changes: the streaks, the recovery deadline, the trim runway and its credit that the turn's own engine stored meanwhile
// stay as that engine left them (RV4 fault 8: the restore no longer writes back the fallback streak, the ineffective count, the recovery
// deadline or the runway, none of which an attempt changes; upstream restores the attempt's own snapshot, agent/conversation_compression.py)
func TestASideEnginesRestoreLeavesTheTurnsStoredGuards(t *testing.T) {
	t.Parallel()
	settings := compressorSettings(t, nil)
	store := newGuardStore()
	side := newCompressor()
	side.Bind(guardEnv(settings, store, "s1", "big-1"))
	restore := side.(contexts.Snapshotter).Snapshot()
	// What the turn's own engine stores of the session while the side engine's attempt runs
	guarded(t, store, "s1", sessions.Counters{Fallback: 2, Ineffective: 1, Recovery: time.Now().Add(5 * time.Minute)}, "")
	turn := store.heldOf("s1")
	restore()
	if after := store.heldOf("s1"); after != turn {
		t.Errorf("the side engine's put-back changed what the turn's engine stored from %s to %s", turn, after)
	}
}

// A compaction refused before it was stored, or whose store failed, puts the trim runway it set aside back in memory only, since it never
// stored the one it set aside: a runway stored for the session meanwhile, by another engine of the session, stays as that engine stored it
// (RV4 fault 8: Settled{Refused} and Settled{Failure} no longer store the runway; upstream rolls the prune rearm back in memory,
// agent/context_compressor.py)
func TestARefusedOrFailedCompactionPutsTheRunwayBackInMemoryOnly(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		outcome contexts.Outcome
	}{
		{name: "refused as it would grow the transcript", outcome: contexts.Outcome{Refused: true}},
		{name: "its store failed", outcome: contexts.Outcome{Failure: "the session database failed"}},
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
				t.Fatalf("the compaction came to %v (%v)", result, err)
			}
			other := contexts.Sized{Tokens: 120_000, Image: provider.ImageTokens}
			if _, err := store.PatchAtTip(t.Context(), "s1", map[string]any{pruneRearmKey: other}); err != nil {
				t.Fatal(err)
			}
			engine.Settled(c.outcome)
			if stored, _ := store.setting("s1", pruneRearmKey); stored != any(other) {
				t.Errorf("the settlement stored the runway %v over the %v stored meanwhile", stored, other)
			}
			held := engine.(*compressor)
			held.mu.Lock()
			kept := held.pruneRearm
			held.mu.Unlock()
			if kept != runway {
				t.Errorf("the engine holds the runway %v, not the %v the compaction set aside", kept, runway)
			}
		})
	}
}

// An attempt put back after its engine was bound to another session leaves that session's guards as it found them: the cooldown, the
// stalls and the tripped guard of the session left come back neither in memory nor in the new session's store, and the session left keeps
// what it stored (RV4 fault 8: guards come back only on the session they were read from)
func TestARestoreAfterABindToAnotherSessionLeavesTheNewSessionsGuards(t *testing.T) {
	t.Parallel()
	settings := compressorSettings(t, nil)
	store := newGuardStore()
	guarded(t, store, "s1", sessions.Counters{Ineffective: 2}, "The summary model failed.")
	engine := newCompressor()
	engine.Bind(guardEnv(settings, store, "s1", "big-1"))
	held := engine.(*compressor)
	held.mu.Lock()
	held.timeoutFailures = 2
	held.mu.Unlock()
	if status := engine.Status(); !status.Cooldown || status.Blocked == "" || status.Stalls != 2 {
		t.Fatalf("the session's guards were not taken: cooldown %v, blocked %q, %d stalls", status.Cooldown, status.Blocked, status.Stalls)
	}
	restore := engine.(contexts.Snapshotter).Snapshot()
	left := store.heldOf("s1")
	engine.Bind(guardEnv(settings, store, "s2", "big-1"))
	restore()
	if status := engine.Status(); status.Cooldown || status.Blocked != "" || status.Stalls != 0 {
		t.Errorf("the put-back brought the guards of the session left onto the new one: cooldown %v, blocked %q, %d stalls", status.Cooldown,
			status.Blocked, status.Stalls)
	}
	if after, untouched := store.heldOf("s2"), newGuardStore().heldOf("s2"); after != untouched {
		t.Errorf("the put-back wrote %s to the new session, which held nothing", after)
	}
	if after := store.heldOf("s1"); after != left {
		t.Errorf("the session left changed from %s to %s", left, after)
	}
}

// A bind that moves the engine to another session on another model starts the session it moves to over, as a new model starts the trims
// and the guards over: the streaks, the failure cooldown, the trim runway and its credit are cleared in the store of the new session, and
// the session left keeps every one of its own (RV4 fault 10: the new store and session are bound before the route change's resets)
func TestARouteChangeWithASessionChangeStartsTheNewSessionOver(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	settings := compressorSettings(t, nil)
	store := newGuardStore()
	guarded(t, store, "s1", sessions.Counters{Fallback: 3, Ineffective: 2, Overload: 1}, "The summary model failed.")
	guarded(t, store, "s2", sessions.Counters{Fallback: 1, Ineffective: 1, Overload: 2}, "The summary model timed out.")
	engine := newCompressor()
	engine.Bind(guardEnv(settings, store, "s1", "big-1"))
	left := store.heldOf("s1")
	engine.Bind(guardEnv(settings, store, "s2", "other-2"))
	if after := store.heldOf("s1"); after != left {
		t.Errorf("the route change wrote its resets to the session left: %s became %s", left, after)
	}
	counters, err := store.Counters(ctx, "s2")
	if err != nil {
		t.Fatal(err)
	}
	if counters.Fallback != 0 || counters.Ineffective != 0 || counters.Overload != 0 {
		t.Errorf("the new session keeps the streaks %+v after the route change", counters)
	}
	if until, failure, _ := store.ActiveCooldown(ctx, "s2", time.Now()); !until.IsZero() {
		t.Errorf("the new session keeps the cooldown %q after the route change", failure)
	}
	for _, key := range []string{pruneRearmKey, pruneCreditKey} {
		if value, ok := store.setting("s2", key); ok {
			t.Errorf("the new session keeps %s at %v after the route change", key, value)
		}
	}
	if status := engine.Status(); status.Cooldown || status.Blocked != "" {
		t.Errorf("the engine holds compressions off after the route change: cooldown %v, blocked %q", status.Cooldown, status.Blocked)
	}
}
