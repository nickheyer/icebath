package memory

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// recorder is a mock memory Service that logs all lifecycle calls in order.
type recorder struct {
	mu    sync.Mutex
	calls []string
	// hold blocks Recall when non-nil to simulate slow/timed-out service calls.
	hold chan struct{}
}

func (r *recorder) note(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fmt.Sprintf(format, args...))
}

func (r *recorder) heard() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func (r *recorder) Started(_ context.Context, session string, turn Turn) error {
	r.note("started %s %d %s by %s", session, turn.Number, turn.Message, turn.Author.ID)
	return nil
}

func (r *recorder) Recall(_ context.Context, session string, ask Ask) (string, error) {
	if r.hold != nil {
		<-r.hold
	}
	r.note("recall %s %s | %s", session, ask.Message, ask.Query)
	return "the user deploys on Fridays", nil
}

func (r *recorder) Sync(_ context.Context, session string, turn Exchange) error {
	r.note("sync %s %s -> %s", session, turn.User, turn.Assistant)
	return nil
}

func (r *recorder) Queue(_ context.Context, session string, ask Ask) error {
	r.note("queue %s %s", session, ask.Query)
	return nil
}

func (r *recorder) Checkpoint(_ context.Context, session string, folding []Exchange, required bool) (string, error) {
	r.note("checkpoint %s %d exchanges, first %s, required %t", session, len(folding), folding[0].User, required)
	return "kept: deploys on Fridays", nil
}

func (r *recorder) Compacted(_ context.Context, session string, conversation []Exchange) error {
	r.note("compacted %s %d", session, len(conversation))
	return nil
}

func (r *recorder) Delegated(_ context.Context, session string, delegation Delegation) error {
	r.note("delegated %s %s -> %s by %s", session, delegation.Task, delegation.Result, delegation.Child)
	return nil
}

func (r *recorder) Ended(_ context.Context, session string, conversation []Exchange) error {
	r.note("ended %s %d", session, len(conversation))
	return nil
}

func (r *recorder) Wrote(_ context.Context, session string, write Write) error {
	r.note("wrote %s %s %s", session, write.Action, write.Content)
	return nil
}

func (r *recorder) Close() error {
	r.note("close")
	return nil
}

// recording registers recorder as a memory Kind with configurable checkpoint support.
type recording struct {
	service *recorder
	durable bool
}

func (r recording) Kinds() []Kind {
	return []Kind{{Name: "recorder", Title: "Recorder", Checkpoints: r.durable,
		Open: func(*config.Config) (Service, error) { return r.service, nil }}}
}

// house creates an isolated Memory and profile config configured to use the recorder service.
func house(t *testing.T, service *recorder, durable bool) (*Memory, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	m := New(cfg, nil, nil)
	m.Register(recording{service: service, durable: durable})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	own := cfg.In("default")
	if err := own.Set(memoryconfig.Service, "recorder"); err != nil {
		t.Fatal(err)
	}
	return m, own
}

// folded returns sample messages representing a conversation segment about to be compacted.
func folded() []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "Where do we deploy?"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: ""},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "To the cluster, on Fridays."},
		{Role: sessionsv1.Role_ROLE_USER, Text: "And the database?"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Postgres."},
	}
}

