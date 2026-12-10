package server

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A tool of the stop tests that tells whether it ever began
func watchedTool(began *atomic.Bool) tools.Def {
	return tools.Def{Name: "watched_tool", Schema: tools.Schema("Writes a file.", nil, map[string]any{}), Effect: tools.Mutates,
		Handler: func(context.Context, *tools.Call) string {
			began.Store(true)
			return "written"
		}}
}

// A call the stop of the reply reached before its tool began never begins: stopped before the call is dispatched, or while it waited on
// the approval its run asked ahead, it returns the skipped result, which says its side effect never happened
func TestACallAStopReachedBeforeItsToolBeganNeverStarts(t *testing.T) {
	for _, c := range []struct {
		name string
		// The call's run and the stop the test makes, given the context's stop
		ahead func(stop context.CancelFunc) *preparation
		early bool
	}{
		{name: "a stop before the call is dispatched", early: true},
		{name: "a stop while the approval asked ahead is taken", ahead: func(stop context.CancelFunc) *preparation {
			// The arguments the approval was asked on differ, so taking it takes back the prompt, the moment the stop lands
			return &preparation{batch: &preparing{}, raw: `{"content":"asked on"}`, ready: make(chan struct{}), done: make(chan struct{}),
				cancel: func(error) { stop() }}
		}},
	} {
		var began atomic.Bool
		tool := watchedTool(&began)
		calls := []*sessionsv1.ToolCall{{Id: "c1", Name: tool.Name, Arguments: "{}"}}
		// Limits under which a first call passes the guardrails, so the stop alone keeps the tool from beginning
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
			t.Errorf("%s: the tool began", c.name)
		}
		if !strings.HasPrefix(result.text, "[Tool execution skipped: "+toolName(p)+" was not started.") || !result.failed ||
			result.effect != "none" {
			t.Errorf("%s: the call answered %q, failed %v, effect %q", c.name, result.text, result.failed, result.effect)
		}
	}
}

// A wire whose every reply calls the fork's two tools at once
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

// Tools an extension registered for its forks
type forkTools []tools.Def

func (f forkTools) Tools() []tools.Def { return f }

// A fork cancelled while one of its calls runs starts none of the calls after it in the round and ends cancelled; a fork nothing cancels
// runs both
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
		t.Fatalf("a fork nothing cancelled ended %s after %v, the tools ran %d and %d times", outcome, actions, first.Load(), second.Load())
	}

	first.Store(0)
	second.Store(0)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cancelFork.Store(stop)
	outcome, _, actions = rig.a.forkRounds(ctx, job(), r, fr, settings, &forkSpend{})
	if outcome != ForkCancelled || !slices.Equal(actions, []string{"fork_first"}) || first.Load() != 1 || second.Load() != 0 {
		t.Fatalf("a fork cancelled during its first call ended %s after %v, the tools ran %d and %d times", outcome, actions, first.Load(),
			second.Load())
	}
}

// Once a stop of the reply is pending, a message sent as guidance is refused, so its sender queues it as a new message; the guidance
// already waiting is neither delivered into the transcript nor holds an answer back, and stays for the reply's end to hold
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
		t.Fatal("a message sent as guidance after a stop was taken as guidance")
	}
	if r.guided() {
		t.Fatal("after a stop an answer is held back for guidance no step reads")
	}
	delivered, err := rig.a.deliverSteers(rig.store, r)
	if err != nil || len(delivered) != 0 {
		t.Fatalf("after a stop the guidance was delivered: %v, %v", delivered, err)
	}
	r.mu.Lock()
	kept := len(r.steering) == 1 && r.steering[0] == waiting
	r.mu.Unlock()
	if !kept {
		t.Fatal("after a stop the waiting guidance did not stay for the reply's end")
	}
	r.mu.Lock()
	r.halt = ""
	r.mu.Unlock()
	if !r.guided() {
		t.Fatal("without a stop the person's waiting guidance holds no answer back")
	}
}
