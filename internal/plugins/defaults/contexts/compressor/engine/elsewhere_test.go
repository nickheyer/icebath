package engine

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
)

// Verify that an external compaction clears both pruneRearm and cold credit in memory and in the store.
func TestACompactionStoredElsewhereClearsTheStoredRunwayAndCredit(t *testing.T) {
	t.Parallel()
	image := (&compressor{}).imageTokens()
	runway, credit := contexts.Sized{Tokens: 10_000, Image: image}, contexts.Sized{Tokens: 45_000, Image: image}
	for _, c := range []struct {
		name      string
		elsewhere bool
		// Expected number of old tool results pruned.
		cut int
	}{
		{name: "with cold credit intact", cut: 5},
		{name: "after external compaction", elsewhere: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store := newGuardStore()
			if _, err := store.PatchAtTip(t.Context(), "s1", map[string]any{pruneRearmKey: runway, pruneCreditKey: credit}); err != nil {
				t.Fatal(err)
			}
			engine := &compressor{s: settings{pruneTokens: 64_000, protectLast: 4, pruneMinChars: 200, pruneMinReclaim: 64_000}, store: store,
				session: "s1", pruneRearm: runway}
			if c.elsewhere {
				engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
				for _, key := range []string{pruneRearmKey, pruneCreditKey} {
					if value, ok := store.setting("s1", key); ok {
						t.Errorf("session retained %s=%v after external compaction", key, value)
					}
				}
				engine.mu.Lock()
				kept := engine.pruneRearm
				engine.mu.Unlock()
				if kept != (contexts.Sized{}) {
					t.Errorf("engine retained pruneRearm=%v after external compaction", kept)
				}
			}
			env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
			_, count, _ := engine.Prune(t.Context(), env, roundsOf(10, bigRounds(5)), 100_000, contexts.Pruning{TurnStart: -1})
			if count != c.cut {
				t.Errorf("warm prune cut %d results, want %d", count, c.cut)
			}
		})
	}
}