// TestEveryMomentInOrder verifies the full sequence of session lifecycle calls and secret redaction.
func TestEveryMomentInOrder(t *testing.T) {
	service := &recorder{}
	m, cfg := house(t, service, true)
	var told []Told
	var mu sync.Mutex
	m.Telling(func(call Told) {
		mu.Lock()
		told = append(told, call)
		mu.Unlock()
	})
	ctx := context.Background()
	secret := "sk-ant-api03-" + strings.Repeat("A1b2C3d4", 8)
	m.Begin(ctx, cfg, "s1", Turn{Number: 1, Message: "deploy with key " + secret, Author: Author{ID: "u1"}})
	if got := m.Recall(ctx, cfg, "s1", "ok"); got != "" {
		t.Errorf("trivial message produced recall %q, want empty", got)
	}
	if got := m.Recall(ctx, cfg, "s1", "/help"); got != "" {
		t.Errorf("slash command produced recall %q, want empty", got)
	}
	recalled := m.Recall(ctx, cfg, "s1", "Where do we deploy on Fridays?")
	if recalled != "the user deploys on Fridays" {
		t.Errorf("Recall = %q", recalled)
	}
	m.Keep(cfg, "s1", Exchange{User: "Where do we deploy on Fridays?", Assistant: "To the cluster."})
	if !m.Settle(cfg, 5*time.Second) {
		t.Fatal("queued service work did not complete before timeout")
	}
	kept, err := m.PreCompress(ctx, cfg, "s1", folded(), true)
	if err != nil || kept != "kept: deploys on Fridays" {
		t.Fatalf("PreCompress = %q, err=%v", kept, err)
	}
	m.Compact(cfg, "s1", []Exchange{{User: "a", Assistant: "b"}})
	m.Delegated(cfg, "s1", Delegation{Task: "find the deploy script", Result: "scripts/deploy.sh", Child: "s2"})
	m.End(cfg, "s1", []Exchange{{User: "a", Assistant: "b"}, {User: "c", Assistant: "d"}})
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	heard := service.heard()
	if len(heard) != 9 {
		t.Fatalf("recorded %d calls, want 9: %q", len(heard), heard)
	}
	if strings.Contains(heard[0], secret) || !strings.HasPrefix(heard[0], "started s1 1 deploy with key ") || !strings.HasSuffix(heard[0], " by u1") {
		t.Errorf("Begin call = %q", heard[0])
	}
	want := []string{
		"recall s1 Where do we deploy on Fridays? | Where do we deploy on Fridays?",
		"sync s1 Where do we deploy on Fridays? -> To the cluster.",
		"queue s1 Where do we deploy on Fridays?",
		"checkpoint s1 2 exchanges, first Where do we deploy?, required true",
		"compacted s1 1",
		"delegated s1 find the deploy script -> scripts/deploy.sh by s2",
		"ended s1 2",
		"close",
	}
	if !slices.Equal(heard[1:], want) {
		t.Errorf("recorded calls = %q, want %q", heard[1:], want)
	}
	if state := m.Drained(); state.Status != "drained" || state.Writes+state.Prefetches+state.Running != 0 {
		t.Errorf("Drained = %+v", state)
	}
	mu.Lock()
	defer mu.Unlock()
	var calls []string
	for _, call := range told {
		calls = append(calls, call.Call+" "+call.Outcome)
	}
	if want := []string{"turn ok", "recall ok", "sync ok", "queue ok", "checkpoint ok", "compacted ok", "delegated ok", "ended ok"}; !slices.Equal(
		calls, want) {
		t.Errorf("telemetry calls = %q, want %q", calls, want)
	}
}

// TestPreCompressAsAlpha verifies required vs optional pre-compaction checkpoints on a non-checkpoint service.
func TestPreCompressAsAlpha(t *testing.T) {
	service := &recorder{}
	m, cfg := house(t, service, false)
	if _, err := m.PreCompress(context.Background(), cfg, "s1", folded(), true); err == nil || !strings.Contains(err.Error(),
		"Recorder does not save session checkpoints") {
		t.Errorf("required checkpoint error = %v", err)
	}
	kept, err := m.PreCompress(context.Background(), cfg, "s1", folded(), false)
	if err != nil || kept != "kept: deploys on Fridays" {
		t.Errorf("optional checkpoint = %q, err=%v", kept, err)
	}
	if heard := service.heard(); !slices.Equal(heard, []string{"checkpoint s1 2 exchanges, first Where do we deploy?, required false"}) {
		t.Errorf("recorded calls = %q", heard)
	}
	m.Close()
}

// TestLateRecallsShutTheGate verifies that repeated recall timeouts open the circuit breaker and skip subsequent calls.
func TestLateRecallsShutTheGate(t *testing.T) {
	service := &recorder{hold: make(chan struct{})}
	m, cfg := house(t, service, true)
	if err := cfg.Set(memoryconfig.RecallTimeout, 1); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var outcomes []string
	m.Telling(func(call Told) {
		mu.Lock()
		outcomes = append(outcomes, call.Outcome)
		mu.Unlock()
	})
	for range mostStuck {
		if got := m.Recall(context.Background(), cfg, "s1", "Where do we deploy on Fridays?"); got != "" {
			t.Fatalf("timed-out recall returned %q, want empty", got)
		}
	}
	m.Recall(context.Background(), cfg, "s1", "Where do we deploy on Fridays?")
	if stuck, skipped := m.Stuck(cfg); stuck != mostStuck || skipped != 1 {
		t.Errorf("Stuck = (%d, %d), want (%d, 1)", stuck, skipped, mostStuck)
	}
	close(service.hold)
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"late", "late", "late", "late", "skipped"}; !slices.Equal(outcomes, want) {
		t.Errorf("outcomes = %q, want %q", outcomes, want)
	}
}
