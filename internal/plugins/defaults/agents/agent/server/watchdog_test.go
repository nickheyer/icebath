package server

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// watchWait is how long a test waits for what must happen at once before it fails. It only fails a test, it never paces one
const watchWait = 30 * time.Second

// watchEngine is a context engine whose status says what status gives, and whose compressions answer by the kind of try each is: a summary,
// a retry on the first entry of the summary model's fallback chain, or a summary built without a model. Each try's kind is kept with the
// memory it was handed, and so is how each compression was settled and how often an attempt was put back. restored runs as an attempt is
// put back. Every method of the engine's contract is its own, so no path the agent takes with it reaches a method nobody wrote
type watchEngine struct {
	status   contexts.Status
	answers  map[string]watchAnswer
	restored func()
	mu       sync.Mutex
	tries    []string
	memories []string
	settled  []contexts.Outcome
	restores int
	// Closed and made again each time a try reaches the engine
	came chan struct{}
}

// watchAnswer answers one try of a compression
type watchAnswer func(ctx context.Context, env *contexts.Env, request *contexts.Request) (*contexts.Result, error)

func (e *watchEngine) Bind(*contexts.Env)                      {}
func (e *watchEngine) Turn([]*sessionsv1.Message)              {}
func (e *watchEngine) Observe(*provider.Usage) bool            { return false }
func (e *watchEngine) Due(context.Context, int) (bool, string) { return true, "" }
func (e *watchEngine) Defer(int) bool                          { return false }
func (e *watchEngine) Maintain([]*sessionsv1.Message) bool     { return false }
func (e *watchEngine) Compressible([]*sessionsv1.Message) bool {
	return true
}

func (e *watchEngine) Prune(_ context.Context, _ *contexts.Env, messages []*sessionsv1.Message, _ int, _ contexts.Pruning) (
	[]*sessionsv1.Message, int, map[string]any) {
	return messages, 0, nil
}

func (e *watchEngine) Pruned(bool, bool) {}

func (e *watchEngine) Select(_, _ []*sessionsv1.Message, _ *sessionsv1.Message, _ int) []*sessionsv1.Message {
	return nil
}

func (e *watchEngine) Prepare(context.Context, *contexts.Env, []*sessionsv1.Message, string) {}

func (e *watchEngine) Finished(context.Context, *contexts.Env, []*sessionsv1.Message) (*contexts.Result, error) {
	return nil, nil
}

func (e *watchEngine) Announce(string, string) string         { return "" }
func (e *watchEngine) TimedOut(string, string, time.Duration) {}
func (e *watchEngine) Compressed(string, string)              {}
func (e *watchEngine) Start(*contexts.Env)                    {}
func (e *watchEngine) End([]*sessionsv1.Message)              {}
func (e *watchEngine) Status() contexts.Status                { return e.status }

func (e *watchEngine) Settled(outcome contexts.Outcome) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.settled = append(e.settled, outcome)
}

func (e *watchEngine) Snapshot() func() {
	return func() {
		e.mu.Lock()
		e.restores++
		e.mu.Unlock()
		if e.restored != nil {
			e.restored()
		}
	}
}

func (e *watchEngine) Compress(ctx context.Context, env *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
	kind := tryOf(request)
	e.mu.Lock()
	e.tries = append(e.tries, kind)
	e.memories = append(e.memories, request.Memory)
	if e.came != nil {
		close(e.came)
	}
	e.came = make(chan struct{})
	e.mu.Unlock()
	answer, ok := e.answers[kind]
	if !ok {
		return nil, errors.New("the test engine has no answer for a try of the kind " + kind)
	}
	return answer(ctx, env, request)
}

// entered waits until the n-th try reached the engine, so the time the test then lets pass is time that try spent in it: a try the
// watchdog gives up before its worker got that far asks the engine nothing
func (e *watchEngine) entered(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(watchWait)
	for {
		e.mu.Lock()
		if e.came == nil {
			e.came = make(chan struct{})
		}
		tries, came := len(e.tries), e.came
		e.mu.Unlock()
		if tries >= n {
			return
		}
		select {
		case <-came:
		case <-deadline:
			t.Fatalf("%d tries reached the engine, not %d", tries, n)
		}
	}
}

// kinds returns the kind of each try made so far, in order
func (e *watchEngine) kinds() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.tries)
}

// remembered returns the memory each try was handed, in order
func (e *watchEngine) remembered() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.memories)
}

// outcomes returns how each compression was settled
func (e *watchEngine) outcomes() []contexts.Outcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.settled)
}

