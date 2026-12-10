package engine

import (
	"context"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// creditStore is the guard store that counts every read of the credit of the trims on an expired cache, and runs during once, as the first
// such read is made, before it answers
type creditStore struct {
	*guardStore
	mu     sync.Mutex
	reads  int
	during func()
}

func (s *creditStore) ConfigValue(ctx context.Context, id, key string) (json.RawMessage, error) {
	var during func()
	if key == pruneCreditKey {
		s.mu.Lock()
		s.reads++
		during, s.during = s.during, nil
		s.mu.Unlock()
	}
	if during != nil {
		during()
	}
	return s.guardStore.ConfigValue(ctx, id, key)
}

// credited returns how many times the credit was read
func (s *creditStore) credited() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

// keep has the store hold the credit given for the session the rig binds
func (s *creditStore) keep(credit contexts.Sized) {
	s.guardStore.mu.Lock()
	defer s.guardStore.mu.Unlock()
	s.of("s1").settings[pruneCreditKey] = credit
}

// creditRig returns the built-in compressor as its kind makes it, bound to the session s1 of the store given on acme/big-1, with the early
// trim at 64,000 tokens and its least reclaim at 64,000, the last four messages kept, results of 200 characters and more trimmed, pricing
// each picture at the live price given, and the folder its settings keep the profile in
func creditRig(t *testing.T, cost *contexts.ImageCost, store *creditStore) (contexts.Engine, *contexts.Env, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(dir)
	contextsconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	for key, value := range map[string]int{contextsconfig.ProtectLastN: 4, contextsconfig.PruneTokens: 64_000,
		contextsconfig.PruneMinChars: 200, contextsconfig.PruneMinReclaim: 64_000} {
		if err := settings.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	var registry contexts.Registry
	Register(&registry)
	engine := registry.Kinds()[0].New()
	env := &contexts.Env{Config: settings, Session: "s1", Store: store, Route: provider.Route{Provider: "acme", Model: "big-1"}, Window: 200_000,
		Image: cost}
	engine.Bind(env)
	return engine, env, dir
}

// creditHistory returns ten rounds of a terminal call, the first five answering 20,000 characters each and two of the others a picture,
// none of them in the last four messages
func creditHistory() []*sessionsv1.Message {
	history := roundsOf(10, bigRounds(5))
	for _, round := range []int{6, 7} {
		history[2+2*round].Media = []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}}
	}
	return history
}

