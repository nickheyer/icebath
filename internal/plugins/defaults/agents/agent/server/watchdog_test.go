package server

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// watchWait bounds blocking test channel waits so hung tests fail promptly.
const watchWait = 30 * time.Second

// watchEngine is a mock contexts.Engine recording compression attempts, passed memories, outcomes, and snapshot restores.
type watchEngine struct {
	status   contexts.Status
	answers  map[string]watchAnswer
	restored func()
	mu       sync.Mutex
	tries    []string
	memories []string
	settled  []contexts.Outcome
	restores int
	// Recreated on each Compress call to wake entered() waiters.
	came chan struct{}
}

// watchAnswer handles one mock compression call.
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
		return nil, errors.New("unexpected compression attempt kind: " + kind)
	}
	return answer(ctx, env, request)
}

// entered waits until at least n Compress calls have entered the engine.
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
			t.Fatalf("got %d attempts, want %d", tries, n)
		}
	}
}

// kinds returns recorded attempt kinds in order.
func (e *watchEngine) kinds() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.tries)
}

// remembered returns recorded request Memory values in order.
func (e *watchEngine) remembered() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.memories)
}

// outcomes returns recorded compression settlement outcomes.
func (e *watchEngine) outcomes() []contexts.Outcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.settled)
}

// putBack returns how many times Snapshot restore was called.
func (e *watchEngine) putBack() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restores
}

// tryOf classifies a compression request by summary/entry/deterministic and bypass flags.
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

// releaser returns a blocking channel and an idempotent close function registered on t.Cleanup.
func releaser(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	release := make(chan struct{})
	let := sync.OnceFunc(func() { close(release) })
	t.Cleanup(let)
	return release, let
}

// wedged blocks until release is closed, ignoring ctx, then returns a mock summary.
func wedged(release <-chan struct{}) watchAnswer {
	return func(context.Context, *contexts.Env, *contexts.Request) (*contexts.Result, error) {
		<-release
		return summaryResult(), nil
	}
}

// summarized immediately returns a mock compression result with Method set to method.
func summarized(method string) watchAnswer {
	return func(context.Context, *contexts.Env, *contexts.Request) (*contexts.Result, error) {
		result := summaryResult()
		result.Record.Method = method
		return result, nil
	}
}

// releasingStore wraps sessions.Store to notify released whenever a compression lock is freed.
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

// watchRig returns a compressRig configured with idle timeout and a lock-release notification channel.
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

// stallOf returns the configured idle stall timeout for r.
func stallOf(rig *ledgerRig, r *run) time.Duration {
	return rig.a.settings(r).GetDuration(contextsconfig.IdleTimeout)
}

// engineKinds registers test context engine definitions.
type engineKinds []contexts.Kind

func (k engineKinds) Kinds() []contexts.Kind { return k }

// withEntry registers a test context engine with a one-entry summary fallback chain and no per-request timeout.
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

// watchReturn holds the result of an asynchronous compress call.
type watchReturn struct {
	out compressed
	err error
}

// startCompress invokes Agent.compress in a goroutine and returns its result channel.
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

// compressReturned waits for startCompress to yield its result.
func compressReturned(t *testing.T, done <-chan watchReturn) watchReturn {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(watchWait):
		t.Fatal("timed out waiting for compress to return while summary was blocked")
	}
	return watchReturn{}
}

// slotsFreed waits until all compression pool slots can be acquired and released.
func slotsFreed(t *testing.T, a *Agent) {
	t.Helper()
	deadline := time.After(watchWait)
	for i := range compressionSlots {
		select {
		case a.slots <- struct{}{}:
		case <-deadline:
			t.Fatalf("%d compression slots remained busy", compressionSlots-i)
		}
	}
	for range compressionSlots {
		<-a.slots
	}
}

// lockReleased waits until holder releases the session compression lock.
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
			t.Fatalf("timed out waiting for compression lock %q release", holder)
		}
	}
}

// notReleased fails if any compression lock has been released so far.
func notReleased(t *testing.T, released <-chan string) {
	t.Helper()
	select {
	case gone := <-released:
		t.Errorf("compression lock %q was released while worker was still active", gone)
	default:
	}
}