// putBack returns how often an attempt was put back
func (e *watchEngine) putBack() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restores
}

// tryOf names the kind of a try: summary, entry or deterministic, with +bypass when it skips the failure cooldown
func tryOf(request *contexts.Request) string {
	kind := "summary"
	switch {
	case request.Deterministic && request.Entry:
		kind = "deterministic+entry"
	case request.Deterministic:
		kind = "deterministic"
	case request.Entry:
		kind = "entry"
	}
	if request.Bypass {
		kind += "+bypass"
	}
	return kind
}

const (
	summaryTry       = "summary"
	entryTry         = "entry+bypass"
	deterministicTry = "deterministic+bypass"
)

// releaser returns the channel the test's blocked fakes wait on, and what closes it: at once when the test calls it, and as the test ends
// at the latest, before the rig is closed, so no fake stays blocked past the test. Made after the rig, whose cleanup then runs after it
func releaser(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	release := make(chan struct{})
	let := sync.OnceFunc(func() { close(release) })
	t.Cleanup(let)
	return release, let
}

// wedged answers a try that ignores its context and holds until release is closed, then returns a summary that would be stored
func wedged(release <-chan struct{}) watchAnswer {
	return func(context.Context, *contexts.Env, *contexts.Request) (*contexts.Result, error) {
		<-release
		return summaryResult(), nil
	}
}

// summarized answers a try at once with a summary made the way method names
func summarized(method string) watchAnswer {
	return func(context.Context, *contexts.Env, *contexts.Request) (*contexts.Result, error) {
		result := summaryResult()
		result.Record.Method = method
		return result, nil
	}
}

// releasingStore is the rig's store whose coordination tells released the holder of each compression lock it let go, once it is let go
type releasingStore struct {
	sessions.Store
	released chan string
}

func (s *releasingStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s}
}

func (s *releasingStore) Coordination() authority.Coordination {
	return releasingLocks{Coordination: s.Store.Coordination(), released: s.released}
}

type releasingLocks struct {
	authority.Coordination
	released chan string
}

func (c releasingLocks) ReleaseCompressionLock(ctx context.Context, session, holder string) error {
	err := c.Coordination.ReleaseCompressionLock(ctx, session, holder)
	c.released <- holder
	return err
}

// watchRig returns the compress rig with the stall limit of its profile at idle, and the channel its store tells each released lock on
func watchRig(t *testing.T, idle string) (*ledgerRig, *run, chan string) {
	t.Helper()
	rig, r := compressRig(t)
	if err := rig.cfg.In("default").Set(contextsconfig.IdleTimeout, idle); err != nil {
		t.Fatal(err)
	}
	released := make(chan string, 64)
	rig.a.sessions.Register(&releasingStore{Store: rig.store, released: released})
	return rig, r, released
}

// stallOf returns the stall limit the watchdog reads from the settings of the run's session
func stallOf(rig *ledgerRig, r *run) time.Duration {
	return rig.a.settings(r).GetDuration(contextsconfig.IdleTimeout)
}

// engineKinds registers the context engine kinds given
type engineKinds []contexts.Kind

func (k engineKinds) Kinds() []contexts.Kind { return k }

// withEntry has the profile's context engine summarize as a helper task whose fallback chain names one model and that sets no time limit of
// its own, and returns the helper models a turn hands the engine. The engine is the one the agent opens for the session too, as it does
// once a compaction is stored
func withEntry(t *testing.T, rig *ledgerRig, engine contexts.Engine) *auxiliary.Client {
	t.Helper()
	task := auxiliary.Task{Name: "acme-summary"}
	rig.a.contexts.Register(engineKinds{{Name: "acme-engine", Title: "Acme engine", Task: task.Name,
		New: func() contexts.Engine { return engine }}})
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{
		{Key: auxiliaryconfig.Key, Title: "Helper models"},
		{Key: auxiliaryconfig.Key + "." + task.Name, Parent: auxiliaryconfig.Key, Title: "Acme summary", Settings: []config.Setting{
			{Key: task.Key(auxiliaryconfig.Timeout), Title: "Time limit", Default: time.Duration(0)},
			{Key: task.Key(auxiliaryconfig.FallbackChain), Title: "Fallback models", Default: []string{"acme:fast-1"}},
		}},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return &auxiliary.Client{Tasks: &auxiliary.Registry{}, Config: cfg}
}

// watchReturn is what compress returned
type watchReturn struct {
	out compressed
	err error
}

// startCompress runs compress for the run's session on the engine on a goroutine of its own, and returns what it returns once it does
func startCompress(ctx context.Context, rig *ledgerRig, r *run, env *contexts.Env, engine contexts.Engine, ask compressing) <-chan watchReturn {
	settings := rig.a.settings(r)
	if env == nil {
		env = &contexts.Env{}
	}
	env.Session, env.Config = r.sessionID(), settings
	done := make(chan watchReturn, 1)
	go func() {
		out, err := rig.a.compress(ctx, r, settings, env, engine, ask)
		done <- watchReturn{out, err}
	}()
	return done
}

// compressReturned waits for compress to return, failing the test when it does not
func compressReturned(t *testing.T, done <-chan watchReturn) watchReturn {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(watchWait):
		t.Fatal("compress did not return while the summary it gave up on was still blocked")
	}
	return watchReturn{}
}

