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

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// lockWait bounds test waits for operations that should complete promptly under concurrency.
const lockWait = 30 * time.Second

// guardRows stores in-memory per-session state for guardStore.
type guardRows struct {
	settings map[string]any
	until    time.Time
	failure  string
	counters sessions.Counters
}

// guardStore is an in-memory thread-safe sessions.Store test double implementing all persistence methods called by compressor.
type guardStore struct {
	sessions.Store
	mu   sync.Mutex
	rows map[string]*guardRows
}

func newGuardStore() *guardStore {
	return &guardStore{rows: map[string]*guardRows{}}
}

// of returns or initializes guardRows for id. Caller must hold s.mu.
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
		return fmt.Errorf("unsupported test store counter: %v", counter)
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

// held returns a string snapshot of all session state for mutation assertions.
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

// heldOf returns a string snapshot of session id's state.
func (s *guardStore) heldOf(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := *s.of(id)
	kept.settings = maps.Clone(kept.settings)
	return fmt.Sprintf("%+v", kept)
}

// setting returns the stored model config value for id and key, if present.
func (s *guardStore) setting(id, key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.of(id).settings[key]
	return value, ok
}

// heldMeasure blocks context-window measurement until released or ctx cancels.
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

// free unblocks all waiting measure calls.
func (m *heldMeasure) free() {
	m.once.Do(func() { close(m.release) })
}

// asked waits for measure to be entered or fails the test on timeout.
func (m *heldMeasure) asked(t *testing.T) {
	t.Helper()
	select {
	case <-m.entered:
	case <-time.After(lockWait):
		t.Fatal("summary model window measurement was never called")
	}
}

// compressorSettings creates a temporary Config loaded on the default profile with values applied.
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

// newCompressor creates an unbound built-in compressor engine.
func newCompressor() contexts.Engine {
	var registry contexts.Registry
	Register(&registry)
	return registry.Kinds()[0].New()
}

// lockSummary is the canned summary returned by heldWire in concurrency tests.
const lockSummary = "The user asked twelve questions about the build and each was answered."

// lockRig binds a new compressor to session s1 on acme/big-1 with a fast-answering auxiliary wire and custom measure hook.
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

// auxOn creates an auxiliary client backed by wire on acme/fast-1.
func auxOn(settings *config.Config, wire *heldWire) *auxiliary.Client {
	wires := &transport.Registry{}
	wires.Register(wire)
	return &auxiliary.Client{Tasks: &auxiliary.Registry{}, Config: settings, Providers: &provider.Registry{}, Transports: wires,
		Main: provider.Route{Provider: "acme", Model: "fast-1", Mode: provider.ModeAnthropicMessages}}
}

// lockTranscript generates 12 long user/assistant message pairs for compression tests.
func lockTranscript() []*sessionsv1.Message {
	var messages []*sessionsv1.Message
	for i := range 12 {
		messages = append(messages, userMessage(int64(2*i+1), fmt.Sprintf("u%d", i), strings.Repeat(fmt.Sprintf("question %d ", i), 200)),
			&sessionsv1.Message{Id: int64(2*i + 2), Uid: fmt.Sprintf("a%d", i), Role: sessionsv1.Role_ROLE_ASSISTANT,
				Text: strings.Repeat(fmt.Sprintf("answer %d ", i), 200)})
	}
	return messages
}

// returnsAtOnce runs call in a goroutine and fails if it blocks past lockWait.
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
		t.Fatalf("%s blocked while measuring summary model window", what)
	}
}

// compressedBy captures the return values of an asynchronous Compress call.
type compressedBy struct {
	result *contexts.Result
	err    error
}

// compressAside invokes engine.Compress asynchronously and returns its result channel.
func compressAside(ctx context.Context, engine contexts.Engine, env *contexts.Env, request *contexts.Request) <-chan compressedBy {
	done := make(chan compressedBy, 1)
	go func() {
		result, err := engine.Compress(ctx, env, request)
		done <- compressedBy{result, err}
	}()
	return done
}

