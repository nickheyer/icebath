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

	"github.com/nickheyer/icebath/v2/internal/config"
	pauseconfig "github.com/nickheyer/icebath/v2/internal/pause/config"
)

// A feature that starts work on its own, as the runner and the agent are: what it was told to stop as stops came into force and what it
// took up as they were lifted, each by the scope word of the stop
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

// What the feature was told since it was last asked, sorted, so stops acted on in one look compare whatever their order
func (f *feature) recorded() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	halted, resumed := slices.Sorted(slices.Values(f.halted)), slices.Sorted(slices.Values(f.resumed))
	f.halted, f.resumed = nil, nil
	return halted, resumed
}

// A feature that only holds, as a scheduler does: no work of it goes on to stop, nothing of it to take up
type schedule struct{}

func (schedule) Holds(*config.Config) []Hold {
	return []Hold{{Title: "Scheduled jobs", Resume: "Jobs due meanwhile run as their catch-up says.", Waiting: -1}}
}

// One icebath of the settings folder: its settings with the default profile in use, its stop, and the feature registered in it through a
// registry nested as a plugin's is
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
		t.Fatal("a registry nested in the stop reaches the stop as its host")
	}
	f := &feature{}
	nested.Register(f)
	nested.Register(schedule{})
	return p, f
}

// The profiles whose work passes and those whose work is held, as the icebath reads them now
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

// The emergency stop as a table: each step puts stops in force or lifts them, by the scope word a person gives (all, @alpha, beta), and
// then says whose work passes and whose is held, in this icebath and in another of the same settings folder within a second, which
// features were told to stop what goes on and which took up what they held. Stop work going on is off for beta, so a stop of beta
// alone stops nothing going on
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
		// A stop whose file is there and does not read, as a person editing it by hand may leave it
		broken string
		// Whose work passes and whose is held, in both icebaths
		passes, held []string
		// Scope words of the stops the features were told to stop work for, and of those whose held work they took up
		halted, resumed []string
		// Words the stop of the first profile held tells a person who writes to it
		says string
	}{
		{what: "nothing paused", passes: profiles},
		{what: "a profile paused", engage: []string{"@alpha"}, reason: "a deploy", passes: []string{"beta", "default"},
			held: []string{"alpha"}, halted: []string{"alpha"}, says: "The profile alpha is paused by you in the app since"},
		{what: "the same profile paused again keeps its stop", engage: []string{"alpha"}, passes: []string{"beta", "default"},
			held: []string{"alpha"}, says: "for a deploy."},
		{what: "a profile whose replies go on when paused", engage: []string{"beta"}, passes: []string{"default"},
			held: []string{"alpha", "beta"}},
		{what: "everything paused over the profiles", engage: []string{"all"}, reason: "an incident", held: profiles,
			halted: []string{Everything}, says: "icebath is paused by you in the app since"},
		{what: "everything lifted, the profiles' own stops still hold", lift: []string{Everything},
			passes: []string{"default"}, held: []string{"alpha", "beta"}, resumed: []string{Everything}},
		{what: "the profiles lifted", lift: []string{"@alpha", "beta"}, passes: profiles, resumed: []string{"alpha", "beta"}},
		{what: "lifting what is not in force lifts nothing", lift: []string{Everything, "alpha"}, passes: profiles},
		{what: "a stop whose file does not read holds all the same", broken: "alpha", passes: []string{"beta", "default"},
			held: []string{"alpha"}, halted: []string{"alpha"}, says: "The profile alpha is paused."},
		{what: "and is lifted as any other", lift: []string{"alpha"}, passes: profiles, resumed: []string{"alpha"}},
	}
	for _, step := range steps {
		for _, word := range step.engage {
			scope, err := here.Scope(word)
			if err != nil {
				t.Fatalf("%s: %v", step.what, err)
			}
			_, _, stopped, err := here.Engage(ctx, scope, "you in the app", step.reason)
			if err != nil {
				t.Fatalf("%s: %v", step.what, err)
			}
			// What the person who put the stop in force is told it stopped is what the features here said they stopped
			if len(step.engage) == 1 && stopped != len(step.halted) {
				t.Errorf("%s: the stop says it stopped %d things, and the features stopped %d", step.what, stopped, len(step.halted))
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
			t.Errorf("%s: here the work of %v was stopped and of %v taken up, want %v and %v", step.what, halted, resumed, step.halted,
				step.resumed)
		}
		if step.says != "" && !strings.Contains(here.Held("alpha"), step.says) {
			t.Errorf("%s: a person writing to alpha is told %q, which does not say %q", step.what, here.Held("alpha"), step.says)
		}

		// The other icebath holds what this one does within a second of it, and acts on it at its next look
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
			t.Errorf("%s: there the work of %v was stopped and of %v taken up, want %v and %v", step.what, halted, resumed, step.halted,
				step.resumed)
		}
	}

	holds := here.Holds(here.config)
	if len(holds) != 2 || holds[0].Title != "Runs" || holds[1].Title != "Scheduled jobs" {
		t.Errorf("what is held while paused reads %v, want the runs then the scheduled jobs", holds)
	}
	if _, err := here.Scope("@nobody"); err == nil {
		t.Error("a profile there is not can't be the scope of a stop")
	}
	if _, _, _, err := here.Engage(ctx, "nobody", "you", ""); err == nil {
		t.Error("a profile there is not can't be paused")
	}
}

// What a person is told as a stop comes into force and is lifted
func TestSaid(t *testing.T) {
	at := time.Date(2001, 3, 4, 14, 2, 0, 0, time.Local)
	stop := Stop{Profile: "alpha", By: "Alice on Telegram", At: at, Reason: "a deploy"}
	if got, want := stop.Since(), "by Alice on Telegram since 4 Mar 14:02, for a deploy"; got != want {
		t.Errorf("since reads %q, want %q", got, want)
	}
	if got := Engaged(stop, false, true); !strings.Contains(got, "The profile alpha is paused, for a deploy") ||
		!strings.Contains(got, "the replies and runs going on were stopped") {
		t.Errorf("engaging tells %q", got)
	}
	if got := Engaged(stop, true, false); !strings.HasPrefix(got, "The profile alpha is paused already, by Alice") {
		t.Errorf("engaging again tells %q", got)
	}
	everything := Stop{At: at}
	if got := Lifted([]Stop{everything}, stop, true); !strings.Contains(got, "icebath runs again") ||
		!strings.Contains(got, "The profile alpha is still paused, by Alice") {
		t.Errorf("lifting with a stop that still holds tells %q", got)
	}
	if got := Lifted(nil, Stop{}, false); got != "Nothing is paused here." {
		t.Errorf("lifting nothing tells %q", got)
	}
}