// slotsFreed waits until every slot of the compression pool is free, by taking each of them, and lets them go again: once it returns, each
// worker the watchdog left has returned
func slotsFreed(t *testing.T, a *Agent) {
	t.Helper()
	deadline := time.After(watchWait)
	for i := range compressionSlots {
		select {
		case a.slots <- struct{}{}:
		case <-deadline:
			t.Fatalf("%d slots of the compression pool stayed taken after every summary returned", compressionSlots-i)
		}
	}
	for range compressionSlots {
		<-a.slots
	}
}

// lockReleased waits until the store let go of the compression lock the holder holds, failing the test when it does not
func lockReleased(t *testing.T, released <-chan string, holder string) {
	t.Helper()
	deadline := time.After(watchWait)
	for {
		select {
		case got := <-released:
			if got == holder {
				return
			}
		case <-deadline:
			t.Fatalf("the compression lock %q was never let go", holder)
		}
	}
}

// notReleased fails the test when the store let go of a compression lock so far
func notReleased(t *testing.T, released <-chan string) {
	t.Helper()
	select {
	case gone := <-released:
		t.Errorf("the lock %q was let go while the worker that kept it still ran", gone)
	default:
	}
}

// transcriptHeld fails the test when the rig's session no longer holds the three exchanges compressRig stored
func transcriptHeld(t *testing.T, rig *ledgerRig) {
	t.Helper()
	held, err := rig.store.Messages(t.Context(), rig.id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 6 || held[5].GetText() != lastAnswer {
		t.Errorf("the session holds %d messages after a summary that was given up, not the 6 it held", len(held))
	}
}

// A turn's compression whose summary hangs and ignores its context returns once the summary is given up for its silence, while that summary
// is still blocked: the watchdog leaves a stalled worker at once instead of waiting for it, and the session goes on without a summary
// (owner's item 1; upstream run_compress_context_with_progress_timeout returns (messages, system_prompt_fallback) and detaches the worker,
// agent/conversation_compression.py:1112-1131 and :1262-1280; test_fence_level_retry_ladder_is_unchanged_without_a_prior_timeout,
// tests/agent/test_compression_stall_deterministic_fallback.py:158, a worker blocked on an event the test holds)
func TestATurnsCompressionReturnsWhileItsSummaryIsWedged(t *testing.T) {
	t.Parallel()
	rig, r, _ := watchRig(t, "200ms")
	clock := clocked(rig)
	release, let := releaser(t)
	var returned atomic.Bool
	hold := wedged(release)
	engine := &watchEngine{answers: map[string]watchAnswer{summaryTry: func(ctx context.Context, env *contexts.Env,
		request *contexts.Request) (*contexts.Result, error) {
		defer returned.Store(true)
		return hold(ctx, env, request)
	}}}
	done := startCompress(t.Context(), rig, r, nil, engine, compressing{trigger: "preflight", tokens: 5000})
	engine.entered(t, 1)
	clock.passes(t, stallOf(rig, r))
	got := compressReturned(t, done)
	if returned.Load() {
		t.Fatal("the wedged summary returned before compress did")
	}
	if got.err != nil || got.out.reason != "timeout" || got.out.stored {
		t.Errorf("a turn whose summary was given up came to %q, stored %v (%v), not a timeout", got.out.reason, got.out.stored, got.err)
	}
	if kinds := engine.kinds(); !slices.Equal(kinds, []string{summaryTry}) {
		t.Errorf("the turn tried %v, not the one summary with no fallback entry or earlier stall", kinds)
	}
	transcriptHeld(t, rig)
	let()
	slotsFreed(t, rig.a)
	if outcomes := engine.outcomes(); len(outcomes) != 0 {
		t.Errorf("the late result of the given-up summary was settled as %v", outcomes)
	}
}

// After the summary stalls, the compression is tried once on the first entry of the summary model's fallback chain and, after a stall the
// engine counted before, once more with a summary built without a model; each retry skips the failure cooldown, and the deterministic one is
// no fallback-entry try. The first retry whose summary compressed anything is stored (upstream _stall_retry_routes and
// _retry_compression_after_stall, agent/conversation_compression.py:837-1000; test_second_consecutive_stall_commits_the_deterministic_fallback_summary,
// tests/agent/test_compression_stall_deterministic_fallback.py:100)
func TestAStalledSummaryIsRetriedOnTheFallbackEntryThenWithoutAModel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		entry func(release <-chan struct{}) watchAnswer
		kinds []string
		// Workers given up that still run once compress returned, each holding a slot of the pool
		orphans int
		// Tries given up for their silence, each after the stall limit passed
		stalls int
	}{
		{name: "the entry recovers", entry: func(<-chan struct{}) watchAnswer { return summarized("summary") },
			kinds: []string{summaryTry, entryTry}, orphans: 1, stalls: 1},
		{name: "the entry stalls too", entry: wedged, kinds: []string{summaryTry, entryTry, deterministicTry}, orphans: 2, stalls: 2},
		{name: "the entry compressed nothing", entry: func(<-chan struct{}) watchAnswer { return summarized("none") },
			kinds: []string{summaryTry, entryTry, deterministicTry}, orphans: 1, stalls: 1},
		{name: "the entry failed", entry: func(<-chan struct{}) watchAnswer {
			return func(context.Context, *contexts.Env, *contexts.Request) (*contexts.Result, error) {
				return nil, errors.New("the fallback model failed")
			}
		}, kinds: []string{summaryTry, entryTry, deterministicTry}, orphans: 1, stalls: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rig, r, _ := watchRig(t, "200ms")
			clock := clocked(rig)
			release, let := releaser(t)
			engine := &watchEngine{status: contexts.Status{Window: 128000, Stalls: 1}, answers: map[string]watchAnswer{
				summaryTry: wedged(release), entryTry: c.entry(release), deterministicTry: summarized("deterministic")}}
			env := &contexts.Env{Aux: withEntry(t, rig, engine)}
			done := startCompress(t.Context(), rig, r, env, engine, compressing{trigger: "preflight", tokens: 5000})
			for stall := range c.stalls {
				engine.entered(t, stall+1)
				clock.passes(t, stallOf(rig, r))
			}
			got := compressReturned(t, done)
			if got.err != nil || !got.out.stored {
				t.Errorf("the retried summary came to %q (%v), not stored", got.out.reason, got.err)
			}
			if kinds := engine.kinds(); !slices.Equal(kinds, c.kinds) {
				t.Errorf("the tries were %v, not %v", kinds, c.kinds)
			}
			if n := len(rig.a.slots); n != c.orphans {
				t.Errorf("%d slots of the pool are taken once the summary returned, not the %d its given-up workers hold", n, c.orphans)
			}
			let()
			slotsFreed(t, rig.a)
		})
	}
}

