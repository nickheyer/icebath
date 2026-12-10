package contexts

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// besideEngine stands for the compressor beside an extension's engine, and keeps how each compression was settled with it. Every method of
// the engine's contract is its own, so no path the extension's engine takes with it reaches a method nobody wrote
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

// outcomes returns how each compression was settled with the compressor
func (e *besideEngine) outcomes() []contexts.Outcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.settled)
}

// extensionRig returns the context engine of an extension acme-engine that is not installed, so every call to it fails and icebath's own
// compressor answers, bound to the session s1, and the compressor beside it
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

// Whatever rewrites the stored history tells the compressor beside the extension's engine, so it builds on the transcript stored and not on
// a summary of its own the rewrite replaced: a turn-end rewrite and a compaction the extension's engine stored reach it as stored
// elsewhere with their size, a compaction another engine stored reaches it as it was told, and one the compressor made itself reaches it
// once as its own. A turn-end pass that stored nothing tells it nothing (owner's item 5: the Finished branch of Settled notifies the
// fallback with Elsewhere, as the default branch does)
func TestEveryStoredRewriteTellsTheCompressorBesideTheExtension(t *testing.T) {
	t.Parallel()
	size := contexts.Sized{Tokens: 12_000, Pictures: 2, Image: 1500}
	for _, c := range []struct {
		name     string
		standing bool
		outcome  contexts.Outcome
		want     []contexts.Outcome
	}{
		{name: "a turn-end rewrite the extension stored", outcome: contexts.Outcome{Finished: true, Stored: true, Size: size},
			want: []contexts.Outcome{{Stored: true, Size: size, Elsewhere: true}}},
		{name: "a turn-end pass that stored nothing", outcome: contexts.Outcome{Finished: true, Failure: "the session database failed"}},
		{name: "a compaction the extension stored", outcome: contexts.Outcome{Stored: true, Size: size},
			want: []contexts.Outcome{{Stored: true, Size: size, Elsewhere: true}}},
		{name: "a compaction another engine stored", outcome: contexts.Outcome{Stored: true, Size: size, Elsewhere: true},
			want: []contexts.Outcome{{Stored: true, Size: size, Elsewhere: true}}},
		{name: "a compaction the compressor made", standing: true, outcome: contexts.Outcome{Stored: true, Size: size},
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
				t.Errorf("the compressor beside the extension was told %+v, not %+v", got, c.want)
			}
		})
	}
}
