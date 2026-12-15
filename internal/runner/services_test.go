package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// starter is a configurable mock Starter that records start timestamps and appends events to said.
type starter struct {
	name   string
	last   bool
	claims bool
	limit  time.Duration
	plan   func(ctx context.Context, n int) error
	said   *journal

	mu     sync.Mutex
	starts []time.Time
}

func (s *starter) Sources() []runner.Source { return nil }

func (s *starter) Service() runner.Service {
	return runner.Service{Name: s.name, Title: "Service " + s.name, Last: s.last, Claims: s.claims, Limit: s.limit}
}

func (s *starter) Start(ctx context.Context, _ *runner.Runner) error {
	s.mu.Lock()
	s.starts = append(s.starts, time.Now())
	n := len(s.starts)
	s.mu.Unlock()
	return s.plan(ctx, n)
}

// gaps returns the durations between consecutive service start attempts.
func (s *starter) gaps() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []time.Duration
	for i := 1; i < len(s.starts); i++ {
		out = append(out, s.starts[i].Sub(s.starts[i-1]))
	}
	return out
}

func (s *starter) started() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.starts)
}

// readying wraps starter with configurable Unready output.
type readying struct {
	*starter
	mu  sync.Mutex
	why string
}

func (r *readying) Unready() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.why
}

func (r *readying) set(why string) {
	r.mu.Lock()
	r.why = why
	r.mu.Unlock()
}

// journal records ordered test events.
type journal struct {
	mu    sync.Mutex
	lines []string
}

func (j *journal) add(line string) {
	j.mu.Lock()
	j.lines = append(j.lines, line)
	j.mu.Unlock()
}

func (j *journal) read() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.lines)
}

// driver is a mock Driver that waits for cancellation.
type driver struct {
	said *journal
}

func (d *driver) Sources() []runner.Source { return []runner.Source{{Name: "test", Title: "Test"}} }

func (d *driver) Drive(ctx context.Context, _ *runner.Run) (runner.Reply, error) {
	<-ctx.Done()
	d.said.add("run")
	return runner.Reply{}, nil
}

func (d *driver) Note(context.Context, string, string) error { return nil }
func (d *driver) Idle(string) bool                           { return true }

// Helper plans for starter runs.
func dies(context.Context, int) error { return nil }

func lasts(d time.Duration) func(ctx context.Context, n int) error {
	return func(ctx context.Context, _ int) error {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(d):
			return errors.New("Timed out.")
		}
	}
}

func works(ctx context.Context, _ int) error {
	<-ctx.Done()
	return nil
}

// folder creates a temporary settings directory with the default profile selected.
func folder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	return dir
}

