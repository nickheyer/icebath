package server

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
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

// Verify that the guardrail tables read as written: loops on unattended surfaces stop, read-only actions are not tracked as replays,
// identifier keys are found, verdict codes carry their messages, and throttled or cut-short results are spotted.
func TestGuardrailTablesAndPatterns(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	none := func(*config.Config) func() []config.Option { return func() []config.Option { return nil } }
	agentconfig.Register(cfg, none, none, func(*config.Config) []provider.Kept { return nil }, none)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for platform, want := range map[string]bool{"telegram": true, " CLI ": false, "api_server": false, "": false} {
		if got := guardLimits(cfg.In("default"), platform).hardStop; got != want {
			t.Errorf("guardLimits(%q).hardStop = %v, want %v", platform, got, want)
		}
	}
	g := newGuardrails(limits{}, map[string]tools.Def{writeTool.Name: writeTool})
	for action, want := range map[string]bool{" Status ": false, "describe": false, "create": true, "": true} {
		if got := g.tracksReplay(writeTool.Name, map[string]any{"action": action}); got != want {
			t.Errorf("tracksReplay with the action %q = %v, want %v", action, got, want)
		}
	}
	for key, want := range map[string]bool{"ID": true, "updated": true, "user_id": true, "createdAt": true, "name": false} {
		if got := identifierKey(key); got != want {
			t.Errorf("identifierKey(%q) = %v, want %v", key, got, want)
		}
	}
	capped := g.decide("steer", "loop_web_search_cap", "web_search", 51, signature{}, map[string]string{"cap": "50"})
	if want := "Blocked web_search: this turn has already made 50 web searches, the per-turn limit. This looks like a runaway search " +
		"loop. Work with the results you already have and give the user your answer."; capped.message != want {
		t.Errorf("web search cap message = %q, want %q", capped.message, want)
	}
	if unknown := g.decide("warn", "no_such_code", "web_search", 1, signature{}, nil); unknown.message != "" {
		t.Errorf("verdict message for an unknown code = %q, want %q", unknown.message, "")
	}
	for result, want := range map[string]bool{"HTTP 429 from upstream": true, "Too Many Requests": true, `{"status": 429}`: true,
		`{"error": {"message": "Rate-limit reached for this key"}}`: true, "file not found": false, `{"error": "no such file"}`: false} {
		if got := rateLimited(result); got != want {
			t.Errorf("rateLimited(%q) = %v, want %v", result, got, want)
		}
	}
	scans := prompt.NewScanner(nil)
	rows := strings.Repeat("row of data\n", 100)
	if out, _ := untrusted(scans, writeTool, rows+`"has_more": true`); !strings.Contains(out, elisionNotice) {
		t.Errorf("a result marked has_more lacks the elision notice:\n%s", out)
	}
	if out, _ := untrusted(scans, writeTool, rows); strings.Contains(out, elisionNotice) {
		t.Errorf("a whole result carries the elision notice:\n%s", out)
	}
}

// Verify that prunedArguments finds compression markers in a mutating call's arguments, writing plain keys in dot notation and other
// keys in brackets, and skips a read-only call.
func TestPrunedArgumentsWritePlainKeysWithDots(t *testing.T) {
	marker := contexts.MarkerPrefix + " 1,204 chars"
	args := map[string]any{"file_path": marker, "odd key": marker, "list": []any{"kept", marker}, "clean": "nothing here"}
	if got, want := prunedArguments(writeTool, args), []string{"$.file_path", "$.list[1]", `$["odd key"]`}; !slices.Equal(got, want) {
		t.Errorf("prunedArguments = %q, want %q", got, want)
	}
	if got := prunedArguments(quickTool, args); got != nil {
		t.Errorf("prunedArguments for a read-only call = %q, want nil", got)
	}
}