// transcriptHeld verifies the rig's session still retains the original 6 messages from compressRig.
func transcriptHeld(t *testing.T, rig *ledgerRig) {
	t.Helper()
	held, err := rig.store.Messages(t.Context(), rig.id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 6 || held[5].GetText() != lastAnswer {
		t.Errorf("got %d messages after timed-out summary, want 6", len(held))
	}
}

// Stalled workers that ignore context cancellation are detached immediately on idle timeout so the turn proceeds uncompacted.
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
		t.Fatal("blocked worker returned before compress")
	}
	if got.err != nil || got.out.reason != "timeout" || got.out.stored {
		t.Errorf("got reason=%q, stored=%v, err=%v; want timeout", got.out.reason, got.out.stored, got.err)
	}
	if kinds := engine.kinds(); !slices.Equal(kinds, []string{summaryTry}) {
		t.Errorf("got attempts %v, want [%s]", kinds, summaryTry)
	}
	transcriptHeld(t, rig)
	let()
	slotsFreed(t, rig.a)
	if outcomes := engine.outcomes(); len(outcomes) != 0 {
		t.Errorf("late stalled worker settled unexpectedly: %v", outcomes)
	}
}

// After a stall, compression retries on the summary fallback entry and then (after a prior stall) deterministic fallback,
// bypassing failure cooldowns on both retries and persisting the first successful result.
func TestAStalledSummaryIsRetriedOnTheFallbackEntryThenWithoutAModel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		entry func(release <-chan struct{}) watchAnswer
		kinds []string
		// Orphaned workers still running after compress returns (each holding one pool slot).
		orphans int
		// Stalled attempts abandoned after idle timeout.
		stalls int
	}{
		{name: "fallback entry recovers", entry: func(<-chan struct{}) watchAnswer { return summarized("summary") },
			kinds: []string{summaryTry, entryTry}, orphans: 1, stalls: 1},
		{name: "fallback entry stalls", entry: wedged, kinds: []string{summaryTry, entryTry, deterministicTry}, orphans: 2, stalls: 2},
		{name: "fallback entry compressed nothing", entry: func(<-chan struct{}) watchAnswer { return summarized("none") },
			kinds: []string{summaryTry, entryTry, deterministicTry}, orphans: 1, stalls: 1},
		{name: "fallback entry failed", entry: func(<-chan struct{}) watchAnswer {
			return func(context.Context, *contexts.Env, *contexts.Request) (*contexts.Result, error) {
				return nil, errors.New("fallback model failed")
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
				t.Errorf("got reason=%q, err=%v; want stored=true", got.out.reason, got.err)
			}
			if kinds := engine.kinds(); !slices.Equal(kinds, c.kinds) {
				t.Errorf("got attempts %v, want %v", kinds, c.kinds)
			}
			if n := len(rig.a.slots); n != c.orphans {
				t.Errorf("got %d busy pool slots, want %d orphan slots", n, c.orphans)
			}
			let()
			slotsFreed(t, rig.a)
		})
	}
}

// Context cancellation terminates the retry ladder cleanly without launching subsequent retries.
func TestNoRetryStartsAfterAStop(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		idle string
		// rig configures the engine and cancellation trigger.
		rig   func(engine *watchEngine, stop context.CancelFunc, entered chan<- string)
		waits bool
		kinds []string
		// Number of stalls simulated before cancellation.
		stalls int
	}{
		{name: "during summary", idle: "1m", waits: true, rig: func(engine *watchEngine, _ context.CancelFunc, entered chan<- string) {
			engine.answers[summaryTry] = func(ctx context.Context, _ *contexts.Env, _ *contexts.Request) (*contexts.Result, error) {
				entered <- summaryTry
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, kinds: []string{summaryTry}},
		{name: "between stall and retry", idle: "200ms", rig: func(engine *watchEngine, stop context.CancelFunc, _ chan<- string) {
			engine.restored = stop
		}, kinds: []string{summaryTry}, stalls: 1},
		{name: "during fallback entry", idle: "200ms", waits: true, rig: func(engine *watchEngine, _ context.CancelFunc, entered chan<- string) {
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
					t.Fatal("timed out waiting for target attempt to start")
				}
				stop()
			}
			got := compressReturned(t, done)
			if !errors.Is(got.err, context.Canceled) || got.out.stored {
				t.Errorf("got err=%v, stored=%v; want context.Canceled", got.err, got.out.stored)
			}
			if kinds := engine.kinds(); !slices.Equal(kinds, c.kinds) {
				t.Errorf("got attempts %v, want %v (retry started after cancellation)", kinds, c.kinds)
			}
			transcriptHeld(t, rig)
			let()
			slotsFreed(t, rig.a)
		})
	}
}

