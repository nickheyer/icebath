package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// lockWait is how long a test waits for what must happen at once before it fails. It only fails a test, it never paces one
const lockWait = 30 * time.Second

// guardRows is what the test's store keeps of one session: its model settings, its failure cooldown and its counters with the recovery
// deadline
type guardRows struct {
	settings map[string]any
	until    time.Time
	failure  string
	counters sessions.Counters
}

// guardStore is a session store of the test's own that keeps, for each session apart, what the compressor stores of it, in memory and safe
// for the engine's callers on goroutines of their own. It writes out every method of the store the compressor calls (PatchAtTip,
// ConfigValue, RecordCooldown, ClearCooldown, ActiveCooldown, CooldownSnapshot, RestoreCooldown, Counters, SetCounter, Overloaded and
// SetRecovery), each as the store's contract states it
type guardStore struct {
	sessions.Store
	mu   sync.Mutex
	rows map[string]*guardRows
}

func newGuardStore() *guardStore {
	return &guardStore{rows: map[string]*guardRows{}}
}

// of returns the rows of the session, made the first time. Called with the lock held
func (s *guardStore) of(id string) *guardRows {
	rows, ok := s.rows[id]
	if !ok {
		rows = &guardRows{settings: map[string]any{}}
		s.rows[id] = rows
	}
	return rows
}

func (s *guardStore) PatchAtTip(_ context.Context, id string, patch map[string]any) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.of(id)
	for key, value := range patch {
		if value == nil {
			delete(rows.settings, key)
			continue
		}
		rows.settings[key] = value
	}
	return id, nil
}

func (s *guardStore) ConfigValue(_ context.Context, id, key string) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.of(id).settings[key]
	if !ok {
		return nil, nil
	}
	return json.Marshal(value)
}

func (s *guardStore) RecordCooldown(_ context.Context, id string, until time.Time, failure string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.of(id)
	if until.After(rows.until) {
		rows.until = until
	}
	rows.failure = failure
}

func (s *guardStore) ClearCooldown(_ context.Context, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.of(id)
	rows.until, rows.failure = time.Time{}, ""
}

func (s *guardStore) ActiveCooldown(_ context.Context, id string, at time.Time) (time.Time, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.of(id)
	if !rows.until.After(at) {
		return time.Time{}, "", nil
	}
	return rows.until, rows.failure, nil
}

func (s *guardStore) CooldownSnapshot(_ context.Context, id string) (sessions.CooldownSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.of(id)
	return sessions.CooldownSnapshot{Present: true, Until: rows.until, Error: rows.failure}, nil
}

func (s *guardStore) RestoreCooldown(_ context.Context, id string, snapshot sessions.CooldownSnapshot) error {
	if err := snapshot.Check(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.of(id)
	rows.until, rows.failure = snapshot.Until, snapshot.Error
	return nil
}

func (s *guardStore) Counters(_ context.Context, id string) (sessions.Counters, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.of(id).counters, nil
}

func (s *guardStore) SetCounter(_ context.Context, id string, counter sessions.Counter, value int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.of(id)
	switch counter {
	case sessions.CounterFallback:
		rows.counters.Fallback = max(value, 0)
	case sessions.CounterIneffective:
		rows.counters.Ineffective = max(value, 0)
	case sessions.CounterOverload:
		rows.counters.Overload = max(value, 0)
	default:
		return fmt.Errorf("the test's store keeps no counter %v", counter)
	}
	return nil
}

func (s *guardStore) Overloaded(_ context.Context, id string) (int, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.of(id)
	rows.counters.Overload++
	return rows.counters.Overload, true, nil
}

func (s *guardStore) SetRecovery(_ context.Context, id string, deadline time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.of(id).counters.Recovery = deadline
	return nil
}

// held returns what the store keeps of every session, as text, to tell whether anything was written
func (s *guardStore) held() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]guardRows{}
	for id, rows := range s.rows {
		kept := *rows
		kept.settings = maps.Clone(rows.settings)
		out[id] = kept
	}
	return fmt.Sprintf("%+v", out)
}

// heldOf returns what the store keeps of the session, as text
func (s *guardStore) heldOf(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := *s.of(id)
	kept.settings = maps.Clone(kept.settings)
	return fmt.Sprintf("%+v", kept)
}

// setting returns the value the store keeps under the key of the session's model settings, and whether it keeps one
func (s *guardStore) setting(id, key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.of(id).settings[key]
	return value, ok
}