// compressionReturned waits for an asynchronous Compress call to complete.
func compressionReturned(t *testing.T, done <-chan compressedBy) compressedBy {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(lockWait):
		t.Fatal("Compress timed out")
	}
	return compressedBy{}
}

// steady strips volatile countdown seconds from status.Blocked for comparison.
func steady(status contexts.Status) contexts.Status {
	status.Blocked, _, _ = strings.Cut(status.Blocked, ":")
	return status
}

// Verify that c.mu is released during feasibility window measurement, allowing Status, Observe, Bind, and Settled to run immediately,
// and that cancelled checks do not poison future checks.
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
	returnsAtOnce(t, "Settled(Elsewhere)", func() {
		engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
	})
	if status := engine.Status(); status.Compressions != before.Compressions+1 || !status.Awaiting || status.After != 30_000 {
		t.Errorf("external compaction during window check: compressions=%d awaiting=%v after=%d",
			status.Compressions, status.Awaiting, status.After)
	}

	waiting, give := context.WithCancel(t.Context())
	returnsAtOnce(t, "cancelled Due waiting on active probe", func() {
		go give()
		engine.Due(waiting, minimumWindow)
	})
	select {
	case <-measure.entered:
		t.Error("concurrent Due started a duplicate window measurement")
	default:
	}

	stop()
	select {
	case <-due:
	case <-time.After(lockWait):
		t.Fatal("Due did not exit after context cancellation")
	}
	measure.free()
	returnsAtOnce(t, "Due after cancelled probe", func() { engine.Due(t.Context(), minimumWindow) })
	select {
	case <-measure.entered:
	default:
		t.Error("Due did not re-measure window after previous probe was cancelled")
	}
}

// Verify that a newer live Compress or End supersedes a blocked Compress, whereas an already-cancelled Compress does not.
func TestABlockedCompressionKeepsTheEngineUntilAnotherClaimsIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		claim func(t *testing.T, engine contexts.Engine, env *contexts.Env)
		// keeps indicates the blocked compression retains ownership and finishes.
		keeps bool
	}{
		{name: "newer live compression", claim: func(t *testing.T, engine contexts.Engine, env *contexts.Env) {
			result, err := engine.Compress(t.Context(), env, &contexts.Request{Messages: microTranscript(), Deterministic: true})
			if err != nil || result == nil {
				t.Fatalf("newer Compress = (%v, %v)", result, err)
			}
		}},
		{name: "session End", claim: func(_ *testing.T, engine contexts.Engine, _ *contexts.Env) { engine.End(nil) }},
		{name: "already-cancelled compression", keeps: true, claim: func(t *testing.T, engine contexts.Engine,
			env *contexts.Env) {
			ended, end := context.WithCancel(t.Context())
			end()
			if result, err := engine.Compress(ended, env, &contexts.Request{Messages: microTranscript()}); !errors.Is(err, context.Canceled) ||
				result != nil {
				t.Fatalf("cancelled Compress = (%v, %v), want (nil, context.Canceled)", result, err)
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
					t.Errorf("blocked Compress = (%v, %v), want llm_summary", got.result, got.err)
				}
				return
			}
			if !errors.Is(got.err, context.Canceled) || got.result != nil {
				t.Errorf("superseded Compress = (%v, %v), want (nil, context.Canceled)", got.result, got.err)
			}
			if after := steady(engine.Status()); !reflect.DeepEqual(after, status) {
				t.Errorf("superseded Compress changed status: %+v -> %+v", status, after)
			}
			if after := store.held(); after != held {
				t.Errorf("superseded Compress mutated store: %s -> %s", held, after)
			}
		})
	}
}

