package engine

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
)

// A compaction another engine stored, such as one an extension's engine made or its rewrite at the end of a turn, which reach the compressor
// beside it as stored elsewhere, clears the trim runway and the credit of the trims on an expired cache in the store as well as in memory, as
// a compaction of the compressor's own does: the transcript they were earned on is gone, so the next trim on a live cache spends no credit
// it never earned and waits for its whole least reclaim (owner's item 5 to its end; RV4 fault 9: compactedElsewhere calls clearRunway)
func TestACompactionStoredElsewhereClearsTheStoredRunwayAndCredit(t *testing.T) {
	t.Parallel()
	image := (&compressor{}).imageTokens()
	runway, credit := contexts.Sized{Tokens: 10_000, Image: image}, contexts.Sized{Tokens: 45_000, Image: image}
	for _, c := range []struct {
		name      string
		elsewhere bool
		// Old tool results the trim on a live cache cuts down
		cut int
	}{
		{name: "the credit the trims earned", cut: 5},
		{name: "after a compaction stored elsewhere", elsewhere: true},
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
						t.Errorf("the session keeps %s at %v after a compaction stored elsewhere", key, value)
					}
				}
				engine.mu.Lock()
				kept := engine.pruneRearm
				engine.mu.Unlock()
				if kept != (contexts.Sized{}) {
					t.Errorf("the engine keeps the runway %v after a compaction stored elsewhere", kept)
				}
			}
			env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
			_, count, _ := engine.Prune(t.Context(), env, roundsOf(10, bigRounds(5)), 100_000, contexts.Pruning{TurnStart: -1})
			if count != c.cut {
				t.Errorf("the next trim on a live cache cut %d results, not %d", count, c.cut)
			}
		})
	}
}