// heldMeasure is a measure of a model's window that tells entered each time it is asked, and answers window once it is freed, 0 when the
// caller's context ends first
type heldMeasure struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	window  int
}

func newHeldMeasure(window int) *heldMeasure {
	return &heldMeasure{entered: make(chan struct{}, 8), release: make(chan struct{}), window: window}
}

func (m *heldMeasure) measure(ctx context.Context, _ provider.Route) int {
	m.entered <- struct{}{}
	select {
	case <-m.release:
		return m.window
	case <-ctx.Done():
		return 0
	}
}

// free lets every measure answer, once
func (m *heldMeasure) free() {
	m.once.Do(func() { close(m.release) })
}

// asked waits until the measure is asked, failing the test when it is not
func (m *heldMeasure) asked(t *testing.T) {
	t.Helper()
	select {
	case <-m.entered:
	case <-time.After(lockWait):
		t.Fatal("the window of the summarising model was never measured")
	}
}

// compressorSettings returns the settings of the profile default in a folder of the test's own, the compressor's settings declared and the
// values given set
func compressorSettings(t *testing.T, values map[string]any) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	contextsconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	for key, value := range values {
		if err := settings.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	return settings
}

// newCompressor returns the built-in compressor as its kind makes it
func newCompressor() contexts.Engine {
	var registry contexts.Registry
	Register(&registry)
	return registry.Kinds()[0].New()
}

// lockSummary is what the summarising model of the lock rig answers every summary with
const lockSummary = "The user asked twelve questions about the build and each was answered."

// lockRig returns the built-in compressor as its kind makes it, bound to the session s1 of a store of the test's own on acme/big-1 with a
// 200,000-token window, whose summarising model is acme/fast-1, a model of its own whose window measure answers and which answers every
// summary at once
func lockRig(t *testing.T, measure func(ctx context.Context, route provider.Route) int) (contexts.Engine, *contexts.Env, *guardStore) {
	t.Helper()
	settings := compressorSettings(t, nil)
	engine := newCompressor()
	store := newGuardStore()
	wire := newHeldWire(lockSummary)
	wire.free()
	env := &contexts.Env{Config: settings, Session: "s1", Store: store, Aux: auxOn(settings, wire), Route: provider.Route{Provider: "acme",
		Model: "big-1"}, Window: 200_000, Measure: measure}
	engine.Bind(env)
	return engine, env, store
}

// auxOn returns the helper models of a session of the settings, whose summarising model acme/fast-1 answers on the wire
func auxOn(settings *config.Config, wire *heldWire) *auxiliary.Client {
	wires := &transport.Registry{}
	wires.Register(wire)
	return &auxiliary.Client{Tasks: &auxiliary.Registry{}, Config: settings, Providers: &provider.Registry{}, Transports: wires,
		Main: provider.Route{Provider: "acme", Model: "fast-1", Mode: provider.ModeAnthropicMessages}}
}

// lockTranscript returns twelve exchanges of a user's question and a long reply, which hold a middle to summarize
func lockTranscript() []*sessionsv1.Message {
	var messages []*sessionsv1.Message
	for i := range 12 {
		messages = append(messages, userMessage(int64(2*i+1), fmt.Sprintf("u%d", i), strings.Repeat(fmt.Sprintf("question %d ", i), 200)),
			&sessionsv1.Message{Id: int64(2*i + 2), Uid: fmt.Sprintf("a%d", i), Role: sessionsv1.Role_ROLE_ASSISTANT,
				Text: strings.Repeat(fmt.Sprintf("answer %d ", i), 200)})
	}
	return messages
}

// returnsAtOnce runs the call on a goroutine of its own and fails the test when it does not return
func returnsAtOnce(t *testing.T, what string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	select {
	case <-done:
	case <-time.After(lockWait):
		t.Fatalf("%s did not return while the summarising model's window was measured", what)
	}
}

// compressedBy is what one Compress returned
type compressedBy struct {
	result *contexts.Result
	err    error
}

// compressAside runs Compress on a goroutine of its own and returns what it returns once it does
func compressAside(ctx context.Context, engine contexts.Engine, env *contexts.Env, request *contexts.Request) <-chan compressedBy {
	done := make(chan compressedBy, 1)
	go func() {
		result, err := engine.Compress(ctx, env, request)
		done <- compressedBy{result, err}
	}()
	return done
}

