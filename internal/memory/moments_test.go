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

	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A memory service of the test's own that writes down every call it is handed, in order, with what it was handed
type recorder struct {
	mu    sync.Mutex
	calls []string
	// Recalls wait on it when set, so a recall runs past its bound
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

// The registrant that brings the recorder as a kind of service, its checkpoints durable when said
type recording struct {
	service *recorder
	durable bool
}

func (r recording) Kinds() []Kind {
	return []Kind{{Name: "recorder", Title: "Recorder", Checkpoints: r.durable,
		Open: func(*config.Config) (Service, error) { return r.service, nil }}}
}

// Memory in a folder of the test's own whose default profile uses the recorder, and the settings of that profile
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

// Messages a compaction is about to fold away: the user's, a tool call of the agent's, and the agent's answer
func folded() []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "Where do we deploy?"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: ""},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "To the cluster, on Fridays."},
		{Role: sessionsv1.Role_ROLE_USER, Text: "And the database?"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Postgres."},
	}
}

// Every call of a session's life, in the order the moments come, each with what it was handed, the secrets in it masked: the turn begins,
// its recall, the exchange it ended with and the recall readied for the next, what a compaction is about to fold away, the conversation
// compacted, a subagent's work, the session closed, then memory closed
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
		t.Errorf("a bare acknowledgement was recalled for: %q", got)
	}
	if got := m.Recall(ctx, cfg, "s1", "/help"); got != "" {
		t.Errorf("a slash command was recalled for: %q", got)
	}
	recalled := m.Recall(ctx, cfg, "s1", "Where do we deploy on Fridays?")
	if recalled != "the user deploys on Fridays" {
		t.Errorf("the recall came back as %q", recalled)
	}
	m.Keep(cfg, "s1", Exchange{User: "Where do we deploy on Fridays?", Assistant: "To the cluster."})
	if !m.Settle(cfg, 5*time.Second) {
		t.Fatal("the work queued for the service did not run")
	}
	kept, err := m.PreCompress(ctx, cfg, "s1", folded(), true)
	if err != nil || kept != "kept: deploys on Fridays" {
		t.Fatalf("the checkpoint: %q %v", kept, err)
	}
	m.Compact(cfg, "s1", []Exchange{{User: "a", Assistant: "b"}})
	m.Delegated(cfg, "s1", Delegation{Task: "find the deploy script", Result: "scripts/deploy.sh", Child: "s2"})
	m.End(cfg, "s1", []Exchange{{User: "a", Assistant: "b"}, {User: "c", Assistant: "d"}})
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	heard := service.heard()
	if len(heard) != 9 {
		t.Fatalf("the service heard %d calls: %q", len(heard), heard)
	}
	if strings.Contains(heard[0], secret) || !strings.HasPrefix(heard[0], "started s1 1 deploy with key ") || !strings.HasSuffix(heard[0], " by u1") {
		t.Errorf("the turn began as %q", heard[0])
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
		t.Errorf("the calls came in as\n%q\nwant\n%q", heard[1:], want)
	}
	if state := m.Drained(); state.Status != "drained" || state.Writes+state.Prefetches+state.Running != 0 {
		t.Errorf("memory closed as %+v", state)
	}
	mu.Lock()
	defer mu.Unlock()
	var calls []string
	for _, call := range told {
		calls = append(calls, call.Call+" "+call.Outcome)
	}
	if want := []string{"turn ok", "recall ok", "sync ok", "queue ok", "checkpoint ok", "compacted ok", "delegated ok", "ended ok"}; !slices.Equal(
		calls, want) {
		t.Errorf("the calls were told as %q, want %q", calls, want)
	}
}

// A durable checkpoint the settings ask for is refused in words where the service keeps none. One asked as best it can goes, its answer
// taken
func TestPreCompressAsAlpha(t *testing.T) {
	service := &recorder{}
	m, cfg := house(t, service, false)
	if _, err := m.PreCompress(context.Background(), cfg, "s1", folded(), true); err == nil || !strings.Contains(err.Error(),
		"Recorder does not save session checkpoints") {
		t.Errorf("a required checkpoint of a service that keeps none: %v", err)
	}
	kept, err := m.PreCompress(context.Background(), cfg, "s1", folded(), false)
	if err != nil || kept != "kept: deploys on Fridays" {
		t.Errorf("a checkpoint as best it can: %q %v", kept, err)
	}
	if heard := service.heard(); !slices.Equal(heard, []string{"checkpoint s1 2 exchanges, first Where do we deploy?, required false"}) {
		t.Errorf("the service heard %q", heard)
	}
	m.Close()
}

// A recall past its bound lets the turn go on without it, the call left running. Once four calls are late the service is not asked, the
// turn told it was skipped, until one answers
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
			t.Fatalf("a late recall came back as %q", got)
		}
	}
	m.Recall(context.Background(), cfg, "s1", "Where do we deploy on Fridays?")
	if stuck, skipped := m.Stuck(cfg); stuck != mostStuck || skipped != 1 {
		t.Errorf("%d calls stuck and %d skipped", stuck, skipped)
	}
	close(service.hold)
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"late", "late", "late", "late", "skipped"}; !slices.Equal(outcomes, want) {
		t.Errorf("the recalls went %q, want %q", outcomes, want)
	}
}
