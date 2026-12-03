package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// A Starter of the test's own: each run does what the plan says for its number, counted from 1, and its starts and what happened are kept
type starter struct {
	name  string
	last  bool
	limit time.Duration
	plan  func(ctx context.Context, n int) error
	// Says what happened in the order it did, shared by every starter and driver of a test
	said *journal

	mu     sync.Mutex
	starts []time.Time
}

func (s *starter) Sources() []runner.Source { return nil }

func (s *starter) Service() runner.Service {
	return runner.Service{Name: s.name, Title: "Service " + s.name, Last: s.last, Limit: s.limit}
}

func (s *starter) Start(ctx context.Context, _ *runner.Runner) error {
	s.mu.Lock()
	s.starts = append(s.starts, time.Now())
	n := len(s.starts)
	s.mu.Unlock()
	return s.plan(ctx, n)
}

// Seconds between one start and the next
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

// A starter that says whether it is ready, as the test sets it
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

// What happened in a test, in order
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

// A driver whose replies go on until their run is stopped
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

// What runs do: end at once, end after a while with a failure, work until stopped, fail with a fault, or say they must stay down
func dies(context.Context, int) error { return nil }

func lasts(d time.Duration) func(ctx context.Context, n int) error {
	return func(ctx context.Context, _ int) error {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(d):
			return errors.New("It wore out.")
		}
	}
}

func works(ctx context.Context, _ int) error {
	<-ctx.Done()
	return nil
}

// The settings folder of a test, with the profile default in use
func folder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	return dir
}

// A runner on the settings folder with the registrants given, started; closed and let settle as the test ends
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

// Stops the runner and waits out every timer it left, so the bubble ends with nothing of it going on
func closed(t *testing.T, rn *runner.Runner) error {
	t.Helper()
	err := rn.Close()
	time.Sleep(2 * time.Minute)
	synctest.Wait()
	return err
}

