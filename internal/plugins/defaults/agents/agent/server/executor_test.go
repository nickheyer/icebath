package server

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Test tools for effect disposition tests: immediate, cancellable, and mutating.
var (
	quickTool = tools.Def{Name: "quick_tool", Schema: tools.Schema("Returns immediately.", nil, map[string]any{}), Effect: tools.ReadOnly,
		Handler: func(context.Context, *tools.Call) string { return "done" }}
	slowTool = tools.Def{Name: "slow_tool", Schema: tools.Schema("Blocks until cancelled.", nil, map[string]any{}), Effect: tools.Mutates,
		Handler: func(ctx context.Context, _ *tools.Call) string {
			<-ctx.Done()
			return "too late"
		}}
	writeTool = tools.Def{Name: "write_tool", Schema: tools.Schema("Writes a file.", nil, map[string]any{
		"content": tools.Property("string", "File contents")}), Effect: tools.Mutates,
		Handler: func(context.Context, *tools.Call) string { return "written" }}
)

// effects creates an executor backed by a real store and returns a reader for recorded tool effect dispositions.
func effects(t *testing.T, guard limits, calls ...*sessionsv1.ToolCall) (*executor, func() map[string]string) {
	t.Helper()
	rig := ledgered(t, false)
	r := rig.run(t)
	byName := map[string]tools.Def{}
	for _, def := range []tools.Def{quickTool, slowTool, writeTool} {
		byName[def.Name] = def
	}
	if err := rig.a.append(rig.store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	x := &executor{a: rig.a, r: r, env: &tools.Env{Config: rig.cfg.In("default")}, tools: byName, guard: newGuardrails(guard, byName),
		batch: 200 * time.Millisecond, single: 200 * time.Millisecond,
		commit: func(message *sessionsv1.Message) error { return rig.a.append(rig.store, r, message) }}
	kept := func() map[string]string {
		t.Helper()
		messages, err := rig.store.Messages(t.Context(), rig.id, sessions.All)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, m := range messages {
			if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
				out[m.GetToolCallId()] = "[" + m.GetEffectDisposition() + "]"
			}
		}
		return out
	}
	return x, kept
}

// effectCalls builds tool calls and pending entries for effect disposition tests.
func effectCalls(x *executor, args map[string]map[string]any, names ...string) ([]*sessionsv1.ToolCall, []*pending) {
	var calls []*sessionsv1.ToolCall
	var planned []*pending
	for i, name := range names {
		call := &sessionsv1.ToolCall{Id: "c" + string(rune('1'+i)), Name: name, Arguments: "{}"}
		if given, ok := args[call.GetId()]; ok {
			raw, _ := json.Marshal(given)
			call.Arguments = string(raw)
		}
		calls = append(calls, call)
		if x != nil {
			planned = append(planned, &pending{call: call, def: x.tools[name], known: true, args: args[call.GetId()]})
		}
	}
	return calls, planned
}

// Verify that tool results record effect dispositions: "unknown" on timeout, "none" when blocked or cancelled before start, and empty on completion.
func TestResultsSayWhatBecameOfTheirSideEffect(t *testing.T) {
	t.Run("alone", func(t *testing.T) {
		calls, _ := effectCalls(nil, nil, slowTool.Name, quickTool.Name, writeTool.Name)
		x, kept := effects(t, limits{exactBlock: 1, noProgressBlock: 1}, calls...)
		_, planned := effectCalls(x, map[string]map[string]any{"c3": {"content": contexts.MarkerPrefix + " 1,234 characters cut"}},
			slowTool.Name, quickTool.Name, writeTool.Name)
		if err := x.inTurn(t.Context(), planned, true); err != nil {
			t.Fatal(err)
		}
		if got, want := kept(), map[string]string{"c1": "[unknown]", "c2": "[]", "c3": "[none]"}; !maps.Equal(got, want) {
			t.Fatalf("got dispositions %v, want %v", got, want)
		}
	})
	t.Run("in a batch", func(t *testing.T) {
		calls, _ := effectCalls(nil, nil, slowTool.Name, quickTool.Name)
		x, kept := effects(t, limits{exactBlock: 1, noProgressBlock: 1}, calls...)
		_, planned := effectCalls(x, nil, slowTool.Name, quickTool.Name)
		if err := x.together(t.Context(), planned, true); err != nil {
			t.Fatal(err)
		}
		if got, want := kept(), map[string]string{"c1": "[unknown]", "c2": "[]"}; !maps.Equal(got, want) {
			t.Fatalf("got dispositions %v, want %v", got, want)
		}
	})
	t.Run("a guard halts it", func(t *testing.T) {
		calls, _ := effectCalls(nil, nil, writeTool.Name)
		x, kept := effects(t, limits{hardStop: true}, calls...)
		_, planned := effectCalls(x, nil, writeTool.Name)
		if err := x.inTurn(t.Context(), planned, true); err != nil {
			t.Fatal(err)
		}
		if got, want := kept(), map[string]string{"c1": "[none]"}; !maps.Equal(got, want) {
			t.Fatalf("got dispositions %v, want %v", got, want)
		}
	})
	t.Run("a stop skips them", func(t *testing.T) {
		calls, _ := effectCalls(nil, nil, quickTool.Name, writeTool.Name)
		x, kept := effects(t, limits{}, calls...)
		_, planned := effectCalls(x, nil, quickTool.Name, writeTool.Name)
		stopped, stop := context.WithCancel(t.Context())
		stop()
		if err := x.inTurn(stopped, planned, true); err != nil {
			t.Fatal(err)
		}
		if got, want := kept(), map[string]string{"c1": "[none]", "c2": "[none]"}; !maps.Equal(got, want) {
			t.Fatalf("got dispositions %v, want %v", got, want)
		}
	})
}