// started creates and starts a Runner on dir with the given registrants.
func started(t *testing.T, dir string, registrants ...runner.Registrant) *runner.Runner {
	t.Helper()
	cfg := config.New(dir)
	rn := runner.New(cfg, nil, &sessions.Registry{}, nil)
	for _, registrant := range registrants {
		rn.Register(registrant)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	rn.Start(t.Context())
	t.Cleanup(func() { cfg.Close() })
	return rn
}

// closed shuts down rn and advances synctest time to drain timers.
func closed(t *testing.T, rn *runner.Runner) error {
	t.Helper()
	err := rn.Close()
	time.Sleep(2 * time.Minute)
	synctest.Wait()
	return err
}

// standing returns the local Standing for service name.
func standing(t *testing.T, rn *runner.Runner, name string) runner.Standing {
	t.Helper()
	for _, s := range rn.Here() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no service %s", name)
	return runner.Standing{}
}

func control(t *testing.T, rn *runner.Runner, name, verb string) {
	t.Helper()
	if _, err := rn.Control(name, verb, 0); err != nil {
		t.Fatalf("%s %s: %v", verb, name, err)
	}
	synctest.Wait()
}

func seconds(ns ...int) []time.Duration {
	out := make([]time.Duration, len(ns))
	for i, n := range ns {
		out[i] = time.Duration(n) * time.Second
	}
	return out
}

func TestServices(t *testing.T) {
	t.Run("exponential backoff doubles from 1s to 60s for short-lived runs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "young", plan: dies}
			rn := started(t, folder(t), s)
			time.Sleep(200 * time.Second)
			synctest.Wait()
			if got, want := s.gaps(), seconds(1, 2, 4, 8, 16, 32, 60, 60); !slices.Equal(got[:len(want)], want) {
				t.Fatalf("restart gaps = %v, want %v", got, want)
			}
			st := standing(t, rn, "young")
			if st.Up || st.Next.IsZero() || st.Failing != st.Deaths || st.Last.Kind != runner.EndReturned ||
				st.Last.Cause != "Exited unexpectedly without a stop request." {
				t.Fatalf("after deaths: %+v", st)
			}
			if want := "Crashed; restarting at " + st.Next.Local().Format(time.TimeOnly) +
				". Exited unexpectedly without a stop request."; st.Unwell() != want {
				t.Fatalf("Unwell() = %q, want %q", st.Unwell(), want)
			}
			closed(t, rn)
		})
	})

	t.Run("runs lasting 10s or more reset restart backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "recovered"}
			s.plan = func(ctx context.Context, n int) error {
				if n == 4 {
					return lasts(12*time.Second)(ctx, n)
				}
				return errors.New("Start failed.")
			}
			rn := started(t, folder(t), s)
			time.Sleep(25 * time.Second)
			synctest.Wait()
			if got, want := s.gaps(), seconds(1, 2, 4, 12, 1); !slices.Equal(got[:len(want)], want) {
				t.Fatalf("restart gaps = %v, want %v", got, want)
			}
			if st := standing(t, rn, "recovered"); st.Last.Kind != runner.EndFailed || st.Last.Cause != "Start failed." {
				t.Fatalf("last end = %+v", st.Last)
			}
			closed(t, rn)
		})
	})

	t.Run("restarts respect 1s minimum spacing across all control paths", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "steady", plan: works}
			rn := started(t, folder(t), s)
			synctest.Wait()
			time.Sleep(300 * time.Millisecond)
			control(t, rn, "steady", runner.VerbRestart)
			time.Sleep(800 * time.Millisecond)
			synctest.Wait()
			control(t, rn, "steady", runner.VerbDown)
			if _, err := rn.Control("steady", runner.VerbRestart, 0); err == nil {
				t.Fatal("restarting a stopped service succeeded unexpectedly")
			}
			control(t, rn, "steady", runner.VerbUp)
			time.Sleep(5 * time.Second)
			synctest.Wait()
			// Restart requested at 0.3s starts at 1s; down/up at 1.1s starts at 2s.
			if got, want := s.gaps(), []time.Duration{time.Second, time.Second}; !slices.Equal(got, want) {
				t.Fatalf("restart gaps = %v, want %v", got, want)
			}
			st := standing(t, rn, "steady")
			if !st.Up || !st.Ready || st.Deaths != 0 || st.Unwell() != "" || st.Last.Kind != runner.EndStopped ||
				st.Last.Cause != "Stopped by user." {
				t.Fatalf("after up: %+v", st)
			}
			closed(t, rn)
		})
	})

	t.Run("fatal Down error keeps service stopped until started manually", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "spent"}
			s.plan = func(ctx context.Context, n int) error {
				if n == 1 {
					return runner.Down(errors.New("Missing API key."))
				}
				return works(ctx, n)
			}
			rn := started(t, folder(t), s)
			time.Sleep(3 * time.Minute)
			synctest.Wait()
			st := standing(t, rn, "spent")
			if s.started() != 1 || st.Up || st.Wanted || st.Gone != "Missing API key." || st.Last.Kind != runner.EndDown || st.Deaths != 0 {
				t.Fatalf("after Down: %+v", st)
			}
			if st.Unwell() != "Stopped until restarted. Missing API key." {
				t.Fatalf("Unwell() = %q", st.Unwell())
			}
			control(t, rn, "spent", runner.VerbUp)
			if st := standing(t, rn, "spent"); s.started() != 2 || !st.Up || st.Gone != "" {
				t.Fatalf("after up: %+v", st)
			}
			closed(t, rn)
		})
	})

	t.Run("panics count as crashes and trigger backoff restarts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "fragile"}
			values := []int{1, 2}
			s.plan = func(ctx context.Context, n int) error {
				switch n {
				case 1:
					panic("boom")
				case 2:
					// Runtime panics start lowercase; verify sentence formatting preserves them.
					if values[n+1] > 0 {
						return nil
					}
				case 3:
					panic("first line\nsecond line.")
				}
				return works(ctx, n)
			}
			rn := started(t, folder(t), s)
			began := time.Now()
			// Panics at 0s, 1s, and 3s restart with backoff; 4th run starts at 7s.
			for _, step := range []struct {
				at    time.Duration
				cause string
			}{
				{500 * time.Millisecond, "Panicked: boom."},
				{2 * time.Second, "Panicked: runtime error: index out of range [3] with length 2."},
				{5 * time.Second, "Panicked: first line second line."},
			} {
				time.Sleep(step.at - time.Since(began))
				synctest.Wait()
				if st := standing(t, rn, "fragile"); st.Up || st.Last.Kind != runner.EndPanicked || st.Last.Cause != step.cause {
					t.Fatalf("at %v: %+v, want cause %q", step.at, st, step.cause)
				}
			}
			time.Sleep(8*time.Second - time.Since(began))
			synctest.Wait()
			st := standing(t, rn, "fragile")
			if s.started() != 4 || !st.Up || st.Deaths != 3 || st.Failing != 3 || st.Last.Cause != "Panicked: first line second line." {
				t.Fatalf("after panics: %+v", st)
			}
			if got, want := s.gaps(), seconds(1, 2, 4); !slices.Equal(got, want) {
				t.Fatalf("restart gaps = %v, want %v", got, want)
			}
			closed(t, rn)
		})
	})

	t.Run("shared stop markers synchronize down and up across processes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := folder(t)
			first := &starter{name: "shared", plan: works}
			one := started(t, dir, first)
			synctest.Wait()
			control(t, one, "shared", runner.VerbDown)
			if st := standing(t, one, "shared"); st.Up || !st.Held || st.Wanted || st.Unwell() != "" || st.Last.Kind != runner.EndStopped ||
				st.Last.Cause != "Stopped by user." {
				t.Fatalf("after down: %+v", st)
			}
			second := &starter{name: "shared", plan: works}
			two := started(t, dir, second)
			synctest.Wait()
			if st := standing(t, two, "shared"); second.started() != 0 || st.Up || !st.Held {
				t.Fatalf("second process started a manually stopped service: %+v", st)
			}
			control(t, two, "shared", runner.VerbUp)
			time.Sleep(5 * time.Second)
			synctest.Wait()
			if first.started() != 2 || second.started() != 1 || !standing(t, one, "shared").Up || !standing(t, two, "shared").Up {
				t.Fatalf("after up: first started %d times, second %d", first.started(), second.started())
			}
			if others := one.Services()[1:]; len(others) != 1 || !others[0].Elsewhere || others[0].Name != "shared" {
				t.Fatalf("remote services = %+v", others)
			}
			closed(t, two)
			closed(t, one)
		})
	})

	t.Run("once runs a service once without restarting on exit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "single", plan: lasts(3 * time.Second)}
			rn := started(t, folder(t), s)
			synctest.Wait()
			control(t, rn, "single", runner.VerbOnce)
			time.Sleep(time.Minute)
			synctest.Wait()
			if st := standing(t, rn, "single"); s.started() != 1 || st.Up || st.Wanted || st.Once || st.Last.Kind != runner.EndFailed ||
				st.Last.Cause != "Timed out." {
				t.Fatalf("after single run: %+v", st)
			}
			control(t, rn, "single", runner.VerbOnce)
			time.Sleep(time.Minute)
			synctest.Wait()
			if st := standing(t, rn, "single"); s.started() != 2 || st.Up || st.Wanted || st.Unwell() != "" {
				t.Fatalf("after once while stopped: %+v", st)
			}
			closed(t, rn)
		})
	})

	t.Run("AwaitVisible selects names and checks readiness only within the visible services", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			warm := &readying{starter: &starter{name: "warm", plan: works}, why: "Warming up."}
			rn := started(t, folder(t), warm, &starter{name: "hidden", plan: works})
			defer closed(t, rn)
			synctest.Wait()
			visible := func(rows []runner.Standing) []runner.Standing {
				return slices.DeleteFunc(rows, func(s runner.Standing) bool { return s.Name != "warm" })
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			rows, met, err := rn.AwaitVisible(ctx, nil, runner.UntilReady, true, 0, visible)
			if err != nil || met || ctx.Err() == nil || len(rows) != 1 || rows[0].Name != "warm" {
				t.Fatalf("hidden service satisfied wait: rows=%+v, met=%v, err=%v", rows, met, err)
			}
			_, _, err = rn.AwaitVisible(ctx, []string{"missing"}, runner.UntilUp, false, 0, visible)
			if err == nil || strings.Contains(err.Error(), "hidden") || !strings.Contains(err.Error(), "warm") {
				t.Fatalf("unexpected available services: %v", err)
			}
		})
	})

	t.Run("Await waits for up, ready, and down across all or any services", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			warm := &readying{starter: &starter{name: "warm", plan: works}, why: "Warming up."}
			other := &starter{name: "other", plan: works}
			rn := started(t, folder(t), warm, other)
			synctest.Wait()
			if st := standing(t, rn, "warm"); !st.Up || st.Ready || st.Unready != "Warming up." || st.Unwell() != "Warming up." {
				t.Fatalf("unready state = %+v", st)
			}
			wait := func(limit time.Duration, until string, any bool, names ...string) bool {
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				_, met, err := rn.Await(ctx, names, until, any, 0)
				if err != nil {
					t.Fatal(err)
				}
				return met
			}
			began := time.Now()
			if wait(5*time.Second, runner.UntilReady, false, "warm", "other") || time.Since(began) != 5*time.Second {
				t.Fatalf("Await(ready) met unexpectedly or took %v", time.Since(began))
			}
			if !wait(time.Second, runner.UntilReady, true, "warm", "other") || !wait(time.Second, runner.UntilUp, false) {
				t.Fatal("Await(any ready) or Await(all up) did not succeed")
			}
			go func() {
				time.Sleep(3 * time.Second)
				warm.set("")
			}()
			if !wait(10*time.Second, runner.UntilReady, false, "warm", "other") {
				t.Fatal("Await(ready) did not succeed after service became ready")
			}
			if st := standing(t, rn, "warm"); !st.Ready || st.ReadySince.IsZero() || st.Unwell() != "" {
				t.Fatalf("ready state = %+v", st)
			}
			warm.set("Cooled down.")
			if st := standing(t, rn, "warm"); st.Ready || st.Unwell() != "Cooled down." {
				t.Fatalf("post-ready unready state = %+v", st)
			}
			if wait(3*time.Second, runner.UntilDown, false, "warm") {
				t.Fatal("Await(down) succeeded while service was up")
			}
			go func() {
				time.Sleep(time.Second)
				rn.Control("warm", runner.VerbDown, 0)
			}()
			if !wait(10*time.Second, runner.UntilDown, false, "warm") {
				t.Fatal("Await(down) did not succeed after VerbDown")
			}
			if _, _, err := rn.Await(t.Context(), []string{"nothing"}, runner.UntilUp, false, 0); err == nil {
				t.Fatal("Await succeeded for unknown service")
			}
			closed(t, rn)
		})
	})

	t.Run("shutdown stops early services, then active runs, then Last services within timeouts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			said := &journal{}
			early := &starter{name: "early", said: said}
			early.plan = func(ctx context.Context, _ int) error {
				<-ctx.Done()
				if errors.Is(context.Cause(ctx), runner.ErrShutdown) {
					said.add("early")
				}
				return nil
			}
			stuck := &starter{name: "stuck", limit: 2 * time.Second, said: said}
			stuck.plan = func(ctx context.Context, _ int) error {
				<-ctx.Done()
				time.Sleep(20 * time.Second)
				said.add("stuck")
				return nil
			}
			outlet := &starter{name: "outlet", last: true, said: said}
			outlet.plan = func(ctx context.Context, _ int) error {
				<-ctx.Done()
				said.add("outlet")
				return nil
			}
			rn := started(t, folder(t), &driver{said: said}, outlet, early, stuck)
			synctest.Wait()
			if _, err := rn.Dispatch(t.Context(), runner.Request{Profile: "default", Source: "test", Text: "Run until stopped."}, nil); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			began := time.Now()
			err := rn.Close()
			if took := time.Since(began); took < 2*time.Second {
				t.Fatalf("Close took %v, less than stuck service limit", took)
			}
			if err == nil || err.Error() != "Service stuck did not stop within 2 seconds." {
				t.Fatalf("Close error = %v", err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			if got, want := said.read(), []string{"early", "run", "outlet", "stuck"}; !slices.Equal(got, want) {
				t.Fatalf("shutdown order = %v, want %v", got, want)
			}
			for _, st := range rn.Here() {
				if st.Up || st.Last.Kind != runner.EndStopped || st.Last.Cause != "icebath stopped." {
					t.Fatalf("post-shutdown state = %+v", st)
				}
			}
		})
	})

	t.Run("Unwell reports unready, restarting, crashing, and permanently down services", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			well := &starter{name: "well", plan: works}
			cold := &readying{starter: &starter{name: "cold", plan: works}, why: "Cold start."}
			held := &starter{name: "held", plan: works}
			once := &starter{name: "once", plan: lasts(time.Second)}
			spent := &starter{name: "spent", plan: func(context.Context, int) error { return runner.Down(errors.New("Missing API key.")) }}
			dying := &starter{name: "dying", plan: dies}
			slow := &starter{name: "slow", limit: time.Minute}
			slow.plan = func(ctx context.Context, _ int) error {
				<-ctx.Done()
				time.Sleep(10 * time.Second)
				return nil
			}
			rn := started(t, folder(t), well, cold, held, once, spent, dying, slow)
			began := time.Now()
			synctest.Wait()
			control(t, rn, "held", runner.VerbDown)
			control(t, rn, "once", runner.VerbOnce)
			control(t, rn, "slow", runner.VerbRestart)
			time.Sleep(3 * time.Second)
			synctest.Wait()
			// At 3s: slow is restarting (finishes at 10s); dying exited at 0s, 1s, and 3s and next restarts at 7s.
			want := map[string]string{
				"well":  "",
				"cold":  "Cold start.",
				"held":  "",
				"once":  "",
				"spent": "Stopped until restarted. Missing API key.",
				"slow":  "Restarting.",
			}
			unwell := 0
			for _, st := range rn.Here() {
				got := st.Unwell()
				if got != "" {
					unwell++
				}
				if st.Name == "dying" {
					// Third run exited at 3s, so next restart is scheduled at 7s.
					want[st.Name] = "Crashed; restarting at " + st.Next.Local().Format(time.TimeOnly) +
						". Exited unexpectedly without a stop request."
					if !st.Next.Equal(began.Add(7 * time.Second)) {
						t.Fatalf("dying next restart = %v, want 7s after %v", st.Next, began)
					}
				}
				if got != want[st.Name] {
					t.Fatalf("%s Unwell() = %q, want %q (%+v)", st.Name, got, want[st.Name], st)
				}
			}
			if unwell != 4 {
				t.Fatalf("unhealthy service count = %d, want 4", unwell)
			}
			cold.set("")
			time.Sleep(10 * time.Second)
			synctest.Wait()
			for _, st := range rn.Here() {
				if st.Name == "cold" || st.Name == "slow" {
					if why := st.Unwell(); why != "" {
						t.Fatalf("%s Unwell() after recovery = %q (%+v)", st.Name, why, st)
					}
				}
			}
			closed(t, rn)
		})
	})
}