// A stop is no stalled route: a turn stopped while its summary runs, between a stall and its retry, or while the fallback entry runs,
// returns the stop and starts no further try, though a fallback entry and an earlier stall would retry a stall (upstream
// run_compress_context_with_progress_timeout, a hard interrupt ends the ladder, agent/conversation_compression.py:893-900 and :1262-1280)
func TestNoRetryStartsAfterAStop(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		idle string
		// rig sets the engine up; stop ends the turn. waits has the test end the turn once the try it names tells entered it started
		rig   func(engine *watchEngine, stop context.CancelFunc, entered chan<- string)
		waits bool
		kinds []string
		// Tries given up for their silence before the stop, each after the stall limit passed
		stalls int
	}{
		{name: "during the summary", idle: "1m", waits: true, rig: func(engine *watchEngine, _ context.CancelFunc, entered chan<- string) {
			engine.answers[summaryTry] = func(ctx context.Context, _ *contexts.Env, _ *contexts.Request) (*contexts.Result, error) {
				entered <- summaryTry
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, kinds: []string{summaryTry}},
		{name: "between the stall and its retry", idle: "200ms", rig: func(engine *watchEngine, stop context.CancelFunc, _ chan<- string) {
			engine.restored = stop
		}, kinds: []string{summaryTry}, stalls: 1},
		{name: "during the fallback entry", idle: "200ms", waits: true, rig: func(engine *watchEngine, _ context.CancelFunc, entered chan<- string) {
			engine.answers[entryTry] = func(ctx context.Context, _ *contexts.Env, _ *contexts.Request) (*contexts.Result, error) {
				entered <- entryTry
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, kinds: []string{summaryTry, entryTry}, stalls: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rig, r, _ := watchRig(t, c.idle)
			clock := clocked(rig)
			release, let := releaser(t)
			engine := &watchEngine{status: contexts.Status{Window: 128000, Stalls: 1}, answers: map[string]watchAnswer{
				summaryTry: wedged(release), entryTry: wedged(release), deterministicTry: summarized("deterministic")}}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			entered := make(chan string, 1)
			c.rig(engine, stop, entered)
			env := &contexts.Env{Aux: withEntry(t, rig, engine)}
			done := startCompress(ctx, rig, r, env, engine, compressing{trigger: "preflight", tokens: 5000})
			for stall := range c.stalls {
				engine.entered(t, stall+1)
				clock.passes(t, stallOf(rig, r))
			}
			if c.waits {
				select {
				case <-entered:
				case <-time.After(watchWait):
					t.Fatal("the try the stop is made in never started")
				}
				stop()
			}
			got := compressReturned(t, done)
			if !errors.Is(got.err, context.Canceled) || got.out.stored {
				t.Errorf("the stopped summary returned %v, stored %v, not the stop", got.err, got.out.stored)
			}
			if kinds := engine.kinds(); !slices.Equal(kinds, c.kinds) {
				t.Errorf("the tries were %v, not %v: a retry started after the stop", kinds, c.kinds)
			}
			transcriptHeld(t, rig)
			let()
			slotsFreed(t, rig.a)
		})
	}
}

// A worker the watchdog left keeps its slot of the compression pool until it returns, so no more summaries run than the pool allows, and
// lets go of it then. Left for its silence it holds no lock, so the session may be summarized again at once; left at the total ceiling
// after its grace it keeps the session's compression lock too, so no other summary overlaps a provider call that may still be in flight,
// and lets go of that once it returns. Either way the attempt is put back once, a summary made beside the session's work as well (upstream
// _release_cancelled_worker, agent/conversation_compression.py:646-665 and :1090-1109, "retaining the session compression lease until it
// exits so no new attempt overlaps it"; RV4 fault 11: a beside summary the watchdog gave up runs its snapshot restore)
func TestAGivenUpWorkerKeepsItsSlotAndAtTheCeilingTheLockUntilItReturns(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		ask  compressing
		// The given-up worker keeps the compression lock once compress returned
		keepsLock bool
		overran   bool
	}{
		{name: "left for its silence", ask: compressing{trigger: "preflight", tokens: 5000}},
		{name: "left at the total ceiling", ask: compressing{trigger: "cleanup", beside: true, idle: time.Minute, ceiling: 50 * time.Millisecond},
			keepsLock: true, overran: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rig, r, released := watchRig(t, "200ms")
			clock := clocked(rig)
			release, let := releaser(t)
			engine := &watchEngine{answers: map[string]watchAnswer{summaryTry: wedged(release)}}
			done := startCompress(t.Context(), rig, r, nil, engine, c.ask)
			engine.entered(t, 1)
			// One that overran is given up at its total ceiling after its grace, the other once the stall limit passed
			if c.overran {
				clock.overruns(t, c.ask.ceiling)
			} else {
				clock.passes(t, stallOf(rig, r))
			}
			got := compressReturned(t, done)
			if got.err != nil || got.out.reason != "timeout" || got.out.overran != c.overran {
				t.Fatalf("the summary came to %q, overran %v (%v), not a timeout that overran %v", got.out.reason, got.out.overran, got.err,
					c.overran)
			}
			if n := engine.putBack(); n != 1 {
				t.Errorf("the attempt the watchdog gave up was put back %d times, not once", n)
			}
			if n := len(rig.a.slots); n != 1 {
				t.Errorf("%d slots of the pool are taken while the given-up worker runs, not 1", n)
			}
			holder := lockHolder(t, rig)
			if (holder != "") != c.keepsLock {
				t.Errorf("while the given-up worker runs the compression lock is held by %q; the worker keeps it: %v", holder, c.keepsLock)
			}
			if c.keepsLock {
				notReleased(t, released)
			}
			let()
			if c.keepsLock {
				// The worker lets go of its slot before the lock, so once the lock is let go both are
				lockReleased(t, released, holder)
				if n := len(rig.a.slots); n != 0 {
					t.Errorf("%d slots of the pool stay taken once the worker returned", n)
				}
				if after := lockHolder(t, rig); after != "" {
					t.Errorf("the lock is still held by %q once the worker returned", after)
				}
			}
			slotsFreed(t, rig.a)
			if outcomes := engine.outcomes(); len(outcomes) != 0 {
				t.Errorf("the late result of the given-up worker was settled as %v", outcomes)
			}
			transcriptHeld(t, rig)
		})
	}
}