// compressionReturned waits for a Compress to return, failing the test when it does not
func compressionReturned(t *testing.T, done <-chan compressedBy) compressedBy {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(lockWait):
		t.Fatal("the compression did not return")
	}
	return compressedBy{}
}

// steady returns the status without the seconds a hold-off has left, which run down on their own
func steady(status contexts.Status) contexts.Status {
	status.Blocked, _, _ = strings.Cut(status.Blocked, ":")
	return status
}

// While a check of the summarising model's window waits on the network, the engine's lock is free: the status, the provider's count, a new
// binding and a compaction another engine stored are each taken at once, the compaction counted. A caller that finds the check running
// waits for it only as long as its own context lasts, and the caller of the check returns once its context ends, a check it stopped being
// no verdict, so the next check asks again (owner's item 2; upstream compress keeps no lock across the summary call and judges each write
// by _caller_attempt_is_current, agent/conversation_compression.py:302-310)
func TestTheEngineAnswersWhileTheSummaryModelsWindowIsMeasured(t *testing.T) {
	t.Parallel()
	measure := newHeldMeasure(1_000_000)
	engine, env, _ := lockRig(t, measure.measure)
	t.Cleanup(measure.free)
	before := engine.Status()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	due := make(chan struct{})
	go func() {
		defer close(due)
		engine.Due(ctx, minimumWindow)
	}()
	measure.asked(t)

	returnsAtOnce(t, "Status", func() { engine.Status() })
	returnsAtOnce(t, "Observe", func() { engine.Observe(&provider.Usage{Input: 20_000, Output: 500}) })
	returnsAtOnce(t, "Bind", func() { engine.Bind(env) })
	returnsAtOnce(t, "Settled for a compaction stored elsewhere", func() {
		engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
	})
	if status := engine.Status(); status.Compressions != before.Compressions+1 || !status.Awaiting || status.After != 30_000 {
		t.Errorf("a compaction stored elsewhere while the window was measured left %d compressions, awaiting %v, %d tokens after",
			status.Compressions, status.Awaiting, status.After)
	}

	waiting, give := context.WithCancel(t.Context())
	returnsAtOnce(t, "Due behind the running check, its context ended", func() {
		go give()
		engine.Due(waiting, minimumWindow)
	})
	select {
	case <-measure.entered:
		t.Error("a caller that found the check running measured the window again")
	default:
	}

	stop()
	select {
	case <-due:
	case <-time.After(lockWait):
		t.Fatal("Due did not return once its context ended")
	}
	measure.free()
	returnsAtOnce(t, "Due after a stopped check", func() { engine.Due(t.Context(), minimumWindow) })
	select {
	case <-measure.entered:
	default:
		t.Error("the check after one its caller stopped did not measure the window again")
	}
}

