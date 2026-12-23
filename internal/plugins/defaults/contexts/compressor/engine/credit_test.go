package engine

import (
	"context"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// creditStore wraps guardStore to count cold-credit reads and fire a one-shot hook before the first read returns.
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

// credited returns how many times pruneCreditKey was read.
func (s *creditStore) credited() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

// keep stores the given credit for session s1.
func (s *creditStore) keep(credit contexts.Sized) {
	s.guardStore.mu.Lock()
	defer s.guardStore.mu.Unlock()
	s.of("s1").settings[pruneCreditKey] = credit
}

// creditRig creates a compressor bound to session s1 with 64K prune/reclaim thresholds and the given image cost.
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

// creditHistory returns 10 terminal rounds: five 20,000-char results and two image results outside the protected tail.
func creditHistory() []*sessionsv1.Message {
	history := roundsOf(10, bigRounds(5))
	for _, round := range []int{6, 7} {
		history[2+2*round].Media = []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}}
	}
	return history
}

// archives returns all pruned archive files under dir.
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

// coldTrim runs a cold prune on creditHistory at the given learned image cost and returns the credited tokens.
func coldTrim(t *testing.T, learned int) int {
	t.Helper()
	cost := &contexts.ImageCost{}
	cost.Set(learned)
	engine, env, _ := creditRig(t, cost, &creditStore{guardStore: newGuardStore()})
	_, count, patch := engine.Prune(t.Context(), env, creditHistory(), 100_000, contexts.Pruning{Cold: true, TurnStart: -1})
	credit, _ := patch[pruneCreditKey].(contexts.Sized)
	if count == 0 || credit.Tokens <= 0 {
		t.Fatalf("cold prune cut %d results and credited %d tokens", count, credit.Tokens)
	}
	return credit.Tokens
}

// Verify that a cold prune reprices prior cold credit at the current image cost, adds freed tokens and images, reads credit once, and preserves pruneRearm.
func TestATrimOnAnExpiredCacheCreditsWhatItFreedAtItsPrice(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		learned int
		held    contexts.Sized
	}{
		{name: "no credit, default image price"},
		{name: "no credit, higher image price", learned: 4000},
		{name: "default image credit, higher image price", learned: 4000, held: contexts.Sized{Tokens: 10_000, Pictures: 2,
			Image: provider.ImageTokens}},
		{name: "high image credit, lower image price", learned: 500, held: contexts.Sized{Tokens: 10_000, Pictures: 2, Image: 4000}},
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
				t.Fatalf("cold prune cut %d results, want 7", count)
			}
			price := provider.ImagePrice(c.learned)
			weigh := engine.(*compressor).weigh
			freed := weigh(history, price) - weigh(pruned, price)
			want := contexts.Sized{Tokens: c.held.At(price) + freed, Pictures: c.held.Pictures + 2, Image: price}
			if patch[pruneCreditKey] != want {
				t.Errorf("cold credit = %+v, want %+v", patch[pruneCreditKey], want)
			}
			if patch[pruneRearmKey] != (contexts.Sized{}) {
				t.Errorf("cold prune altered pruneRearm to %+v", patch[pruneRearmKey])
			}
			if n := store.credited(); n != 1 {
				t.Errorf("credit read %d times, want 1", n)
			}
		})
	}
}

// Verify that a warm prune between the floor and pruneMinReclaim reprices stored cold credit at the live image price and consumes it if admitted.
func TestATrimOnALiveCacheSpendsTheCreditAtItsPrice(t *testing.T) {
	t.Parallel()
	const gate = 64_000
	for _, c := range []struct {
		name    string
		learned int
		// credit builds a 3-image cold credit relative to freed tokens.
		credit func(freed int) contexts.Sized
		trims  bool
		reads  int
	}{
		{name: "higher image price lifts credit above gate", learned: 4000, trims: true, reads: 1,
			credit: func(freed int) contexts.Sized {
				return contexts.Sized{Tokens: gate - freed - 3750, Pictures: 3, Image: provider.ImageTokens}
			}},
		{name: "lower image price drops credit below gate", learned: 500, reads: 1, credit: func(freed int) contexts.Sized {
			return contexts.Sized{Tokens: gate - freed + 1500, Pictures: 3, Image: provider.ImageTokens}
		}},
		{name: "sufficient credit at default price", reads: 1, trims: true, credit: func(freed int) contexts.Sized {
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
				t.Errorf("warm prune (freed=%d image=%d gate=%d credit=%+v) cut %d results; want trims=%v",
					freed, provider.ImagePrice(c.learned), gate, c.credit(freed), count, c.trims)
			}
			if c.trims && (patch[pruneCreditKey] != (contexts.Sized{}) || patch[pruneRearmKey] == (contexts.Sized{})) {
				t.Errorf("warm prune left credit=%+v rearm=%+v", patch[pruneCreditKey], patch[pruneRearmKey])
			}
			if n := store.credited(); n != c.reads {
				t.Errorf("credit read %d times, want %d", n, c.reads)
			}
		})
	}
	t.Run("prune exceeding pruneMinReclaim skips credit read", func(t *testing.T) {
		t.Parallel()
		store := &creditStore{guardStore: newGuardStore()}
		store.keep(contexts.Sized{Tokens: 50_000, Pictures: 3, Image: provider.ImageTokens})
		engine, env, _ := creditRig(t, &contexts.ImageCost{}, store)
		if err := env.Config.Set(contextsconfig.PruneMinReclaim, 100); err != nil {
			t.Fatal(err)
		}
		engine.Bind(env)
		if _, count, _ := engine.Prune(t.Context(), env, creditHistory(), 100_000, contexts.Pruning{TurnStart: -1}); count == 0 {
			t.Fatal("warm prune above pruneMinReclaim cut 0 results")
		}
		if n := store.credited(); n != 0 {
			t.Errorf("warm prune above pruneMinReclaim read credit %d times, want 0", n)
		}
	})
}

// Verify that a prune aborts and discards its archives if an external compaction or session/route change happens while unlocked.
func TestATrimTheEngineMovedOnFromChangesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		move  func(engine contexts.Engine, env *contexts.Env)
		moved bool
	}{
		{name: "external compaction settled", moved: true, move: func(engine contexts.Engine, _ *contexts.Env) {
			engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
		}},
		{name: "bound to another session", moved: true, move: func(engine contexts.Engine, env *contexts.Env) {
			other := *env
			other.Session = "s2"
			engine.Bind(&other)
		}},
		{name: "bound to another route", moved: true, move: func(engine contexts.Engine, env *contexts.Env) {
			other := *env
			other.Route = provider.Route{Provider: "acme", Model: "fast-1"}
			engine.Bind(&other)
		}},
		{name: "rebound to same session and route", move: func(engine contexts.Engine, env *contexts.Env) { engine.Bind(env) }},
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
				t.Fatal("prune did not read credit")
			}
			left := archives(t, dir)
			if !c.moved {
				if count != 7 || patch == nil || len(left) == 0 {
					t.Errorf("rebound prune cut %d results, patch=%v, archives=%d", count, patch, len(left))
				}
				return
			}
			if count != 0 || patch != nil || len(kept) != len(history) {
				t.Errorf("superseded prune cut %d results and returned patch=%v", count, patch)
			}
			for i := range history {
				if kept[i] != history[i] {
					t.Errorf("superseded prune modified message %d", i)
				}
			}
			if len(left) != 0 {
				t.Errorf("superseded prune left orphan archives: %v", left)
			}
		})
	}
}