// A run given up at the total ceiling that never returns keeps the session's compression lock no longer than the agent runs: once the agent
// closes, the lock is let go, so the session can be summarized again by whoever runs it next (RV4 fault 2: summaryHold.retain lets the share
// go when the run returns, after one lock lifetime, or when the agent closes; upstream _release_cancelled_worker holds the lease only while
// the worker can still write, agent/conversation_compression.py:646-665)
func TestARunGivenUpAtTheCeilingLetsGoOfTheLockWhenTheAgentCloses(t *testing.T) {
	t.Parallel()
	rig, r, released := watchRig(t, "200ms")
	clock := clocked(rig)
	release, _ := releaser(t)
	engine := &watchEngine{answers: map[string]watchAnswer{summaryTry: wedged(release)}}
	const ceiling = 50 * time.Millisecond
	done := startCompress(t.Context(), rig, r, nil, engine, compressing{trigger: "cleanup", beside: true, idle: time.Minute, ceiling: ceiling})
	engine.entered(t, 1)
	clock.overruns(t, ceiling)
	got := compressReturned(t, done)
	if got.err != nil || got.out.reason != "timeout" || !got.out.overran {
		t.Fatalf("the summary came to %q, overran %v (%v), not a timeout at the ceiling", got.out.reason, got.out.overran, got.err)
	}
	holder := lockHolder(t, rig)
	if holder == "" {
		t.Fatal("the run given up at the ceiling kept no compression lock while it ran")
	}
	notReleased(t, released)
	rig.shut()
	lockReleased(t, released, holder)
	if after := lockHolder(t, rig); after != "" {
		t.Errorf("the lock is still held by %q once the agent closed", after)
	}
}