// A compression waiting on the network keeps the engine until another attempt claims it. A later live compression or the end of the
// session claims it: the blocked one then returns a cancellation and no result, and the engine's status and the store stay as the claim
// left them. A later compression whose context already ended claims nothing: it returns its own stop at once, and the blocked one, once
// the network answers, still comes to the summary it was made for (owner's item 2; upstream _caller_attempt_is_current,
// agent/conversation_compression.py:302-310, a superseded attempt never writes; RV4 fault 6: a try whose context already ended never takes
// the engine from the try after it)
func TestABlockedCompressionKeepsTheEngineUntilAnotherClaimsIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		claim func(t *testing.T, engine contexts.Engine, env *contexts.Env)
		// The blocked compression keeps the engine and comes to its summary
		keeps bool
	}{
		{name: "a later live compression", claim: func(t *testing.T, engine contexts.Engine, env *contexts.Env) {
			result, err := engine.Compress(t.Context(), env, &contexts.Request{Messages: microTranscript(), Deterministic: true})
			if err != nil || result == nil {
				t.Fatalf("the later compression came to %v (%v)", result, err)
			}
		}},
		{name: "the end of the session", claim: func(_ *testing.T, engine contexts.Engine, _ *contexts.Env) { engine.End(nil) }},
		{name: "a later compression whose context already ended", keeps: true, claim: func(t *testing.T, engine contexts.Engine,
			env *contexts.Env) {
			ended, end := context.WithCancel(t.Context())
			end()
			if result, err := engine.Compress(ended, env, &contexts.Request{Messages: microTranscript()}); !errors.Is(err, context.Canceled) ||
				result != nil {
				t.Fatalf("a compression whose context ended came to %v (%v), not its stop", result, err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			measure := newHeldMeasure(1_000_000)
			engine, env, store := lockRig(t, measure.measure)
			t.Cleanup(measure.free)
			done := compressAside(t.Context(), engine, env, &contexts.Request{Messages: microTranscript(), Tokens: 150_000})
			measure.asked(t)
			c.claim(t, engine, env)
			status, held := steady(engine.Status()), store.held()
			measure.free()
			got := compressionReturned(t, done)
			if c.keeps {
				if got.err != nil || got.result == nil || got.result.Record.Method != "llm_summary" {
					t.Errorf("the compression a stopped try left the engine to came to %v (%v), not its summary", got.result, got.err)
				}
				return
			}
			if !errors.Is(got.err, context.Canceled) || got.result != nil {
				t.Errorf("the compression another attempt took the engine from returned %v with %v, not a cancellation and no result", got.err,
					got.result)
			}
			if after := steady(engine.Status()); !reflect.DeepEqual(after, status) {
				t.Errorf("the compression another attempt took the engine from changed its status from %+v to %+v", status, after)
			}
			if after := store.held(); after != held {
				t.Errorf("the compression another attempt took the engine from wrote %s over %s", after, held)
			}
		})
	}
}

// The put-back of a compression given up returns whether the compression is still blocked on the network or returned its stop, and keeps
// what a compaction another engine stored meanwhile set: the count of compactions, the provider's count awaited, and the trim runway it
// cleared, which comes back neither in memory nor in the store (owner's item 2: the rollback no longer waits for a lock the unwinding
// compression holds; upstream _caller_attempt_is_current and the snapshot restore of a cancelled attempt,
// agent/conversation_compression.py:302-310; RV4 fault 8: the restore no longer stores the runway)
func TestARestoreAfterAGivenUpCompressionKeepsWhatAnotherStored(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// The compression returned its stop before the put-back
		stopFirst bool
	}{
		{name: "while the compression is still blocked"},
		{name: "after the compression returned its stop", stopFirst: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			measure := newHeldMeasure(1_000_000)
			engine, env, store := lockRig(t, measure.measure)
			t.Cleanup(measure.free)
			held := engine.(*compressor)
			runway := contexts.Sized{Tokens: 90_000, Image: provider.ImageTokens}
			if _, err := store.PatchAtTip(t.Context(), "s1", map[string]any{pruneRearmKey: runway}); err != nil {
				t.Fatal(err)
			}
			held.mu.Lock()
			held.pruneRearm = runway
			held.mu.Unlock()
			before := engine.Status()
			restore := engine.(contexts.Snapshotter).Snapshot()
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			done := compressAside(ctx, engine, env, &contexts.Request{Messages: lockTranscript(), Tokens: 150_000})
			measure.asked(t)
			returnsAtOnce(t, "Settled for a compaction stored elsewhere", func() {
				engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
			})
			if c.stopFirst {
				stop()
				if got := compressionReturned(t, done); !errors.Is(got.err, context.Canceled) || got.result != nil {
					t.Fatalf("the stopped compression returned %v with %v", got.err, got.result)
				}
			}
			returnsAtOnce(t, "The put-back of the compression", restore)
			if status := engine.Status(); status.Compressions != before.Compressions+1 || !status.Awaiting || status.After != 30_000 {
				t.Errorf("the put-back undid the compaction stored elsewhere: %d compressions, awaiting %v, %d tokens after",
					status.Compressions, status.Awaiting, status.After)
			}
			held.mu.Lock()
			kept := held.pruneRearm
			held.mu.Unlock()
			if kept != (contexts.Sized{}) {
				t.Errorf("the put-back brought back the runway %v the compaction stored elsewhere cleared", kept)
			}
			if stored, ok := store.setting("s1", pruneRearmKey); ok {
				t.Errorf("the put-back stored the runway %v the compaction stored elsewhere cleared", stored)
			}
			if !c.stopFirst {
				stop()
				if got := compressionReturned(t, done); !errors.Is(got.err, context.Canceled) || got.result != nil {
					t.Errorf("the stopped compression returned %v with %v", got.err, got.result)
				}
			}
		})
	}
}

// stuckMeasure is a measure of a model's window whose first ask ignores its caller's context and holds until it is freed, then answers
// late, and whose every later ask answers window at once. entered is told the number of each ask
type stuckMeasure struct {
	entered      chan int
	release      chan struct{}
	once         sync.Once
	late, window int
	mu           sync.Mutex
	calls        int
}