// Verify that Snapshot rollback of a cancelled compression preserves external compaction state (compressions, awaiting, pruneRearm).
func TestARestoreAfterAGivenUpCompressionKeepsWhatAnotherStored(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// stopFirst cancels the blocked Compress before calling restore.
		stopFirst bool
	}{
		{name: "while compression is still blocked"},
		{name: "after compression returned cancellation", stopFirst: true},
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
			returnsAtOnce(t, "Settled(Elsewhere)", func() {
				engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
			})
			if c.stopFirst {
				stop()
				if got := compressionReturned(t, done); !errors.Is(got.err, context.Canceled) || got.result != nil {
					t.Fatalf("cancelled Compress = (%v, %v)", got.err, got.result)
				}
			}
			returnsAtOnce(t, "Snapshot restore", restore)
			if status := engine.Status(); status.Compressions != before.Compressions+1 || !status.Awaiting || status.After != 30_000 {
				t.Errorf("restore clobbered external compaction: compressions=%d awaiting=%v after=%d",
					status.Compressions, status.Awaiting, status.After)
			}
			held.mu.Lock()
			kept := held.pruneRearm
			held.mu.Unlock()
			if kept != (contexts.Sized{}) {
				t.Errorf("restore resurrected in-memory pruneRearm=%v", kept)
			}
			if stored, ok := store.setting("s1", pruneRearmKey); ok {
				t.Errorf("restore resurrected stored pruneRearm=%v", stored)
			}
			if !c.stopFirst {
				stop()
				if got := compressionReturned(t, done); !errors.Is(got.err, context.Canceled) || got.result != nil {
					t.Errorf("cancelled Compress = (%v, %v)", got.err, got.result)
				}
			}
		})
	}
}

// stuckMeasure blocks its first call until released, ignoring ctx, and returns immediately on subsequent calls.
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

// free unblocks the first measure call.
func (m *stuckMeasure) free() {
	m.once.Do(func() { close(m.release) })
}

// asked waits for the next measure call and returns its call index.
func (m *stuckMeasure) asked(t *testing.T) int {
	t.Helper()
	select {
	case call := <-m.entered:
		return call
	case <-time.After(lockWait):
		t.Fatal("summary model window measurement was never called")
	}
	return 0
}

// Verify that when a probe's starter context is cancelled while stuck, the next caller takes over with a fresh probe
// and the late result of the abandoned probe is ignored.
func TestACheckWhoseCallerWasStoppedIsTakenOver(t *testing.T) {
	t.Parallel()
	measure := newStuckMeasure(70_000, 1_000_000)
	engine, _, _ := lockRig(t, measure.measure)
	t.Cleanup(measure.free)
	before := engine.Status().Threshold
	if before <= 70_000 {
		t.Fatalf("initial threshold %d is not above 70,000", before)
	}
	first, stop := context.WithCancel(t.Context())
	due := make(chan struct{})
	go func() {
		defer close(due)
		engine.Due(first, minimumWindow)
	}()
	if call := measure.asked(t); call != 1 {
		t.Fatalf("first probe call = %d, want 1", call)
	}
	stop()
	returnsAtOnce(t, "Due after cancelled starter", func() { engine.Due(t.Context(), minimumWindow) })
	select {
	case call := <-measure.entered:
		if call != 2 {
			t.Errorf("takeover probe call = %d, want 2", call)
		}
	default:
		t.Error("second caller did not start a fresh window probe")
	}
	measure.free()
	select {
	case <-due:
	case <-time.After(lockWait):
		t.Fatal("stuck probe goroutine did not exit after release")
	}
	if after := engine.Status().Threshold; after != before {
		t.Errorf("abandoned probe changed threshold from %d to %d", before, after)
	}
}

// Verify that Deterministic Compress skips the auxiliary feasibility check even when window measurement would hang or fail.
func TestADeterministicSummaryAsksNothingOfTheSummaryModel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		window int
		// answers releases measure immediately instead of blocking.
		answers bool
	}{
		{name: "hanging window measurement", window: 1_000_000},
		{name: "too-small auxiliary window", window: 10_000, answers: true},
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
				t.Fatalf("deterministic Compress = (%v, %v), want deterministic_fallback", got.result, got.err)
			}
			select {
			case <-measure.entered:
				t.Error("deterministic Compress invoked auxiliary window measurement")
			default:
			}
			if !c.answers {
				return
			}
			if result, err := engine.Compress(t.Context(), env, &contexts.Request{Messages: messages, Tokens: 250_000}); err == nil ||
				result != nil {
				t.Errorf("non-deterministic Compress with small aux window = (%v, %v), want error", result, err)
			}
			measure.asked(t)
		})
	}
}