// A run given up at the total ceiling that never returns, in an agent that goes on running, keeps the session's compression lock for one
// lifetime of the lock and lets go of it then, so the session can be summarized again; the run keeps its slot of the pool until it returns
// (RV4 fault 2: summaryHold.retain lets the share go when the run returns, after one lock lifetime, or when the agent closes; upstream
// _release_cancelled_worker holds the lease only while the worker can still write, agent/conversation_compression.py:646-665)
func TestARunGivenUpAtTheCeilingLetsGoOfTheLockAfterOneLifetime(t *testing.T) {
	t.Parallel()
	rig, r, released := watchRig(t, "200ms")
	clock := clocked(rig)
	release, _ := releaser(t)
	var returned atomic.Bool
	hold := wedged(release)
	engine := &watchEngine{answers: map[string]watchAnswer{summaryTry: func(ctx context.Context, env *contexts.Env,
		request *contexts.Request) (*contexts.Result, error) {
		defer returned.Store(true)
		return hold(ctx, env, request)
	}}}
	const ceiling = 50 * time.Millisecond
	done := startCompress(t.Context(), rig, r, nil, engine, compressing{trigger: "cleanup", beside: true, idle: time.Minute, ceiling: ceiling})
	engine.entered(t, 1)
	clock.overruns(t, ceiling)
	got := compressReturned(t, done)
	if got.err != nil || got.out.reason != "timeout" || !got.out.overran {
		t.Fatalf("the summary came to %q, overran %v (%v), not a timeout at the ceiling", got.out.reason, got.out.overran, got.err)
	}
	holder := lockHolder(t, rig)
	if holder == "" {
		t.Fatal("the run given up at the ceiling kept no compression lock while it ran")
	}
	// The share of the lock waits one lifetime of the lock on the agent's clock, and nothing let go of the lock before it passed
	clock.awaits(t, authority.CompressionLockTTL)
	notReleased(t, released)
	clock.advance(authority.CompressionLockTTL)
	lockReleased(t, released, holder)
	if after := lockHolder(t, rig); after != "" {
		t.Errorf("the lock is still held by %q one lifetime after the run was given up", after)
	}
	if returned.Load() {
		t.Fatal("the run returned, so the lock was let go for its return rather than its lifetime")
	}
	if n := len(rig.a.slots); n != 1 {
		t.Errorf("%d slots of the pool are taken while the run that never returned runs, not its 1", n)
	}
}

