package contexts

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// besideEngine records Settled outcomes received by the fallback compressor.
type besideEngine struct {
	mu      sync.Mutex
	settled []contexts.Outcome
}

func (e *besideEngine) Bind(*contexts.Env)                      {}
func (e *besideEngine) Turn([]*sessionsv1.Message)              {}
func (e *besideEngine) Observe(*provider.Usage) bool            { return false }
func (e *besideEngine) Due(context.Context, int) (bool, string) { return false, "" }
func (e *besideEngine) Defer(int) bool                          { return false }
func (e *besideEngine) Maintain([]*sessionsv1.Message) bool     { return false }
func (e *besideEngine) Compressible([]*sessionsv1.Message) bool { return true }

func (e *besideEngine) Compress(_ context.Context, _ *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
	return &contexts.Result{Messages: request.Messages}, nil
}

func (e *besideEngine) Prune(_ context.Context, _ *contexts.Env, messages []*sessionsv1.Message, _ int, _ contexts.Pruning) (
	[]*sessionsv1.Message, int, map[string]any) {
	return messages, 0, nil
}

func (e *besideEngine) Pruned(bool, bool) {}

func (e *besideEngine) Select(_, _ []*sessionsv1.Message, _ *sessionsv1.Message, _ int) []*sessionsv1.Message {
	return nil
}

func (e *besideEngine) Prepare(context.Context, *contexts.Env, []*sessionsv1.Message, string) {}

func (e *besideEngine) Finished(context.Context, *contexts.Env, []*sessionsv1.Message) (*contexts.Result, error) {
	return nil, nil
}

func (e *besideEngine) Announce(_, text string) string         { return text }
func (e *besideEngine) TimedOut(string, string, time.Duration) {}
func (e *besideEngine) Compressed(string, string)              {}
func (e *besideEngine) Start(*contexts.Env)                    {}
func (e *besideEngine) End([]*sessionsv1.Message)              {}
func (e *besideEngine) Status() contexts.Status                { return contexts.Status{} }

func (e *besideEngine) Settled(outcome contexts.Outcome) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.settled = append(e.settled, outcome)
}

// outcomes returns a snapshot of recorded Settled outcomes.
func (e *besideEngine) outcomes() []contexts.Outcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.settled)
}

// extensionRig creates a test engine with an uninstalled extension so calls fall back to besideEngine.
func extensionRig(t *testing.T) (*engine, *besideEngine) {
	t.Helper()
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	beside := &besideEngine{}
	g := &engine{of: engines{host: &extensions.Extensions{}, measures: &monitoring.Registry{}}, extension: "acme-engine", title: "Acme engine",
		fallback: beside}
	g.Bind(&contexts.Env{Config: cfg, Session: "s1"})
	return g, beside
}

// TestEveryStoredRewriteTellsTheCompressorBesideTheExtension verifies that stored history rewrites notify the fallback compressor with Elsewhere, while failed turn-end passes do not.
func TestEveryStoredRewriteTellsTheCompressorBesideTheExtension(t *testing.T) {
	t.Parallel()
	size := contexts.Sized{Tokens: 12_000, Pictures: 2, Image: 1500}
	for _, c := range []struct {
		name     string
		standing bool
		outcome  contexts.Outcome
		want     []contexts.Outcome
	}{
		{name: "turn-end rewrite stored by extension", outcome: contexts.Outcome{Finished: true, Stored: true, Size: size},
			want: []contexts.Outcome{{Stored: true, Size: size, Elsewhere: true}}},
		{name: "turn-end pass that stored nothing", outcome: contexts.Outcome{Finished: true, Failure: "the session database failed"}},
		{name: "compaction stored by extension", outcome: contexts.Outcome{Stored: true, Size: size},
			want: []contexts.Outcome{{Stored: true, Size: size, Elsewhere: true}}},
		{name: "compaction stored by another engine", outcome: contexts.Outcome{Stored: true, Size: size, Elsewhere: true},
			want: []contexts.Outcome{{Stored: true, Size: size, Elsewhere: true}}},
		{name: "compaction made by fallback", standing: true, outcome: contexts.Outcome{Stored: true, Size: size},
			want: []contexts.Outcome{{Stored: true, Size: size}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g, beside := extensionRig(t)
			g.mu.Lock()
			g.standing = c.standing
			g.mu.Unlock()
			g.Settled(c.outcome)
			if got := beside.outcomes(); !slices.Equal(got, c.want) {
				t.Errorf("beside.outcomes() = %+v, want %+v", got, c.want)
			}
		})
	}
}
