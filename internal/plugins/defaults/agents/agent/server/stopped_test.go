package server

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Test tool that tracks whether execution started.
func watchedTool(began *atomic.Bool) tools.Def {
	return tools.Def{Name: "watched_tool", Schema: tools.Schema("Writes a file.", nil, map[string]any{}), Effect: tools.Mutates,
		Handler: func(context.Context, *tools.Call) string {
			began.Store(true)
			return "written"
		}}
}

// Stopping before dispatch or during a pre-execution approval prompt skips the tool with effect "none".
func TestACallAStopReachedBeforeItsToolBeganNeverStarts(t *testing.T) {
	for _, c := range []struct {
		name string
		// Runs the tool call and triggers cancellation using the context cancel func.
		ahead func(stop context.CancelFunc) *preparation
		early bool
	}{
		{name: "stopped before dispatch", early: true},
		{name: "stopped during pre-approval", ahead: func(stop context.CancelFunc) *preparation {
			// Mismatched arguments fall back to an interactive prompt, where stop triggers cancellation.
			return &preparation{batch: &preparing{}, raw: `{"content":"asked on"}`, ready: make(chan struct{}), done: make(chan struct{}),
				cancel: func(error) { stop() }}
		}},
	} {
		var began atomic.Bool
		tool := watchedTool(&began)
		calls := []*sessionsv1.ToolCall{{Id: "c1", Name: tool.Name, Arguments: "{}"}}
		// Generous limits ensure only cancellation blocks execution.
		x, _ := effects(t, limits{exactBlock: 1, noProgressBlock: 1}, calls...)
		x.tools[tool.Name] = tool
		ctx, stop := context.WithCancel(t.Context())
		p := &pending{call: calls[0], def: tool, known: true, args: map[string]any{}}
		if c.ahead != nil {
			p.preparation = c.ahead(stop)
		}
		if c.early {
			stop()
		}
		result := x.dispatch(ctx, p, *x.env, &waiting{})
		stop()
		if began.Load() {
			t.Errorf("%s: tool started unexpectedly", c.name)
		}
		if !strings.HasPrefix(result.text, "[Tool execution skipped: "+toolName(p)+" was not started.") || !result.failed ||
			result.effect != "none" {
			t.Errorf("%s: got %q, failed=%v, effect=%q", c.name, result.text, result.failed, result.effect)
		}
	}
}

// forkWire returns replies that call both fork tools simultaneously.
type forkWire struct{}

func (forkWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return forkClient{route: route}, nil
	}}
}

type forkClient struct{ route provider.Route }

func (c forkClient) Route() provider.Route { return c.route }

func (forkClient) Stream(context.Context, *provider.Request, provider.StreamFunc) (*provider.Response, error) {
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{
		{Id: "f1", Name: "fork_first", Arguments: "{}"}, {Id: "f2", Name: "fork_second", Arguments: "{}"}}},
		Usage: &provider.Usage{Input: 10, Output: 5}, FinishReason: "tool_calls"}, nil
}

// Fork tools registered by the test extension.
type forkTools []tools.Def

func (f forkTools) Tools() []tools.Def { return f }

// Cancelling a fork during its first tool call skips subsequent calls in that round, whereas an uncancelled fork runs both.
func TestACancelledForkStartsNoFurtherCall(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	rig.a.transports.Register(forkWire{})
	var first, second atomic.Int32
	var cancelFork atomic.Value
	tool := func(name string, count *atomic.Int32, cancels bool) tools.Def {
		return tools.Def{Name: name, Schema: tools.Schema("Looks at the notes.", nil, map[string]any{}), Effect: tools.ReadOnly, Extension: "acme-ext",
			Handler: func(context.Context, *tools.Call) string {
				count.Add(1)
				if stop, ok := cancelFork.Load().(context.CancelFunc); ok && cancels {
					stop()
				}
				return "looked"
			}}
	}
	rig.a.tools.Register(forkTools{tool("fork_first", &first, true), tool("fork_second", &second, false)})
	_, route, err := rig.a.current(r)
	if err != nil {
		t.Fatal(err)
	}
	job := func() *forkJob {
		return &forkJob{f: &fork{id: "fork-w4", extension: "acme-ext", session: rig.id, profile: "default", run: r}, prompt: "look at the notes",
			asked: []string{"fork_first", "fork_second"}, own: func() ([]string, bool) { return []string{"fork_first", "fork_second"}, true },
			iterations: 1, sent: &sentRequest{request: &provider.Request{Model: route.Model}, route: route}}
	}
	fr := rig.a.forkRun(r, forkTag("acme-ext"))
	settings := rig.a.settings(fr)

	outcome, _, actions := rig.a.forkRounds(t.Context(), job(), r, fr, settings, &forkSpend{})
	if outcome != ForkOK || !slices.Equal(actions, []string{"fork_first", "fork_second"}) || first.Load() != 1 || second.Load() != 1 {
		t.Fatalf("uncancelled fork ended %s after %v with tool runs=%d,%d", outcome, actions, first.Load(), second.Load())
	}

	first.Store(0)
	second.Store(0)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cancelFork.Store(stop)
	outcome, _, actions = rig.a.forkRounds(ctx, job(), r, fr, settings, &forkSpend{})
	if outcome != ForkCancelled || !slices.Equal(actions, []string{"fork_first"}) || first.Load() != 1 || second.Load() != 0 {
		t.Fatalf("cancelled fork ended %s after %v with tool runs=%d,%d", outcome, actions, first.Load(),
			second.Load())
	}
}

// Pending stop rejects new steering messages so callers queue them, leaves queued steering undelivered, and stops withholding answers.
func TestAfterAStopGuidanceIsNeitherTakenNorDelivered(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	waiting := &steer{seq: 1, text: "use the second folder", from: fromPerson}
	r.mu.Lock()
	r.busy, r.halt, r.steering = true, hooks.StopAsked, []*steer{waiting}
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.busy, r.halt, r.steering = false, "", nil
		r.mu.Unlock()
	})
	if rig.a.steerAll(t.Context(), r, "also tidy the notes", false, "", "", byline{}) {
		t.Fatal("accepted steering message after stop")
	}
	if r.guided() {
		t.Fatal("withholding answer for steering after stop")
	}
	delivered, err := rig.a.deliverSteers(rig.store, r)
	if err != nil || len(delivered) != 0 {
		t.Fatalf("delivered steering after stop: %v, %v", delivered, err)
	}
	r.mu.Lock()
	kept := len(r.steering) == 1 && r.steering[0] == waiting
	r.mu.Unlock()
	if !kept {
		t.Fatal("pending steering was lost after stop")
	}
	r.mu.Lock()
	r.halt = ""
	r.mu.Unlock()
	if !r.guided() {
		t.Fatal("pending steering did not withhold answer after clearing halt")
	}
}