// Detached workers retain their pool slot until returning, and at ceiling overrun also retain the session compression lock
// until exit so no overlapping compaction starts, and restoring snapshots once in both cases.
func TestAGivenUpWorkerKeepsItsSlotAndAtTheCeilingTheLockUntilItReturns(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		ask  compressing
		// Whether the detached worker retains the session compression lock after compress returns.
		keepsLock bool
		overran   bool
	}{
		{name: "abandoned on idle", ask: compressing{trigger: "preflight", tokens: 5000}},
		{name: "abandoned at ceiling", ask: compressing{trigger: "cleanup", beside: true, idle: time.Minute, ceiling: 50 * time.Millisecond},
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
			// Advance either the ceiling timeout or the idle stall timeout.
			if c.overran {
				clock.overruns(t, c.ask.ceiling)
			} else {
				clock.passes(t, stallOf(rig, r))
			}
			got := compressReturned(t, done)
			if got.err != nil || got.out.reason != "timeout" || got.out.overran != c.overran {
				t.Fatalf("got reason=%q, overran=%v, err=%v; want timeout with overran=%v", got.out.reason, got.out.overran, got.err,
					c.overran)
			}
			if n := engine.putBack(); n != 1 {
				t.Errorf("got %d snapshot restores, want 1", n)
			}
			if n := len(rig.a.slots); n != 1 {
				t.Errorf("got %d busy pool slots, want 1", n)
			}
			holder := lockHolder(t, rig)
			if (holder != "") != c.keepsLock {
				t.Errorf("lock holder=%q; want held=%v", holder, c.keepsLock)
			}
			if c.keepsLock {
				notReleased(t, released)
			}
			let()
			if c.keepsLock {
				// Worker frees its pool slot before releasing the lock.
				lockReleased(t, released, holder)
				if n := len(rig.a.slots); n != 0 {
					t.Errorf("%d pool slots remained busy after worker exit", n)
				}
				if after := lockHolder(t, rig); after != "" {
					t.Errorf("lock still held by %q after worker exit", after)
				}
			}
			slotsFreed(t, rig.a)
			if outcomes := engine.outcomes(); len(outcomes) != 0 {
				t.Errorf("late detached worker settled unexpectedly: %v", outcomes)
			}
			transcriptHeld(t, rig)
		})
	}
}

// If a ceiling-abandoned worker hangs permanently, closing the agent releases its compression lock cleanly.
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
		t.Fatalf("got reason=%q, overran=%v, err=%v; want ceiling timeout", got.out.reason, got.out.overran, got.err)
	}
	holder := lockHolder(t, rig)
	if holder == "" {
		t.Fatal("expected compression lock to remain held while detached worker runs")
	}
	notReleased(t, released)
	rig.shut()
	lockReleased(t, released, holder)
	if after := lockHolder(t, rig); after != "" {
		t.Errorf("lock still held by %q after agent close", after)
	}
}

// While the agent keeps running, a ceiling-abandoned worker that never returns holds the compression lock for one lock TTL
// before releasing it, while still occupying its pool slot until return.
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
		t.Fatalf("got reason=%q, overran=%v, err=%v; want ceiling timeout", got.out.reason, got.out.overran, got.err)
	}
	holder := lockHolder(t, rig)
	if holder == "" {
		t.Fatal("expected compression lock to remain held while detached worker runs")
	}
	// Verify lock stays held until CompressionLockTTL elapses on the mock clock.
	clock.awaits(t, authority.CompressionLockTTL)
	notReleased(t, released)
	clock.advance(authority.CompressionLockTTL)
	lockReleased(t, released, holder)
	if after := lockHolder(t, rig); after != "" {
		t.Errorf("lock still held by %q after TTL expiration", after)
	}
	if returned.Load() {
		t.Fatal("worker returned unexpectedly, though the lock should have been released via TTL")
	}
	if n := len(rig.a.slots); n != 1 {
		t.Errorf("got %d busy pool slots, want 1", n)
	}
}