// A turn stopped while its summary ignores the stop gives the summary the grace to return and no longer: compress returns the stop once the
// grace passed, while the summary is still blocked, and the summary keeps its slot of the pool until it returns, its late result settled
// nowhere (upstream run_compress_context_with_progress_timeout waits _CANCEL_GRACE_SECONDS for a cancelled worker, then
// _release_cancelled_worker leaves it, agent/conversation_compression.py:646-665 and :1262-1280)
func TestAStopWhoseSummaryIgnoresItReturnsAfterTheGrace(t *testing.T) {
	t.Parallel()
	rig, r, _ := watchRig(t, "200ms")
	clock := clocked(rig)
	release, let := releaser(t)
	entered := make(chan struct{}, 1)
	var returned atomic.Bool
	engine := &watchEngine{answers: map[string]watchAnswer{summaryTry: func(context.Context, *contexts.Env, *contexts.Request) (
		*contexts.Result, error) {
		entered <- struct{}{}
		<-release
		returned.Store(true)
		return summaryResult(), nil
	}}}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := startCompress(ctx, rig, r, nil, engine, compressing{trigger: "preflight", tokens: 5000})
	select {
	case <-entered:
	case <-time.After(watchWait):
		t.Fatal("the summary never started")
	}
	stop()
	// The watchdog waits out the grace on the agent's clock, and compress returns nothing before it passed
	clock.awaits(t, cancelGrace)
	select {
	case got := <-done:
		t.Fatalf("compress returned %v before the grace passed", got.err)
	default:
	}
	clock.advance(cancelGrace)
	got := compressReturned(t, done)
	if !errors.Is(got.err, context.Canceled) || got.out.stored {
		t.Errorf("the stopped summary returned %v, stored %v, not the stop", got.err, got.out.stored)
	}
	if returned.Load() {
		t.Fatal("the summary returned, so compress waited for it rather than for the grace")
	}
	if kinds := engine.kinds(); !slices.Equal(kinds, []string{summaryTry}) {
		t.Errorf("the tries were %v, not the one summary: a retry started after the stop", kinds)
	}
	if n := len(rig.a.slots); n != 1 {
		t.Errorf("%d slots of the pool are taken while the summary that ignored the stop runs, not its 1", n)
	}
	transcriptHeld(t, rig)
	let()
	slotsFreed(t, rig.a)
	if outcomes := engine.outcomes(); len(outcomes) != 0 {
		t.Errorf("the late result of the summary left after the grace was settled as %v", outcomes)
	}
}

// What a worker does once the watchdog gave it up reaches nothing: the headway it reports keeps no deadline alive and stamps nothing, its
// notices tell nobody, the time it says a prompt took to read moves no deadline, and its result is neither stored nor settled (upstream
// poison fence: CompressionCommitFence.cancel and _caller_attempt_is_current, agent/conversation_compression.py:302-310 and :398-420)
func TestWhatAGivenUpWorkerDoesLaterReachesNothing(t *testing.T) {
	t.Parallel()
	rig, r, _ := watchRig(t, "200ms")
	clock := clocked(rig)
	release, let := releaser(t)
	given := make(chan *contexts.Env, 1)
	engine := &watchEngine{answers: map[string]watchAnswer{summaryTry: func(_ context.Context, env *contexts.Env,
		_ *contexts.Request) (*contexts.Result, error) {
		env.Progress()
		env.Notify("early")
		given <- env
		<-release
		return summaryResult(), nil
	}}}
	var mu sync.Mutex
	progress, reading := 0, 0
	var notices []string
	env := &contexts.Env{
		Progress: func() {
			mu.Lock()
			defer mu.Unlock()
			progress++
		},
		Notify: func(text string) {
			mu.Lock()
			defer mu.Unlock()
			notices = append(notices, text)
		},
		Reading: func(time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			reading++
		},
	}
	done := startCompress(t.Context(), rig, r, env, engine, compressing{trigger: "preflight", tokens: 5000})
	// The stall limit is counted from the headway the worker told before it blocked, so it passes once the worker told it
	var worker *contexts.Env
	select {
	case worker = <-given:
	case <-time.After(watchWait):
		t.Fatal("the worker never started")
	}
	clock.passes(t, stallOf(rig, r))
	got := compressReturned(t, done)
	if got.err != nil || got.out.reason != "timeout" {
		t.Fatalf("the summary came to %q (%v), not a timeout", got.out.reason, got.err)
	}
	worker.Progress()
	worker.Notify("late")
	worker.Reading(time.Hour)
	let()
	slotsFreed(t, rig.a)
	mu.Lock()
	if progress != 1 || reading != 0 || !slices.Equal(notices, []string{"early"}) {
		t.Errorf("the turn heard %d headway, %d prompt readings and the notices %q, not only what the worker told before it was given up",
			progress, reading, notices)
	}
	mu.Unlock()
	if outcomes := engine.outcomes(); len(outcomes) != 0 {
		t.Errorf("the late result of the given-up worker was settled as %v", outcomes)
	}
	if r.sessionID() != rig.id {
		t.Errorf("the run moved onto %s after a summary that was given up", r.sessionID())
	}
	transcriptHeld(t, rig)
}