func newStuckMeasure(late, window int) *stuckMeasure {
	return &stuckMeasure{entered: make(chan int, 8), release: make(chan struct{}), late: late, window: window}
}

func (m *stuckMeasure) measure(context.Context, provider.Route) int {
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.mu.Unlock()
	m.entered <- call
	if call > 1 {
		return m.window
	}
	<-m.release
	return m.late
}

// free lets the first ask answer, once
func (m *stuckMeasure) free() {
	m.once.Do(func() { close(m.release) })
}

// asked waits for the next ask and returns its number, failing the test when none comes
func (m *stuckMeasure) asked(t *testing.T) int {
	t.Helper()
	select {
	case call := <-m.entered:
		return call
	case <-time.After(lockWait):
		t.Fatal("the window of the summarising model was never measured")
	}
	return 0
}

// A check of the summarising model's window whose caller was stopped, such as a try the watchdog gave up, while the network never answers
// it, holds nobody up: the next caller takes the check over and runs one of its own at once, and the stuck check, once it answers, takes no
// effect, so its late window never lowers the trigger (RV4 fault 4: the starter's end is recorded and a waiter that sees it takes the check
// over; upstream gives up a check with the worker that ran it, agent/conversation_compression.py:646-665)
func TestACheckWhoseCallerWasStoppedIsTakenOver(t *testing.T) {
	t.Parallel()
	measure := newStuckMeasure(70_000, 1_000_000)
	engine, _, _ := lockRig(t, measure.measure)
	t.Cleanup(measure.free)
	before := engine.Status().Threshold
	if before <= 70_000 {
		t.Fatalf("the trigger stands at %d, which a window of 70,000 would not lower", before)
	}
	first, stop := context.WithCancel(t.Context())
	due := make(chan struct{})
	go func() {
		defer close(due)
		engine.Due(first, minimumWindow)
	}()
	if call := measure.asked(t); call != 1 {
		t.Fatalf("the first check was ask %d", call)
	}
	stop()
	returnsAtOnce(t, "Due behind a check whose caller was stopped", func() { engine.Due(t.Context(), minimumWindow) })
	select {
	case call := <-measure.entered:
		if call != 2 {
			t.Errorf("the check taken over was ask %d, not the second", call)
		}
	default:
		t.Error("the caller behind a check whose caller was stopped did not run a check of its own")
	}
	measure.free()
	select {
	case <-due:
	case <-time.After(lockWait):
		t.Fatal("the stuck check never returned once it answered")
	}
	if after := engine.Status().Threshold; after != before {
		t.Errorf("the check taken over moved the trigger from %d to %d once it answered late", before, after)
	}
}

// A summary built without a model asks nothing of the summarising model: it neither waits on the check of its route and window nor is
// refused by it, so the last resort of a request over the window still runs when that model's window can't take the request or its check
// never answers; a summary that does ask the model is refused by the same check (RV4 fault 5: a Deterministic request skips the feasibility
// check; owner's item 3, the over-window first stall commits the deterministic summary; upstream escalate_deterministic,
// agent/conversation_compression.py:1128-1170)
func TestADeterministicSummaryAsksNothingOfTheSummaryModel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		window int
		// The check answers at once, rather than never
		answers bool
	}{
		{name: "a check that never answers", window: 1_000_000},
		{name: "a check that refuses the summary model", window: 10_000, answers: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			measure := newHeldMeasure(c.window)
			if c.answers {
				measure.free()
			}
			engine, env, _ := lockRig(t, measure.measure)
			t.Cleanup(measure.free)
			messages := microTranscript()
			got := compressionReturned(t, compressAside(t.Context(), engine, env, &contexts.Request{Messages: messages, Tokens: 250_000,
				Deterministic: true, Bypass: true}))
			if got.err != nil || got.result == nil || got.result.Record.Method != "deterministic_fallback" ||
				len(got.result.Messages) >= len(messages) {
				t.Fatalf("the summary built without a model came to %v (%v), not a stand-in summary", got.result, got.err)
			}
			select {
			case <-measure.entered:
				t.Error("the summary built without a model asked for the summarising model's window")
			default:
			}
			if !c.answers {
				return
			}
			if result, err := engine.Compress(t.Context(), env, &contexts.Request{Messages: messages, Tokens: 250_000}); err == nil ||
				result != nil {
				t.Errorf("a summary on a model whose window is too small came to %v (%v), not refused", result, err)
			}
			measure.asked(t)
		})
	}
}
