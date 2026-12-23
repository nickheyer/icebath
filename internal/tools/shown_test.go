package tools

import (
	"strings"
	"testing"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Test secret used across masking tests.
const typedPassword = "Hunter2Correct!"

// declares is a minimal Registrant returning a slice of tool definitions.
type declares []Def

func (d declares) Tools() []Def { return d }

// withoutPassword recursively replaces typedPassword with "***" in strings, maps, and slices.
func withoutPassword(value any) any {
	switch v := value.(type) {
	case string:
		return strings.ReplaceAll(v, typedPassword, "***")
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = withoutPassword(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = withoutPassword(item)
		}
		return out
	}
	return value
}

// hidePassword masks typedPassword in tool argument maps.
func hidePassword(_ *config.Config, args map[string]any) map[string]any {
	return withoutPassword(args).(map[string]any)
}

// TestShownArgumentsShowWhatTheToolShows verifies that ShownArguments masks sensitive fields while preserving
// key order and raw formatting for unmodified scalars, and collapses invalid JSON inputs to "{}".
func TestShownArgumentsShowWhatTheToolShows(t *testing.T) {
	exec := Def{Name: "browser_exec", Shown: hidePassword}
	cases := []struct{ name, arguments, want string }{
		{"masked field with unmodified siblings", `{"code": "fill_input('#p', 'Hunter2Correct!')", "timeout_s": 30}`,
			`{"code":"fill_input('#p', '***')","timeout_s":30}`},
		{"preserved key order and scalar formatting",
			`{"timeout_s":12345678901234567890,"code":"type_text('<b>Hunter2Correct!</b>')","url":"https:\/\/example.com\/login","ratio":1.50}`,
			`{"timeout_s":12345678901234567890,"code":"type_text('<b>***</b>')","url":"https:\/\/example.com\/login","ratio":1.50}`},
		{"nested objects and arrays",
			`{"steps": [{"type": "Hunter2Correct!", "wait": 2.0}, "Hunter2Correct!", [1e3]], "plain": {"b": 1, "a": "x"}}`,
			`{"steps":[{"type":"***","wait":2.0},"***",[1e3]],"plain":{"b":1,"a":"x"}}`},
		{"duplicate keys deduplicated to last value", `{"code":"type_text('Hunter2Correct!')","code":"print(1)"}`,
			`{"code":"print(1)"}`},
		{"duplicate keys without secrets", `{"code":"type_text('admin')","code":"print(1)"}`, `{"code":"print(1)"}`},
		{"unmodified arguments preserve raw text", `{"code": "print('hello')",  "timeout_s": 1.0}`, `{"code": "print('hello')",  "timeout_s": 1.0}`},
		{"empty string", ``, `{}`},
		{"array input", `["Hunter2Correct!"]`, `{}`},
		{"string input", `"Hunter2Correct!"`, `{}`},
		{"null input", `null`, `{}`},
		{"number input", `12`, `{}`},
		{"truncated json", `{"code": "type_text('Hunter2Correct!')"`, `{}`},
		{"trailing json value", `{"code":"print(1)"} {"code":"Hunter2Correct!"}`, `{}`},
		{"overflowing number", `{"code":"Hunter2Correct!","n":1e400}`, `{}`},
		{"non-json input", `code=Hunter2Correct!`, `{}`},
	}
	for _, c := range cases {
		if got := exec.ShownArguments(nil, c.arguments); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

// TestShownArgumentsOfAToolWithoutShownAreAsWritten verifies that tools without Shown return arguments verbatim.
func TestShownArgumentsOfAToolWithoutShownAreAsWritten(t *testing.T) {
	for _, arguments := range []string{`{"command": "echo Hunter2Correct!"}`, `["Hunter2Correct!"]`, `not json`, ``} {
		if got := (Def{Name: "terminal"}).ShownArguments(nil, arguments); got != arguments {
			t.Errorf("%q: got %q, want verbatim", arguments, got)
		}
	}
}

// TestShownArgumentsNeverLeakThroughAShownThatMisbehaves verifies isolation against in-place mutation,
// key additions/deletions, panics, nil returns, and unserializable outputs.
func TestShownArgumentsNeverLeakThroughAShownThatMisbehaves(t *testing.T) {
	cases := []struct {
		name, arguments, want string
		shown                 func(*config.Config, map[string]any) map[string]any
	}{
		{"mutates map in place", `{"code":"type_text('Hunter2Correct!')","timeout_s":5}`, `{"code":"***","timeout_s":5}`,
			func(_ *config.Config, args map[string]any) map[string]any {
				args["code"] = "***"
				return args
			}},
		{"drops and adds keys", `{"token":"Hunter2Correct!","code":"print(1)"}`, `{"code":"print(1)","alpha":"x","zeta":1}`,
			func(_ *config.Config, args map[string]any) map[string]any {
				delete(args, "token")
				args["zeta"], args["alpha"] = 1, "x"
				return args
			}},
		{"panics", `{"code":"Hunter2Correct!"}`, `{}`, func(*config.Config, map[string]any) map[string]any { panic("cannot read snippet") }},
		{"returns nil", `{"code":"Hunter2Correct!"}`, `{}`, func(*config.Config, map[string]any) map[string]any { return nil }},
		{"returns unserializable value", `{"code":"Hunter2Correct!"}`, `{}`,
			func(_ *config.Config, args map[string]any) map[string]any {
				args["code"] = func() {}
				return args
			}},
	}
	for _, c := range cases {
		if got := (Def{Name: "browser_exec", Shown: c.shown}).ShownArguments(nil, c.arguments); got != c.want {
			t.Errorf("Shown %s: got %s, want %s", c.name, got, c.want)
		}
	}
}

// TestShowSetsTheArgumentsAPersonSees verifies Registry.Show populates and clears ToolCall.Shown on a cloned message without mutating
// the input, returns the original message pointer when no fields change, and sends a tool result out on a clone carrying its typed
// result.
func TestShowSetsTheArgumentsAPersonSees(t *testing.T) {
	var r Registry
	r.Register(declares{{Name: "browser_exec", Shown: hidePassword}, {Name: "terminal"}})
	typed := `{"code": "type_text('Hunter2Correct!')"}`
	plain := `{"command": "echo Hunter2Correct!"}`
	unmasked := `{"code":"print(1)"}`
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Signing in", ToolCalls: []*sessionsv1.ToolCall{
		{Id: "a", Name: "browser_exec", Arguments: typed},
		{Id: "b", Name: "terminal", Arguments: plain},
		{Id: "c", Name: "browser_exec", Arguments: unmasked},
		{Id: "d", Name: "browser_exec", Arguments: `["Hunter2Correct!"]`},
	}}
	shown := r.Show(nil, message)
	if shown == message {
		t.Fatal("Show() returned original message pointer despite masked calls")
	}
	want := []string{`{"code":"type_text('***')"}`, "", "", "{}"}
	if len(shown.GetToolCalls()) != len(want) {
		t.Fatalf("ToolCalls count = %d, want %d", len(shown.GetToolCalls()), len(want))
	}
	for i, call := range shown.GetToolCalls() {
		if call.GetShown() != want[i] {
			t.Errorf("call %s Shown = %q, want %q", call.GetId(), call.GetShown(), want[i])
		}
		if kept := message.GetToolCalls()[i]; call.GetArguments() != kept.GetArguments() || call.GetId() != kept.GetId() ||
			call.GetName() != kept.GetName() {
			t.Errorf("call %s mutated: %s %s", kept.GetId(), call.GetName(), call.GetArguments())
		}
	}
	if shown.GetText() != message.GetText() || shown.GetRole() != message.GetRole() {
		t.Errorf("message metadata mutated: %q (%v)", shown.GetText(), shown.GetRole())
	}
	for _, call := range message.GetToolCalls() {
		if call.GetShown() != "" {
			t.Errorf("input call %s Shown mutated to %q", call.GetId(), call.GetShown())
		}
	}
	unmaskedCalls := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Name: "terminal",
		Arguments: plain}, {Name: "browser_exec", Arguments: unmasked}}}
	if r.Show(nil, unmaskedCalls) != unmaskedCalls {
		t.Error("unmasked calls: Show() unnecessarily cloned message")
	}
	// A tool result goes out with its typed result on a clone, its own text untouched.
	output := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "browser_exec", Text: typedPassword}
	if typedOutput := r.Show(nil, output); typedOutput == output || typedOutput.GetResult() == nil || typedOutput.GetText() != typedPassword ||
		output.GetResult() != nil {
		t.Errorf("tool output: Show() = %v, want a clone with its typed result and the same text, the input unchanged", typedOutput)
	}
	if r.Show(nil, nil) != nil {
		t.Error("Show(nil) != nil")
	}
	stale := &sessionsv1.Message{ToolCalls: []*sessionsv1.ToolCall{{Name: "terminal", Arguments: plain, Shown: "{}"}}}
	cleared := r.Show(nil, stale)
	if cleared == stale || cleared.GetToolCalls()[0].GetShown() != "" {
		t.Errorf("stale Shown not cleared: %q", cleared.GetToolCalls()[0].GetShown())
	}
	if stale.GetToolCalls()[0].GetShown() != "{}" {
		t.Error("input message mutated when clearing stale Shown")
	}
}