// A stall escalates to the summary built without a model on the first stall when the request is over the window the engine reports, whose
// wait is then held to one idle limit, and after an earlier stall the engine counted; with neither, or with no window known, the session goes
// on without a summary. A try that returns nothing it compressed once cut off at the deadline does not keep the escalation from running
// (owner's item 3; upstream request_exceeds_window and escalate_deterministic, agent/conversation_compression.py:1128-1170;
// test_over_window_request_commits_the_deterministic_fallback_on_the_first_stall, tests/agent/test_compression_stall_deterministic_fallback.py:286;
// test_deadline_observed_by_worker_still_runs_first_stall_fallback, :184; test_fence_level_retry_ladder_is_unchanged_without_a_prior_timeout,
// :158)
func TestTheFirstStallEscalatesOverTheWindowOrAfterAnEarlierStall(t *testing.T) {
	t.Parallel()
	cut := func(ctx context.Context, _ *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
		<-ctx.Done()
		return &contexts.Result{Messages: request.Messages}, nil
	}
	for _, c := range []struct {
		name   string
		status contexts.Status
		tokens int
		// first answers the summary, nil for one wedged until the test ends
		first  watchAnswer
		kinds  []string
		stored bool
		// The first try was left at the ceiling the over-window request holds to one idle limit, still running, and keeps the lock
		keepsLock bool
		// The first try ran past that ceiling and past the grace it then got, which is the stall limit too, rather than being given up once
		// the stall limit passed or returning within its grace
		overran bool
	}{
		{name: "over the window", status: contexts.Status{Window: 1000}, tokens: 5000,
			kinds: []string{summaryTry, deterministicTry}, stored: true, keepsLock: true, overran: true},
		{name: "over the window, cut off with nothing compressed", status: contexts.Status{Window: 1000}, tokens: 5000, first: cut,
			kinds: []string{summaryTry, deterministicTry}, stored: true},
		{name: "after an earlier stall", status: contexts.Status{Window: 1000, Stalls: 1}, tokens: 500,
			kinds: []string{summaryTry, deterministicTry}, stored: true},
		{name: "under the window with no earlier stall", status: contexts.Status{Window: 1000}, tokens: 500, kinds: []string{summaryTry}},
		{name: "no window known", status: contexts.Status{}, tokens: 5000, kinds: []string{summaryTry}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rig, r, released := watchRig(t, "200ms")
			clock := clocked(rig)
			release, let := releaser(t)
			first := c.first
			if first == nil {
				first = wedged(release)
			}
			engine := &watchEngine{status: c.status, answers: map[string]watchAnswer{summaryTry: first,
				deterministicTry: summarized("deterministic")}}
			done := startCompress(t.Context(), rig, r, nil, engine, compressing{trigger: "preflight", tokens: c.tokens})
			engine.entered(t, 1)
			if c.overran {
				clock.overruns(t, stallOf(rig, r))
			} else {
				clock.passes(t, stallOf(rig, r))
			}
			got := compressReturned(t, done)
			if got.err != nil || got.out.stored != c.stored || (!c.stored && got.out.reason != "timeout") {
				t.Errorf("the summary came to %q, stored %v (%v), not stored %v", got.out.reason, got.out.stored, got.err, c.stored)
			}
			if kinds := engine.kinds(); !slices.Equal(kinds, c.kinds) {
				t.Errorf("the tries were %v, not %v", kinds, c.kinds)
			}
			holder := lockHolder(t, rig)
			if (holder != "") != c.keepsLock {
				t.Errorf("once the summary returned the compression lock is held by %q; a worker left at the ceiling keeps it: %v", holder,
					c.keepsLock)
			}
			let()
			if c.keepsLock {
				lockReleased(t, released, holder)
			}
			slotsFreed(t, rig.a)
		})
	}
}
