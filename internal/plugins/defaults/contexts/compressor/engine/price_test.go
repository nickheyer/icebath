package engine

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// priceRig creates a compressor bound to session s1 on acme/big-1 with the given live ImageCost.
func priceRig(t *testing.T, cost *contexts.ImageCost) contexts.Engine {
	t.Helper()
	engine := newCompressor()
	engine.Bind(&contexts.Env{Config: compressorSettings(t, nil), Session: "s1", Store: newGuardStore(), Route: provider.Route{Provider: "acme",
		Model: "big-1"}, Window: 200_000, Image: cost})
	return engine
}

// Verify that Status.After and Status.Baseline dynamically reflect updates to the live ImageCost without rebinding.
func TestAStoredSizeIsReadAtTheLiveImagePrice(t *testing.T) {
	t.Parallel()
	left := contexts.Sized{Tokens: 30_000, Pictures: 3, Image: provider.ImageTokens}
	for _, c := range []struct {
		name    string
		outcome contexts.Outcome
	}{
		{name: "local compaction", outcome: contexts.Outcome{Stored: true, Size: left}},
		{name: "external compaction", outcome: contexts.Outcome{Stored: true, Elsewhere: true, Size: left}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cost := &contexts.ImageCost{}
			engine := priceRig(t, cost)
			engine.Settled(c.outcome)
			for _, step := range []struct {
				learned, want int
			}{
				{learned: 0, want: 30_000},
				{learned: 4000, want: 30_000 + 3*2500},
				{learned: 1000, want: 30_000 - 3*500},
				{learned: 0, want: 30_000},
			} {
				cost.Set(step.learned)
				if status := engine.Status(); status.After != step.want || status.Baseline != step.want {
					t.Errorf("at imageCost=%d: After=%d Baseline=%d, want %d", cost.Tokens(),
						status.After, status.Baseline, step.want)
				}
			}
		})
	}
}

// Verify that pruneRearm (in memory or loaded from the store) reprices against the current ImageCost when gating a warm prune.
func TestTheTrimRunwayIsComparedAtTheLivePrice(t *testing.T) {
	t.Parallel()
	weight := pruning(newMemStore()).weigh(buildRound(), provider.ImageTokens)
	runway := contexts.Sized{Tokens: weight - 100, Pictures: 2, Image: provider.ImageTokens}
	for _, c := range []struct {
		name    string
		learned int
		// stored loads pruneRearm from the session store instead of setting it in memory.
		stored bool
		trims  bool
	}{
		{name: "default image price", learned: 0, trims: true},
		{name: "higher image price", learned: 4000},
		{name: "lower image price", learned: 1000, trims: true},
		{name: "loaded from store, default image price", learned: 0, stored: true, trims: true},
		{name: "loaded from store, higher image price", learned: 4000, stored: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store := newMemStore()
			trim := pruning(store)
			cost := &contexts.ImageCost{}
			cost.Set(c.learned)
			trim.counting.Store(counterHolder{image: cost})
			if c.stored {
				store.settings[pruneRearmKey] = map[string]any{"tokens": float64(runway.Tokens), "pictures": float64(runway.Pictures),
					"image": float64(runway.Image)}
				trim.load(t.Context())
				if trim.pruneRearm != runway {
					t.Fatalf("loaded pruneRearm=%v from %v, want %v", trim.pruneRearm, store.settings[pruneRearmKey], runway)
				}
			} else {
				trim.pruneRearm = runway
			}
			env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
			_, count, _ := trim.Prune(t.Context(), env, buildRound(), 60_000, contexts.Pruning{TurnStart: -1})
			if (count > 0) != c.trims {
				t.Errorf("at imageCost=%d (weight=%d rearm=%v): cut %d results, want trims=%v", cost.Tokens(), weight,
					runway, count, c.trims)
			}
		})
	}
}