// archives returns the archived originals kept under the folder
func archives(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && tools.PrunedArchive(filepath.ToSlash(path)) {
			out = append(out, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// coldTrim trims the history on an expired cache of a fresh rig at the price given, and returns the tokens it freed at that price
func coldTrim(t *testing.T, learned int) int {
	t.Helper()
	cost := &contexts.ImageCost{}
	cost.Set(learned)
	engine, env, _ := creditRig(t, cost, &creditStore{guardStore: newGuardStore()})
	_, count, patch := engine.Prune(t.Context(), env, creditHistory(), 100_000, contexts.Pruning{Cold: true, TurnStart: -1})
	credit, _ := patch[pruneCreditKey].(contexts.Sized)
	if count == 0 || credit.Tokens <= 0 {
		t.Fatalf("a trim on an expired cache cut %d results and freed %d tokens", count, credit.Tokens)
	}
	return credit.Tokens
}

// A trim on an expired cache adds what it freed to the credit as the tokens, the pictures it took out of tool results and the price it
// gave each, the credit it adds to repriced at that price first, and reads the credit once; the runway stays where it is (owner's item 4,
// FX5 point 4: the credit stored as {tokens, pictures, image} and repriced where it is compared; upstream offload_cold_history credits the
// cold reclaim to the next warm trim, agent/turn_proactive_prune.py)
func TestATrimOnAnExpiredCacheCreditsWhatItFreedAtItsPrice(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		learned int
		held    contexts.Sized
	}{
		{name: "no credit, the default price"},
		{name: "no credit, dearer pictures", learned: 4000},
		{name: "a credit of flat pictures, dearer pictures", learned: 4000, held: contexts.Sized{Tokens: 10_000, Pictures: 2,
			Image: provider.ImageTokens}},
		{name: "a credit of dear pictures, cheaper pictures", learned: 500, held: contexts.Sized{Tokens: 10_000, Pictures: 2, Image: 4000}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cost := &contexts.ImageCost{}
			cost.Set(c.learned)
			store := &creditStore{guardStore: newGuardStore()}
			if c.held != (contexts.Sized{}) {
				store.keep(c.held)
			}
			engine, env, _ := creditRig(t, cost, store)
			history := creditHistory()
			pruned, count, patch := engine.Prune(t.Context(), env, history, 100_000, contexts.Pruning{Cold: true, TurnStart: -1})
			if count != 7 {
				t.Fatalf("the trim on an expired cache cut %d results, not the five long ones and the two pictures", count)
			}
			price := provider.ImagePrice(c.learned)
			weigh := engine.(*compressor).weigh
			freed := weigh(history, price) - weigh(pruned, price)
			want := contexts.Sized{Tokens: c.held.At(price) + freed, Pictures: c.held.Pictures + 2, Image: price}
			if patch[pruneCreditKey] != want {
				t.Errorf("the credit after the trim is %+v, not %+v", patch[pruneCreditKey], want)
			}
			if patch[pruneRearmKey] != (contexts.Sized{}) {
				t.Errorf("the trim on an expired cache moved the runway to %+v", patch[pruneRearmKey])
			}
			if n := store.credited(); n != 1 {
				t.Errorf("the trim read the credit %d times, not once", n)
			}
		})
	}
}

// A trim on a live cache that frees more than the floor and less than the least reclaim clears its gate with the credit repriced at the
// price an image costs as it starts: a credit of flat pictures lets it through once each costs more though at its stored price it would not,
// and holds it off once each costs less though at its stored price it would let it through. The credit is read once, and a trim it lets
// through spends it. A trim that frees the least reclaim or more never reads it (owner's item 4, FX5 point 4; upstream the warm trim's
// reclaim floor lowered by the cold credit, agent/turn_proactive_prune.py)
func TestATrimOnALiveCacheSpendsTheCreditAtItsPrice(t *testing.T) {
	t.Parallel()
	const gate = 64_000
	for _, c := range []struct {
		name    string
		learned int
		// credit returns the credit held, of three flat pictures, given what the trim frees
		credit func(freed int) contexts.Sized
		trims  bool
		reads  int
	}{
		{name: "dearer pictures lift a credit short at its stored price", learned: 4000, trims: true, reads: 1,
			credit: func(freed int) contexts.Sized {
				return contexts.Sized{Tokens: gate - freed - 3750, Pictures: 3, Image: provider.ImageTokens}
			}},
		{name: "cheaper pictures sink a credit enough at its stored price", learned: 500, reads: 1, credit: func(freed int) contexts.Sized {
			return contexts.Sized{Tokens: gate - freed + 1500, Pictures: 3, Image: provider.ImageTokens}
		}},
		{name: "a credit enough at the default price", reads: 1, trims: true, credit: func(freed int) contexts.Sized {
			return contexts.Sized{Tokens: gate - freed + 1000, Pictures: 3, Image: provider.ImageTokens}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			freed := coldTrim(t, c.learned)
			cost := &contexts.ImageCost{}
			cost.Set(c.learned)
			store := &creditStore{guardStore: newGuardStore()}
			store.keep(c.credit(freed))
			engine, env, _ := creditRig(t, cost, store)
			_, count, patch := engine.Prune(t.Context(), env, creditHistory(), 100_000, contexts.Pruning{TurnStart: -1})
			if (count > 0) != c.trims {
				t.Errorf("a trim freeing %d tokens at %d an image under a least reclaim of %d with a credit of %+v cut %d results; trims: %v",
					freed, provider.ImagePrice(c.learned), gate, c.credit(freed), count, c.trims)
			}
			if c.trims && (patch[pruneCreditKey] != (contexts.Sized{}) || patch[pruneRearmKey] == (contexts.Sized{})) {
				t.Errorf("the trim on a live cache left the credit %+v and the runway %+v", patch[pruneCreditKey], patch[pruneRearmKey])
			}
			if n := store.credited(); n != c.reads {
				t.Errorf("the trim read the credit %d times, not %d", n, c.reads)
			}
		})
	}
	t.Run("a trim past the least reclaim", func(t *testing.T) {
		t.Parallel()
		store := &creditStore{guardStore: newGuardStore()}
		store.keep(contexts.Sized{Tokens: 50_000, Pictures: 3, Image: provider.ImageTokens})
		engine, env, _ := creditRig(t, &contexts.ImageCost{}, store)
		if err := env.Config.Set(contextsconfig.PruneMinReclaim, 100); err != nil {
			t.Fatal(err)
		}
		engine.Bind(env)
		if _, count, _ := engine.Prune(t.Context(), env, creditHistory(), 100_000, contexts.Pruning{TurnStart: -1}); count == 0 {
			t.Fatal("a trim past its least reclaim cut nothing")
		}
		if n := store.credited(); n != 0 {
			t.Errorf("a trim past its least reclaim read the credit %d times", n)
		}
	})
}

// A trim whose engine took a compaction stored elsewhere, or was bound to another session or another route, while the lock was let go to
// read the credit changes nothing: it returns the messages it was given with nothing cut and no write, and the originals it archived for
// the cut are removed. A binding to the same session and route moves nothing, and the trim stands with its archives (owner's item 2 and
// FX5 point 4: a write after an unlocked call only while the engine is the one it was; upstream _caller_attempt_is_current,
// agent/conversation_compression.py:302-310)
func TestATrimTheEngineMovedOnFromChangesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		move  func(engine contexts.Engine, env *contexts.Env)
		moved bool
	}{
		{name: "a compaction stored elsewhere", moved: true, move: func(engine contexts.Engine, _ *contexts.Env) {
			engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
		}},
		{name: "another session bound", moved: true, move: func(engine contexts.Engine, env *contexts.Env) {
			other := *env
			other.Session = "s2"
			engine.Bind(&other)
		}},
		{name: "another route bound", moved: true, move: func(engine contexts.Engine, env *contexts.Env) {
			other := *env
			other.Route = provider.Route{Provider: "acme", Model: "fast-1"}
			engine.Bind(&other)
		}},
		{name: "the same session bound again", move: func(engine contexts.Engine, env *contexts.Env) { engine.Bind(env) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store := &creditStore{guardStore: newGuardStore()}
			engine, env, dir := creditRig(t, &contexts.ImageCost{}, store)
			history := creditHistory()
			store.mu.Lock()
			store.during = func() { c.move(engine, env) }
			store.mu.Unlock()
			kept, count, patch := engine.Prune(t.Context(), env, history, 100_000, contexts.Pruning{Cold: true, TurnStart: -1})
			if store.credited() == 0 {
				t.Fatal("the trim never read the credit")
			}
			left := archives(t, dir)
			if !c.moved {
				if count != 7 || patch == nil || len(left) == 0 {
					t.Errorf("a trim the engine stayed bound for cut %d results, wrote %v and kept %d archives", count, patch, len(left))
				}
				return
			}
			if count != 0 || patch != nil || len(kept) != len(history) {
				t.Errorf("a trim the engine moved on from cut %d results and wrote %v", count, patch)
			}
			for i := range history {
				if kept[i] != history[i] {
					t.Errorf("a trim the engine moved on from changed message %d", i)
				}
			}
			if len(left) != 0 {
				t.Errorf("a trim the engine moved on from left the archives %v", left)
			}
		})
	}
}