// TestToolCallShowsEachToolItRunsAsThatToolShowsIt verifies that tool_call applies target tool Shown filters
// across all supported payload formats, nested tool_call calls, and Shown() unwrapping.
func TestToolCallShowsEachToolItRunsAsThatToolShowsIt(t *testing.T) {
	var r Registry
	r.Register(bridging{host: &r})
	r.Register(declares{{Name: "browser_exec", Shown: hidePassword}, {Name: "terminal"}})
	bridge, ok := r.Def(CallTool)
	if !ok || bridge.Shown == nil {
		t.Fatal("tool_call missing Shown hook")
	}
	cases := []struct{ name, arguments, want string }{
		{"call array", `{"calls": [{"name": "browser_exec", "arguments": {"code": "type_text('Hunter2Correct!')", "timeout_s": 5}}]}`,
			`{"calls":[{"name":"browser_exec","arguments":{"code":"type_text('***')","timeout_s":5}}]}`},
		{"mixed masked and unmasked",
			`{"calls":[{"name":"terminal","arguments":{"command":"echo Hunter2Correct!"}},` +
				`{"name":"browser_exec","arguments":{"code":"Hunter2Correct!"}}]}`,
			`{"calls":[{"name":"terminal","arguments":{"command":"echo Hunter2Correct!"}},{"name":"browser_exec","arguments":{"code":"***"}}]}`},
		{"single call object", `{"calls":{"name":"browser_exec","arguments":{"code":"Hunter2Correct!"}}}`,
			`{"calls":{"name":"browser_exec","arguments":{"code":"***"}}}`},
		{"stringified call array", `{"calls":"[{\"name\": \"browser_exec\", \"arguments\": {\"code\": \"Hunter2Correct!\"}}]"}`,
			`{"calls":"[{\"name\":\"browser_exec\",\"arguments\":{\"code\":\"***\"}}]"}`},
		{"top-level name and arguments", `{"name":"browser_exec","arguments":{"code":"Hunter2Correct!"}}`,
			`{"name":"browser_exec","arguments":{"code":"***"}}`},
		{"stringified arguments", `{"calls":[{"name":"browser_exec","arguments":"{\"code\": \"Hunter2Correct!\"}"}]}`,
			`{"calls":[{"name":"browser_exec","arguments":"{\"code\":\"***\"}"}]}`},
		{"padded tool name", `{"calls":[{"name":" browser_exec ","arguments":{"code":"Hunter2Correct!"}}]}`,
			`{"calls":[{"name":" browser_exec ","arguments":{"code":"***"}}]}`},
		{"non-object arguments", `{"calls":[{"name":"browser_exec","arguments":["Hunter2Correct!"]}]}`,
			`{"calls":[{"name":"browser_exec","arguments":{}}]}`},
		{"invalid json arguments string", `{"calls":[{"name":"browser_exec","arguments":"code=Hunter2Correct!"}]}`,
			`{"calls":[{"name":"browser_exec","arguments":"{}"}]}`},
		{"invalid json calls string", `{"calls":"browser_exec Hunter2Correct!"}`, `{"calls":"[]"}`},
		{"nested tool_call",
			`{"calls":[{"name":"tool_call","arguments":{"calls":[{"name":"browser_exec","arguments":{"code":"Hunter2Correct!"}}]}}]}`,
			`{"calls":[{"name":"tool_call","arguments":{"calls":[{"name":"browser_exec","arguments":{"code":"***"}}]}}]}`},
		{"unmasked calls preserved verbatim", `{"calls": [{"name": "terminal", "arguments": {"command": "echo Hunter2Correct!"}}]}`,
			`{"calls": [{"name": "terminal", "arguments": {"command": "echo Hunter2Correct!"}}]}`},
		{"non-json payload", `calls: browser_exec Hunter2Correct!`, `{}`},
	}
	for _, c := range cases {
		got := bridge.ShownArguments(nil, c.arguments)
		if got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
		if name, _ := Called(CallTool, c.arguments); name != CallTool {
			if shownName, _ := Called(CallTool, got); shownName != name {
				t.Errorf("%s: Called() on shown = %s, want %s", c.name, shownName, name)
			}
		}
	}
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Uid: "uid-1",
		Name: CallTool, Arguments: `{"calls": [{"name": "browser_exec", "arguments": {"code": "type_text('Hunter2Correct!')"}}]}`}}}
	shown := r.Show(nil, message)
	if want := `{"calls":[{"name":"browser_exec","arguments":{"code":"type_text('***')"}}]}`; shown.GetToolCalls()[0].GetShown() != want {
		t.Fatalf("tool_call Shown = %q, want %q", shown.GetToolCalls()[0].GetShown(), want)
	}
	runs := Shown(shown.GetToolCalls()[0])
	if runs.GetName() != "browser_exec" || runs.GetId() != "call-1" || runs.GetUid() != "uid-1" {
		t.Errorf("unwrapped call = (%s, %s, %s)", runs.GetName(), runs.GetId(), runs.GetUid())
	}
	if runs.GetArguments() != `{"code":"type_text('Hunter2Correct!')"}` {
		t.Errorf("unwrapped Arguments = %s", runs.GetArguments())
	}
	if runs.GetShown() != `{"code":"type_text('***')"}` {
		t.Errorf("unwrapped Shown = %q", runs.GetShown())
	}
}

// TestBlankGlyphMatchesFillerSet checks blankGlyph, for every rune, against an explicit set of the zero-width fillers, variation
// selectors and supplementary variation selectors.
func TestBlankGlyphMatchesFillerSet(t *testing.T) {
	want := map[rune]bool{}
	for _, r := range "͏ᅟᅠ឴឵᠋᠌᠍᠏⠀ㅤﾠ" {
		want[r] = true
	}
	for r := rune(0xfe00); r < 0xfe10; r++ {
		want[r] = true
	}
	for r := rune(0xe0100); r < 0xe01f0; r++ {
		want[r] = true
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if got := blankGlyph(r); got != want[r] {
			t.Fatalf("blankGlyph(%U) = %v, want %v", r, got, want[r])
		}
	}
}
