package pause

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	pauseconfig "github.com/lotekrelay/icebath/v2/internal/pause/config"
)

// feature records Halt and Resume scope arguments received during tests.
type feature struct {
	mu      sync.Mutex
	halted  []string
	resumed []string
}

func (f *feature) Holds(*config.Config) []Hold {
	return []Hold{{Title: "Runs", Resume: "Runs wait for their turn.", Waiting: -1}}
}

func (f *feature) Halt(_ context.Context, stop Stop) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.halted = append(f.halted, cmp.Or(stop.Profile, Everything))
	return 1
}

func (f *feature) Resume(_ context.Context, lifted Stop) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumed = append(f.resumed, cmp.Or(lifted.Profile, Everything))
}

// recorded returns and clears sorted halt and resume scope lists.
func (f *feature) recorded() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	halted, resumed := slices.Sorted(slices.Values(f.halted)), slices.Sorted(slices.Values(f.resumed))
	f.halted, f.resumed = nil, nil
	return halted, resumed
}

// schedule implements a hold-only registrant with no active work to halt or resume.
type schedule struct{}

func (schedule) Holds(*config.Config) []Hold {
	return []Hold{{Title: "Scheduled jobs", Resume: "Jobs due meanwhile run according to their catch-up policy.", Waiting: -1}}
}

// icebath initializes a Pause instance with nested plugin registrants for testing.
func icebath(t *testing.T, dir string) (*Pause, *feature) {
	t.Helper()
	cfg := config.New(dir)
	p := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	nested := new(Registry)
	p.Register(nested)
	if nested.Host() != p {
		t.Fatal("nested registry Host() should return parent Pause")
	}
	f := &feature{}
	nested.Register(f)
	nested.Register(schedule{})
	return p, f
}

// standing partitions profiles into unpaused and paused lists.
func standing(p *Pause, profiles []string) ([]string, []string) {
	var passes, held []string
	for _, profile := range profiles {
		if p.Held(profile) == "" {
			passes = append(passes, profile)
		} else {
			held = append(held, profile)
		}
	}
	return passes, held
}