func TestVisibleKeepsTheServicesOfReachedProfiles(t *testing.T) {
	in := []runner.Standing{
		{Service: runner.Service{Name: "a"}, Profiles: []string{"work"}},
		{Service: runner.Service{Name: "b"}, Profiles: []string{"work", "home"}},
		{Service: runner.Service{Name: "c"}, Profiles: []string{"home"}},
		{Service: runner.Service{Name: "d"}, Profiles: nil},
		{Service: runner.Service{Name: "e"}, Profiles: []string{""}},
	}
	got := runner.Visible(in, func(p string) bool { return p == "work" })
	if len(got) != 2 || got[0].Name != "a" || got[1].Name != "b" {
		t.Fatalf("Visible() = %+v, want a and b", got)
	}
	if !slices.Equal(got[0].Profiles, []string{"work"}) || !slices.Equal(got[1].Profiles, []string{"work"}) {
		t.Fatalf("Visible() profiles = %q and %q, want [work] each", got[0].Profiles, got[1].Profiles)
	}
	if !slices.Equal(in[1].Profiles, []string{"work", "home"}) {
		t.Fatalf("Visible mutated input slice B profiles to %q", in[1].Profiles)
	}
}

func TestScopedClaimsServicesAndWaits(t *testing.T) {
	defaultFilter := func(rows []runner.Standing) []runner.Standing {
		return runner.Visible(rows, func(p string) bool { return p == "default" })
	}
	otherFilter := func(rows []runner.Standing) []runner.Standing {
		return runner.Visible(rows, func(p string) bool { return p == "other" })
	}

	t.Run("stopped claims service stays visible and up waits for it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rn := started(t, folder(t), &starter{name: "sched", claims: true, plan: works})
			synctest.Wait()
			if !rn.Claimed("default") {
				t.Fatal("expected runner to claim default profile")
			}
			control(t, rn, "sched", runner.VerbDown)
			st := standing(t, rn, "sched")
			if st.Up || !slices.Equal(st.Profiles, []string{"default"}) {
				t.Fatalf("stopped claims standing = %+v, want Up=false Profiles=[default]", st)
			}
			if kept := defaultFilter([]runner.Standing{st}); len(kept) != 1 || kept[0].Name != "sched" {
				t.Fatalf("filter dropped stopped claims service: %+v", kept)
			}

			go func() {
				time.Sleep(3 * time.Second)
				_, _ = rn.Control("sched", runner.VerbUp, 0)
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			rows, met, err := rn.AwaitVisible(ctx, []string{"sched"}, runner.UntilUp, false, 0, defaultFilter)
			if err != nil || !met || len(rows) != 1 || rows[0].Name != "sched" {
				t.Fatalf("AwaitVisible(up) = (rows=%+v, met=%v, err=%v), want met with sched", rows, met, err)
			}
			closed(t, rn)
		})
	})

	t.Run("AwaitVisible down on already stopped claims service returns immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rn := started(t, folder(t), &starter{name: "sched", claims: true, plan: works})
			synctest.Wait()
			if !rn.Claimed("default") {
				t.Fatal("expected runner to claim default profile")
			}
			control(t, rn, "sched", runner.VerbDown)
			began := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, met, err := rn.AwaitVisible(ctx, []string{"sched"}, runner.UntilDown, false, 0, defaultFilter)
			if err != nil || !met || time.Since(began) != 0 {
				t.Fatalf("AwaitVisible(down) = (met=%v, err=%v, took=%v), want immediate met", met, err, time.Since(began))
			}
			closed(t, rn)
		})
	})

	t.Run("AwaitVisible nil until up waits when one of two claims services is down", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rn := started(t, folder(t),
				&starter{name: "a", claims: true, plan: works},
				&starter{name: "b", claims: true, plan: works},
			)
			synctest.Wait()
			if !rn.Claimed("default") {
				t.Fatal("expected runner to claim default profile")
			}
			control(t, rn, "b", runner.VerbDown)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			rows, met, err := rn.AwaitVisible(ctx, nil, runner.UntilUp, false, 0, defaultFilter)
			if err != nil || met || len(rows) != 2 {
				t.Fatalf("AwaitVisible(nil, up) = (rows=%+v, met=%v, err=%v), want 2 rows and met=false", rows, met, err)
			}
			closed(t, rn)
		})
	})

	t.Run("restart during ready wait succeeds once service becomes ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			warm := &readying{starter: &starter{name: "warm", claims: true, plan: works}, why: "Warming up."}
			rn := started(t, folder(t), warm)
			synctest.Wait()
			if !rn.Claimed("default") {
				t.Fatal("expected runner to claim default profile")
			}
			go func() {
				time.Sleep(time.Second)
				_, _ = rn.Control("warm", runner.VerbRestart, 0)
				time.Sleep(4 * time.Second)
				warm.set("")
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			rows, met, err := rn.AwaitVisible(ctx, []string{"warm"}, runner.UntilReady, false, 0, defaultFilter)
			if err != nil || !met || len(rows) != 1 || rows[0].Name != "warm" {
				t.Fatalf("AwaitVisible(ready) across restart = (rows=%+v, met=%v, err=%v)", rows, met, err)
			}
			closed(t, rn)
		})
	})

	t.Run("process claiming none of caller profiles treats claims services as down and plain as unknown", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rn := started(t, folder(t),
				&starter{name: "sched", claims: true, plan: works},
				&starter{name: "host", claims: false, plan: works},
			)
			synctest.Wait()
			if !rn.Claimed("default") {
				t.Fatal("expected runner to claim default profile")
			}

			ctx1, cancel1 := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel1()
			rows, met, err := rn.AwaitVisible(ctx1, []string{"sched"}, runner.UntilUp, false, 0, otherFilter)
			if err != nil || met || len(rows) != 0 {
				t.Fatalf("AwaitVisible([sched], up, other) = (rows=%+v, met=%v, err=%v)", rows, met, err)
			}

			began := time.Now()
			ctx2, cancel2 := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel2()
			_, met, err = rn.AwaitVisible(ctx2, []string{"sched"}, runner.UntilDown, false, 0, otherFilter)
			if err != nil || !met || time.Since(began) != 0 {
				t.Fatalf("AwaitVisible([sched], down, other) = (met=%v, err=%v, took=%v)", met, err, time.Since(began))
			}

			ctx3, cancel3 := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel3()
			_, met, err = rn.AwaitVisible(ctx3, nil, runner.UntilReady, false, 0, otherFilter)
			if err != nil || met {
				t.Fatalf("AwaitVisible(nil, ready, other) = (met=%v, err=%v)", met, err)
			}

			began = time.Now()
			ctx4, cancel4 := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel4()
			_, met, err = rn.AwaitVisible(ctx4, nil, runner.UntilDown, false, 0, otherFilter)
			if err != nil || !met || time.Since(began) != 0 {
				t.Fatalf("AwaitVisible(nil, down, other) = (met=%v, err=%v, took=%v)", met, err, time.Since(began))
			}

			_, _, err = rn.AwaitVisible(t.Context(), []string{"host"}, runner.UntilUp, false, 0, otherFilter)
			if err == nil || !strings.Contains(err.Error(), `Unknown service "host"`) {
				t.Fatalf("AwaitVisible([host], up, other) err = %v, want Unknown service \"host\"", err)
			}
			if tail := strings.TrimPrefix(err.Error(), `Unknown service "host"`); strings.Contains(tail, "host") {
				t.Fatalf("unknown service error leaked host in available list: %v", err)
			}
			closed(t, rn)
		})
	})

	t.Run("only plain services registered meets scoped AwaitVisible nil immediately with no rows", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rn := started(t, folder(t), &starter{name: "host", claims: false, plan: works})
			synctest.Wait()
			began := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			rows, met, err := rn.AwaitVisible(ctx, nil, runner.UntilUp, false, 0, defaultFilter)
			if err != nil || !met || len(rows) != 0 || time.Since(began) != 0 {
				t.Fatalf("AwaitVisible(nil, up) with only plain services = (rows=%+v, met=%v, err=%v, took=%v)", rows, met, err, time.Since(began))
			}
			closed(t, rn)
		})
	})

	t.Run("Await before Start does not reject unknown services", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := folder(t)
			cfg := config.New(dir)
			rn := runner.New(cfg, nil, &sessions.Registry{}, nil)
			rn.Register(&starter{name: "x", plan: works})
			if err := cfg.Load(); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Use("default"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cfg.Close() })

			ctx1, cancel1 := context.WithTimeout(t.Context(), time.Second)
			defer cancel1()
			_, met, err := rn.Await(ctx1, []string{"x"}, runner.UntilUp, false, 0)
			if err != nil || met {
				t.Fatalf("Await([x], up) before Start = (met=%v, err=%v), want (false, nil)", met, err)
			}

			ctx2, cancel2 := context.WithTimeout(t.Context(), time.Second)
			defer cancel2()
			_, met, err = rn.Await(ctx2, nil, runner.UntilReady, false, 0)
			if err != nil || met {
				t.Fatalf("Await(nil, ready) before Start = (met=%v, err=%v), want (false, nil)", met, err)
			}
			closed(t, rn)
		})
	})

	t.Run("claim changes propagate to the published page", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := folder(t)
			one := started(t, dir, &starter{name: "sched", claims: true, plan: works})
			two := started(t, dir, &starter{name: "sched", claims: true, plan: works})
			time.Sleep(5 * time.Second)
			synctest.Wait()

			oneHolds := one.Claimed("default")
			twoHolds := two.Claimed("default")
			if oneHolds == twoHolds {
				t.Fatalf("expected exactly one runner to claim default: one=%v two=%v", oneHolds, twoHolds)
			}
			holder, other := one, two
			if twoHolds {
				holder, other = two, one
			}

			elsewhereRow := func(rn *runner.Runner) (runner.Standing, bool) {
				for _, s := range rn.Services() {
					if s.Elsewhere && s.Name == "sched" {
						return s, true
					}
				}
				return runner.Standing{}, false
			}

			row, ok := elsewhereRow(other)
			if !ok || !slices.Equal(row.Profiles, []string{"default"}) {
				t.Fatalf("peer published row while held = (%+v, %v), want Profiles=[default]", row, ok)
			}

			holder.Schedules(false)
			time.Sleep(5 * time.Second)
			synctest.Wait()

			row, ok = elsewhereRow(other)
			if !ok {
				t.Fatal("peer published row missing after releasing schedule")
			}
			if slices.Contains(row.Profiles, "default") {
				t.Fatalf("peer published row still lists default after Schedules(false): %+v", row)
			}

			closed(t, two)
			closed(t, one)
		})
	})
}