// Cancelling compress while an uncooperative summary runs waits up to cancelGrace before returning context.Canceled and detaching the worker.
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
		t.Fatal("summary never started")
	}
	stop()
	// Wait out cancelGrace on the mock clock before expecting compress to return.
	clock.awaits(t, cancelGrace)
	select {
	case got := <-done:
		t.Fatalf("compress returned %v before cancelGrace elapsed", got.err)
	default:
	}
	clock.advance(cancelGrace)
	got := compressReturned(t, done)
	if !errors.Is(got.err, context.Canceled) || got.out.stored {
		t.Errorf("got err=%v, stored=%v; want context.Canceled", got.err, got.out.stored)
	}
	if returned.Load() {
		t.Fatal("summary worker returned before cancelGrace elapsed")
	}
	if kinds := engine.kinds(); !slices.Equal(kinds, []string{summaryTry}) {
		t.Errorf("got attempts %v, want [%s]", kinds, summaryTry)
	}
	if n := len(rig.a.slots); n != 1 {
		t.Errorf("got %d busy pool slots, want 1", n)
	}
	transcriptHeld(t, rig)
	let()
	slotsFreed(t, rig.a)
	if outcomes := engine.outcomes(); len(outcomes) != 0 {
		t.Errorf("late summary result settled unexpectedly: %v", outcomes)
	}
}

// Poison-fenced detached workers cannot deliver late Progress, Notify, Reading calls, store mutations, or outcomes after timeout.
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
	// Stall limit starts counting from the worker's initial Progress heartbeat.
	var worker *contexts.Env
	select {
	case worker = <-given:
	case <-time.After(watchWait):
		t.Fatal("worker never started")
	}
	clock.passes(t, stallOf(rig, r))
	got := compressReturned(t, done)
	if got.err != nil || got.out.reason != "timeout" {
		t.Fatalf("got reason=%q, err=%v; want timeout", got.out.reason, got.err)
	}
	worker.Progress()
	worker.Notify("late")
	worker.Reading(time.Hour)
	let()
	slotsFreed(t, rig.a)
	mu.Lock()
	if progress != 1 || reading != 0 || !slices.Equal(notices, []string{"early"}) {
		t.Errorf("got progress=%d, reading=%d, notices=%q; want 1, 0, [early]",
			progress, reading, notices)
	}
	mu.Unlock()
	if outcomes := engine.outcomes(); len(outcomes) != 0 {
		t.Errorf("late detached worker settled unexpectedly: %v", outcomes)
	}
	if r.sessionID() != rig.id {
		t.Errorf("run moved to %s after abandoned summary", r.sessionID())
	}
	transcriptHeld(t, rig)
}

// First stalls escalate directly to deterministic fallback when tokens exceed the engine window or after a prior stall,
// holding over-window ceilings to one idle timeout and still escalating even if the timed-out worker returns uncompacted messages.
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
		// Optional override for first summary attempt (nil uses wedged).
		first  watchAnswer
		kinds  []string
		stored bool
		// Whether the over-window first worker stays active past the ceiling holding the compression lock.
		keepsLock bool
		// Whether the clock advances past both the single-idle ceiling and cancelGrace.
		overran bool
	}{
		{name: "over window", status: contexts.Status{Window: 1000}, tokens: 5000,
			kinds: []string{summaryTry, deterministicTry}, stored: true, keepsLock: true, overran: true},
		{name: "over window, cut off uncompacted", status: contexts.Status{Window: 1000}, tokens: 5000, first: cut,
			kinds: []string{summaryTry, deterministicTry}, stored: true},
		{name: "after prior stall", status: contexts.Status{Window: 1000, Stalls: 1}, tokens: 500,
			kinds: []string{summaryTry, deterministicTry}, stored: true},
		{name: "under window without prior stall", status: contexts.Status{Window: 1000}, tokens: 500, kinds: []string{summaryTry}},
		{name: "unknown window", status: contexts.Status{}, tokens: 5000, kinds: []string{summaryTry}},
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
				t.Errorf("got reason=%q, stored=%v, err=%v; want stored=%v", got.out.reason, got.out.stored, got.err, c.stored)
			}
			if kinds := engine.kinds(); !slices.Equal(kinds, c.kinds) {
				t.Errorf("got attempts %v, want %v", kinds, c.kinds)
			}
			holder := lockHolder(t, rig)
			if (holder != "") != c.keepsLock {
				t.Errorf("lock holder=%q; want ceiling worker held=%v", holder,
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