// TestStop verifies global and per-profile pausing, unpausing, cross-process sync, and halt/resume callbacks.
func TestStop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	profiles := []string{"alpha", "beta", "default"}
	for _, name := range profiles {
		if err := os.MkdirAll(filepath.Join(dir, "profiles", name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	here, ours := icebath(t, dir)
	there, theirs := icebath(t, dir)
	if err := here.config.In("beta").Set(pauseconfig.Interrupt, false); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	steps := []struct {
		what   string
		engage []string
		reason string
		lift   []string
		// Broken stop file to test fallback behavior
		broken string
		// Expected unpaused and paused profiles
		passes, held []string
		// Expected halted and resumed scope arguments
		halted, resumed []string
		// Expected substring in alpha's pause notice
		says string
	}{
		{what: "nothing paused", passes: profiles},
		{what: "a profile paused", engage: []string{"@alpha"}, reason: "a deploy", passes: []string{"beta", "default"},
			held: []string{"alpha"}, halted: []string{"alpha"}, says: "The profile alpha is paused by you in your icebath client since"},
		{what: "the same profile paused again keeps its stop", engage: []string{"alpha"}, passes: []string{"beta", "default"},
			held: []string{"alpha"}, says: "for a deploy."},
		{what: "a profile with interrupt disabled", engage: []string{"beta"}, passes: []string{"default"},
			held: []string{"alpha", "beta"}},
		{what: "everything paused over the profiles", engage: []string{"all"}, reason: "an incident", held: profiles,
			halted: []string{Everything}, says: "icebath is paused by you in your icebath client since"},
		{what: "everything lifted while profile stops remain", lift: []string{Everything},
			passes: []string{"default"}, held: []string{"alpha", "beta"}, resumed: []string{Everything}},
		{what: "the profiles lifted", lift: []string{"@alpha", "beta"}, passes: profiles, resumed: []string{"alpha", "beta"}},
		{what: "lifting inactive stops does nothing", lift: []string{Everything, "alpha"}, passes: profiles},
		{what: "corrupt stop file still pauses", broken: "alpha", passes: []string{"beta", "default"},
			held: []string{"alpha"}, halted: []string{"alpha"}, says: "The profile alpha is paused."},
		{what: "corrupt stop file can be lifted", lift: []string{"alpha"}, passes: profiles, resumed: []string{"alpha"}},
	}
	for _, step := range steps {
		for _, word := range step.engage {
			scope, err := here.Scope(word)
			if err != nil {
				t.Fatalf("%s: %v", step.what, err)
			}
			_, _, stopped, err := here.Engage(ctx, scope, "you in your icebath client", step.reason)
			if err != nil {
				t.Fatalf("%s: %v", step.what, err)
			}
			// Stopped count matches the number of features halted
			if len(step.engage) == 1 && stopped != len(step.halted) {
				t.Errorf("%s: stopped count = %d, want %d", step.what, stopped, len(step.halted))
			}
		}
		var scopes []string
		for _, word := range step.lift {
			scope, err := here.Scope(word)
			if err != nil {
				t.Fatalf("%s: %v", step.what, err)
			}
			scopes = append(scopes, scope)
		}
		if len(scopes) > 0 {
			if _, err := here.Lift(ctx, scopes...); err != nil {
				t.Fatalf("%s: %v", step.what, err)
			}
		}
		if step.broken != "" {
			if err := os.WriteFile(here.path(step.broken), []byte("{ not a stop"), 0o600); err != nil {
				t.Fatal(err)
			}
			here.forget(here.path(step.broken))
			here.settle(ctx)
		}

		passes, held := standing(here, profiles)
		if !slices.Equal(passes, step.passes) || !slices.Equal(held, step.held) {
			t.Errorf("%s: here %v pass and %v are held, want %v and %v", step.what, passes, held, step.passes, step.held)
		}
		halted, resumed := ours.recorded()
		if !slices.Equal(halted, step.halted) || !slices.Equal(resumed, step.resumed) {
			t.Errorf("%s: here work stopped for %v and resumed for %v, want %v and %v", step.what, halted, resumed, step.halted,
				step.resumed)
		}
		if step.says != "" && !strings.Contains(here.Held("alpha"), step.says) {
			t.Errorf("%s: Held(\"alpha\") = %q, want substring %q", step.what, here.Held("alpha"), step.says)
		}

		// Verify the sibling instance observes the change within 2*fresh.
		deadline := time.Now().Add(2 * fresh)
		for {
			passes, held = standing(there, profiles)
			if slices.Equal(passes, step.passes) && slices.Equal(held, step.held) || time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !slices.Equal(passes, step.passes) || !slices.Equal(held, step.held) {
			t.Errorf("%s: there %v pass and %v are held, want %v and %v", step.what, passes, held, step.passes, step.held)
		}
		there.settle(ctx)
		halted, resumed = theirs.recorded()
		if !slices.Equal(halted, step.halted) || !slices.Equal(resumed, step.resumed) {
			t.Errorf("%s: there work stopped for %v and resumed for %v, want %v and %v", step.what, halted, resumed, step.halted,
				step.resumed)
		}
	}

	holds := here.Holds(here.config)
	if len(holds) != 2 || holds[0].Title != "Runs" || holds[1].Title != "Scheduled jobs" {
		t.Errorf("Holds() = %v, want Runs then Scheduled jobs", holds)
	}
	if _, err := here.Scope("@nobody"); err == nil {
		t.Error("Scope(@nobody) succeeded, want error for unknown profile")
	}
	if _, _, _, err := here.Engage(ctx, "nobody", "you", ""); err == nil {
		t.Error("Engage(nobody) succeeded, want error for unknown profile")
	}
}

// TestSaid verifies formatting of pause and unpause messages.
func TestSaid(t *testing.T) {
	at := time.Date(2001, 3, 4, 14, 2, 0, 0, time.Local)
	stop := Stop{Profile: "alpha", By: "Alice on Telegram", At: at, Reason: "a deploy"}
	if got, want := stop.Since(), "by Alice on Telegram since 4 Mar 14:02, for a deploy"; got != want {
		t.Errorf("Since() = %q, want %q", got, want)
	}
	if got := Engaged(stop, false, true); !strings.Contains(got, "The profile alpha is paused, for a deploy") ||
		!strings.Contains(got, "running replies and runs were stopped") {
		t.Errorf("Engaged() = %q", got)
	}
	if got := Engaged(stop, true, false); !strings.HasPrefix(got, "The profile alpha is already paused, by Alice") {
		t.Errorf("Engaged(already) = %q", got)
	}
	everything := Stop{At: at}
	if got := Lifted([]Stop{everything}, stop, true); !strings.Contains(got, "icebath resumed") ||
		!strings.Contains(got, "The profile alpha is still paused, by Alice") {
		t.Errorf("Lifted() = %q", got)
	}
	if got := Lifted(nil, Stop{}, false); got != "Nothing is paused here." {
		t.Errorf("Lifted(nil) = %q", got)
	}
}
