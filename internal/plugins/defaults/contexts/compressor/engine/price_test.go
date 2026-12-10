package engine

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// priceRig returns the built-in compressor as its kind makes it, bound to the session s1 of a store of the test's own on acme/big-1 with a
// 200,000-token window, pricing each image at the live price the session shares with it
func priceRig(t *testing.T, cost *contexts.ImageCost) contexts.Engine {
	t.Helper()
	engine := newCompressor()
	engine.Bind(&contexts.Env{Config: compressorSettings(t, nil), Session: "s1", Store: newGuardStore(), Route: provider.Route{Provider: "acme",
		Model: "big-1"}, Window: 200_000, Image: cost})
	return engine
}

// The size a compaction left is kept with the pictures it priced and their price, and the status reads it at the price the session learned
// since, without the engine being bound again: the size after the compaction and the baseline the cache edge grows from move by the
// difference of the price for each picture, back and forth as the price changes (owner's item 4; upstream agent/image_token_cost.py, one
// learned price per route read at every estimate)
func TestAStoredSizeIsReadAtTheLiveImagePrice(t *testing.T) {
	t.Parallel()
	left := contexts.Sized{Tokens: 30_000, Pictures: 3, Image: provider.ImageTokens}
	for _, c := range []struct {
		name    string
		outcome contexts.Outcome
	}{
		{name: "a compaction of this engine", outcome: contexts.Outcome{Stored: true, Size: left}},
		{name: "a compaction stored elsewhere", outcome: contexts.Outcome{Stored: true, Elsewhere: true, Size: left}},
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
					t.Errorf("at %d tokens an image the status reads %d tokens after the compaction and a baseline of %d, not %d", cost.Tokens(),
						status.After, status.Baseline, step.want)
				}
			}
		})
	}
}

// The runway of the early trim is kept with the pictures it priced and their price, held or read back from the store as {tokens, pictures,
// image}, and compared with the session at the price an image costs as the trim starts: a runway the session's weight passed at the flat
// price holds the trim off once each of its pictures costs more, and lets it through again once they cost less (owner's item 4; the runway
// repriced where it is compared)
func TestTheTrimRunwayIsComparedAtTheLivePrice(t *testing.T) {
	t.Parallel()
	weight := pruning(newMemStore()).weigh(buildRound(), provider.ImageTokens)
	runway := contexts.Sized{Tokens: weight - 100, Pictures: 2, Image: provider.ImageTokens}
	for _, c := range []struct {
		name    string
		learned int
		// The runway is read back from the store rather than held
		stored bool
		trims  bool
	}{
		{name: "flat price", learned: 0, trims: true},
		{name: "dearer pictures", learned: 4000},
		{name: "cheaper pictures", learned: 1000, trims: true},
		{name: "stored, flat price", learned: 0, stored: true, trims: true},
		{name: "stored, dearer pictures", learned: 4000, stored: true},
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
					t.Fatalf("the runway stored as %v was read back as %v", store.settings[pruneRearmKey], trim.pruneRearm)
				}
			} else {
				trim.pruneRearm = runway
			}
			env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
			_, count, _ := trim.Prune(t.Context(), env, buildRound(), 60_000, contexts.Pruning{TurnStart: -1})
			if (count > 0) != c.trims {
				t.Errorf("at %d tokens an image a session of %d tokens under a runway of %v trimmed %d results; trims: %v", cost.Tokens(), weight,
					runway, count, c.trims)
			}
		})
	}
}