// How the service of the name stands in this icebath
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
	t.Run("the ladder doubles from a second to a minute while runs die young", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "young", plan: dies}
			rn := started(t, folder(t), s)
			time.Sleep(200 * time.Second)
			synctest.Wait()
			if got, want := s.gaps(), seconds(1, 2, 4, 8, 16, 32, 60, 60); !slices.Equal(got[:len(want)], want) {
				t.Fatalf("starts came %v apart, want %v", got, want)
			}
			st := standing(t, rn, "young")
			if st.Up || st.Next.IsZero() || st.Failing != st.Deaths || st.Last.Kind != runner.EndReturned ||
				st.Last.Cause != "It ended on its own before it was asked to stop." {
				t.Fatalf("after deaths: %+v", st)
			}
			if want := "It died and starts again at " + st.Next.Local().Format(time.TimeOnly) +
				". It ended on its own before it was asked to stop."; st.Unwell() != want {
				t.Fatalf("health of a service that died: %q, want %q", st.Unwell(), want)
			}
			closed(t, rn)
		})
	})

	t.Run("a run of ten seconds or more starts the ladder over", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "mended"}
			s.plan = func(ctx context.Context, n int) error {
				if n == 4 {
					return lasts(12*time.Second)(ctx, n)
				}
				return errors.New("It broke.")
			}
			rn := started(t, folder(t), s)
			time.Sleep(25 * time.Second)
			synctest.Wait()
			if got, want := s.gaps(), seconds(1, 2, 4, 12, 1); !slices.Equal(got[:len(want)], want) {
				t.Fatalf("starts came %v apart, want %v", got, want)
			}
			if st := standing(t, rn, "mended"); st.Last.Kind != runner.EndFailed || st.Last.Cause != "It broke." {
				t.Fatalf("last end: %+v", st.Last)
			}
			closed(t, rn)
		})
	})

	t.Run("no start comes sooner than a second after the last on any path", func(t *testing.T) {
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
				t.Fatal("a service taken down was started again")
			}
			control(t, rn, "steady", runner.VerbUp)
			time.Sleep(5 * time.Second)
			synctest.Wait()
			// Started again at 0.3 s, it starts at 1 s; taken down and brought up at 1.1 s, it starts at 2 s
			if got, want := s.gaps(), []time.Duration{time.Second, time.Second}; !slices.Equal(got, want) {
				t.Fatalf("starts came %v apart, want %v", got, want)
			}
			st := standing(t, rn, "steady")
			if !st.Up || !st.Ready || st.Deaths != 0 || st.Unwell() != "" || st.Last.Kind != runner.EndStopped ||
				st.Last.Cause != "A person took it down." {
				t.Fatalf("after up: %+v", st)
			}
			closed(t, rn)
		})
	})

	t.Run("a service that says it must stay down stays down until brought up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "spent"}
			s.plan = func(ctx context.Context, n int) error {
				if n == 1 {
					return runner.Down(errors.New("The key is gone."))
				}
				return works(ctx, n)
			}
			rn := started(t, folder(t), s)
			time.Sleep(3 * time.Minute)
			synctest.Wait()
			st := standing(t, rn, "spent")
			if s.started() != 1 || st.Up || st.Wanted || st.Gone != "The key is gone." || st.Last.Kind != runner.EndDown || st.Deaths != 0 {
				t.Fatalf("after its down: %+v", st)
			}
			if st.Unwell() != "It stays down. The key is gone." {
				t.Fatalf("health of a service down for good: %q", st.Unwell())
			}
			control(t, rn, "spent", runner.VerbUp)
			if st := standing(t, rn, "spent"); s.started() != 2 || !st.Up || st.Gone != "" {
				t.Fatalf("after up: %+v", st)
			}
			closed(t, rn)
		})
	})

	t.Run("a panic is a death, and the service starts again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "fragile"}
			values := []int{1, 2}
			s.plan = func(ctx context.Context, n int) error {
				switch n {
				case 1:
					panic("boom")
				case 2:
					// A fault of the runtime, whose words start in lower case as Go makes them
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
			// Faults at 0, 1 and 3 s, each started again on the ladder, the fourth run at 7 s
			for _, step := range []struct {
				at    time.Duration
				cause string
			}{
				{500 * time.Millisecond, "It failed with a fault: boom."},
				{2 * time.Second, "It failed with a fault: runtime error: index out of range [3] with length 2."},
				{5 * time.Second, "It failed with a fault: first line second line."},
			} {
				time.Sleep(step.at - time.Since(began))
				synctest.Wait()
				if st := standing(t, rn, "fragile"); st.Up || st.Last.Kind != runner.EndPanicked || st.Last.Cause != step.cause {
					t.Fatalf("at %v after the fault: %+v, want the cause %q", step.at, st, step.cause)
				}
			}
			time.Sleep(8*time.Second - time.Since(began))
			synctest.Wait()
			st := standing(t, rn, "fragile")
			if s.started() != 4 || !st.Up || st.Deaths != 3 || st.Failing != 3 || st.Last.Cause != "It failed with a fault: first line second line." {
				t.Fatalf("after the faults: %+v", st)
			}
			if got, want := s.gaps(), seconds(1, 2, 4); !slices.Equal(got, want) {
				t.Fatalf("starts came %v apart, want %v", got, want)
			}
			closed(t, rn)
		})
	})

	t.Run("a service taken down stays down in every icebath of the folder until brought up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := folder(t)
			first := &starter{name: "shared", plan: works}
			one := started(t, dir, first)
			synctest.Wait()
			control(t, one, "shared", runner.VerbDown)
			if st := standing(t, one, "shared"); st.Up || !st.Held || st.Wanted || st.Unwell() != "" || st.Last.Kind != runner.EndStopped ||
				st.Last.Cause != "A person took it down." {
				t.Fatalf("after down: %+v", st)
			}
			second := &starter{name: "shared", plan: works}
			two := started(t, dir, second)
			synctest.Wait()
			if st := standing(t, two, "shared"); second.started() != 0 || st.Up || !st.Held {
				t.Fatalf("a second icebath started a service taken down: %+v", st)
			}
			control(t, two, "shared", runner.VerbUp)
			time.Sleep(5 * time.Second)
			synctest.Wait()
			if first.started() != 2 || second.started() != 1 || !standing(t, one, "shared").Up || !standing(t, two, "shared").Up {
				t.Fatalf("brought up: first started %d times, second %d", first.started(), second.started())
			}
			if others := one.Services()[1:]; len(others) != 1 || !others[0].Elsewhere || others[0].Name != "shared" {
				t.Fatalf("the other icebath's services as one reads them: %+v", others)
			}
			closed(t, two)
			closed(t, one)
		})
	})

	t.Run("once runs a service and does not start it again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &starter{name: "single", plan: lasts(3 * time.Second)}
			rn := started(t, folder(t), s)
			synctest.Wait()
			control(t, rn, "single", runner.VerbOnce)
			time.Sleep(time.Minute)
			synctest.Wait()
			if st := standing(t, rn, "single"); s.started() != 1 || st.Up || st.Wanted || st.Once || st.Last.Kind != runner.EndFailed ||
				st.Last.Cause != "It wore out." {
				t.Fatalf("after its one run: %+v", st)
			}
			control(t, rn, "single", runner.VerbOnce)
			time.Sleep(time.Minute)
			synctest.Wait()
			if st := standing(t, rn, "single"); s.started() != 2 || st.Up || st.Wanted || st.Unwell() != "" {
				t.Fatalf("after once while down: %+v", st)
			}
			closed(t, rn)
		})
	})

	t.Run("waits for up, ready and down, every one or any, within their time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			warm := &readying{starter: &starter{name: "warm", plan: works}, why: "It warms up."}
			other := &starter{name: "other", plan: works}
			rn := started(t, folder(t), warm, other)
			synctest.Wait()
			if st := standing(t, rn, "warm"); !st.Up || st.Ready || st.Unready != "It warms up." || st.Unwell() != "It warms up." {
				t.Fatalf("not ready yet: %+v", st)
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
				t.Fatalf("a wait for ready was met, or ended after %v", time.Since(began))
			}
			if !wait(time.Second, runner.UntilReady, true, "warm", "other") || !wait(time.Second, runner.UntilUp, false) {
				t.Fatal("a wait for any service ready, or every one up, was not met")
			}
			go func() {
				time.Sleep(3 * time.Second)
				warm.set("")
			}()
			if !wait(10*time.Second, runner.UntilReady, false, "warm", "other") {
				t.Fatal("a wait for ready was not met once the service was ready")
			}
			if st := standing(t, rn, "warm"); !st.Ready || st.ReadySince.IsZero() || st.Unwell() != "" {
				t.Fatalf("ready: %+v", st)
			}
			warm.set("It cooled down.")
			if st := standing(t, rn, "warm"); st.Ready || st.Unwell() != "It cooled down." {
				t.Fatalf("no longer ready: %+v", st)
			}
			if wait(3*time.Second, runner.UntilDown, false, "warm") {
				t.Fatal("a wait for down was met while the service was up")
			}
			go func() {
				time.Sleep(time.Second)
				rn.Control("warm", runner.VerbDown, 0)
			}()
			if !wait(10*time.Second, runner.UntilDown, false, "warm") {
				t.Fatal("a wait for down was not met once the service was taken down")
			}
			if _, _, err := rn.Await(t.Context(), []string{"nothing"}, runner.UntilUp, false, 0); err == nil {
				t.Fatal("a wait for a service that is not there was taken")
			}
			closed(t, rn)
		})
	})

	t.Run("icebath stops the services that start work, then the runs, then the last, each within its time", func(t *testing.T) {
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
			if _, err := rn.Dispatch(t.Context(), runner.Request{Profile: "default", Source: "test", Text: "Go on until stopped."}, nil); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			began := time.Now()
			err := rn.Close()
			if took := time.Since(began); took < 2*time.Second {
				t.Fatalf("the stop took %v, less than the time of the service that did not stop", took)
			}
			if err == nil || err.Error() != "Service stuck did not stop within 2 seconds." {
				t.Fatalf("the stop said %v", err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			if got, want := said.read(), []string{"early", "run", "outlet", "stuck"}; !slices.Equal(got, want) {
				t.Fatalf("stopped in the order %v, want %v", got, want)
			}
			for _, st := range rn.Here() {
				if st.Up || st.Last.Kind != runner.EndStopped || st.Last.Cause != "icebath stopped." {
					t.Fatalf("after the stop: %+v", st)
				}
			}
		})
	})

	t.Run("health counts each service wanted up that is not up and ready, and each that stays down", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			well := &starter{name: "well", plan: works}
			cold := &readying{starter: &starter{name: "cold", plan: works}, why: "It is cold."}
			held := &starter{name: "held", plan: works}
			once := &starter{name: "once", plan: lasts(time.Second)}
			spent := &starter{name: "spent", plan: func(context.Context, int) error { return runner.Down(errors.New("The key is gone.")) }}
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
			// At 3 s: the slow one still stops to start again, which it does at 10 s, and the one that dies at once, started at 0, 1 and 3 s,
			// waits its next start at 7 s
			want := map[string]string{
				"well":  "",
				"cold":  "It is cold.",
				"held":  "",
				"once":  "",
				"spent": "It stays down. The key is gone.",
				"slow":  "It is stopping to start again.",
			}
			unwell := 0
			for _, st := range rn.Here() {
				got := st.Unwell()
				if got != "" {
					unwell++
				}
				if st.Name == "dying" {
					// Its third run ended at 3 s, so it starts again at 7 s
					want[st.Name] = "It died and starts again at " + st.Next.Local().Format(time.TimeOnly) +
						". It ended on its own before it was asked to stop."
					if !st.Next.Equal(began.Add(7 * time.Second)) {
						t.Fatalf("the service that died starts again at %v, want 7 s after %v", st.Next, began)
					}
				}
				if got != want[st.Name] {
					t.Fatalf("health of %s: %q, want %q (%+v)", st.Name, got, want[st.Name], st)
				}
			}
			if unwell != 4 {
				t.Fatalf("%d services not well, want 4", unwell)
			}
			cold.set("")
			time.Sleep(10 * time.Second)
			synctest.Wait()
			for _, st := range rn.Here() {
				if st.Name == "cold" || st.Name == "slow" {
					if why := st.Unwell(); why != "" {
						t.Fatalf("%s once ready and started again: %q (%+v)", st.Name, why, st)
					}
				}
			}
			closed(t, rn)
		})
	})
}
