package tools

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Password the snippets of these tests type into a page
const typedPassword = "Hunter2Correct!"

// Registrant of the tools it lists
type declares []Def

func (d declares) Tools() []Def { return d }

// Value with the password masked in every text it holds at any depth, its objects and lists new ones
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

// Shown of a tool that types text into a page, as the browser's is: the password masked wherever its arguments hold it
func hidePassword(_ *config.Config, args map[string]any) map[string]any {
	return withoutPassword(args).(map[string]any)
}

// A tool with Shown shows the arguments as Shown makes them, written back the way the model wrote them: the keys in the order the model
// gave them, each key once with the value the tool receives, and every value Shown left alone spelled as the model spelled it. Arguments
// Shown hides nothing of come back as written, and arguments that are no JSON object, or no JSON at all, show as an object of none
func TestShownArgumentsShowWhatTheToolShows(t *testing.T) {
	exec := Def{Name: "browser_exec", Shown: hidePassword}
	cases := []struct{ name, arguments, want string }{
		{"the typed value masked and the rest as written", `{"code": "fill_input('#p', 'Hunter2Correct!')", "timeout_s": 30}`,
			`{"code":"fill_input('#p', '***')","timeout_s":30}`},
		{"keys in the model's order and values as it spelled them",
			`{"timeout_s":12345678901234567890,"code":"type_text('<b>Hunter2Correct!</b>')","url":"https:\/\/example.com\/login","ratio":1.50}`,
			`{"timeout_s":12345678901234567890,"code":"type_text('<b>***</b>')","url":"https:\/\/example.com\/login","ratio":1.50}`},
		{"values inside objects and lists",
			`{"steps": [{"type": "Hunter2Correct!", "wait": 2.0}, "Hunter2Correct!", [1e3]], "plain": {"b": 1, "a": "x"}}`,
			`{"steps":[{"type":"***","wait":2.0},"***",[1e3]],"plain":{"b":1,"a":"x"}}`},
		{"a key written twice shows once, with the value the tool receives", `{"code":"type_text('Hunter2Correct!')","code":"print(1)"}`,
			`{"code":"print(1)"}`},
		{"a key written twice with nothing to hide", `{"code":"type_text('admin')","code":"print(1)"}`, `{"code":"print(1)"}`},
		{"nothing to hide shows as written", `{"code": "print('hello')",  "timeout_s": 1.0}`, `{"code": "print('hello')",  "timeout_s": 1.0}`},
		{"no arguments, an object of none", ``, `{}`},
		{"a list", `["Hunter2Correct!"]`, `{}`},
		{"text", `"Hunter2Correct!"`, `{}`},
		{"null", `null`, `{}`},
		{"a number", `12`, `{}`},
		{"JSON cut short", `{"code": "type_text('Hunter2Correct!')"`, `{}`},
		{"a second value after the object", `{"code":"print(1)"} {"code":"Hunter2Correct!"}`, `{}`},
		{"a number too large to read", `{"code":"Hunter2Correct!","n":1e400}`, `{}`},
		{"no JSON at all", `code=Hunter2Correct!`, `{}`},
	}
	for _, c := range cases {
		if got := exec.ShownArguments(nil, c.arguments); got != c.want {
			t.Errorf("%s: shown as %s, not %s", c.name, got, c.want)
		}
	}
}

// A tool without Shown shows its arguments exactly as the model wrote them, whatever they are
func TestShownArgumentsOfAToolWithoutShownAreAsWritten(t *testing.T) {
	for _, arguments := range []string{`{"command": "echo Hunter2Correct!"}`, `["Hunter2Correct!"]`, `not json`, ``} {
		if got := (Def{Name: "terminal"}).ShownArguments(nil, arguments); got != arguments {
			t.Errorf("%q shown as %q", arguments, got)
		}
	}
}

// What a Shown does wrong never shows the arguments: one that changes the map it is handed shows the change, one that drops and adds keys
// shows the keys it kept in their order and the new ones after them, and one that fails, gives nothing back or makes what JSON can't hold
// shows an object of none
func TestShownArgumentsNeverLeakThroughAShownThatMisbehaves(t *testing.T) {
	cases := []struct {
		name, arguments, want string
		shown                 func(*config.Config, map[string]any) map[string]any
	}{
		{"changes the map in place", `{"code":"type_text('Hunter2Correct!')","timeout_s":5}`, `{"code":"***","timeout_s":5}`,
			func(_ *config.Config, args map[string]any) map[string]any {
				args["code"] = "***"
				return args
			}},
		{"drops a key and adds two", `{"token":"Hunter2Correct!","code":"print(1)"}`, `{"code":"print(1)","alpha":"x","zeta":1}`,
			func(_ *config.Config, args map[string]any) map[string]any {
				delete(args, "token")
				args["zeta"], args["alpha"] = 1, "x"
				return args
			}},
		{"fails", `{"code":"Hunter2Correct!"}`, `{}`, func(*config.Config, map[string]any) map[string]any { panic("cannot read the snippet") }},
		{"gives nothing back", `{"code":"Hunter2Correct!"}`, `{}`, func(*config.Config, map[string]any) map[string]any { return nil }},
		{"makes what JSON can't hold", `{"code":"Hunter2Correct!"}`, `{}`,
			func(_ *config.Config, args map[string]any) map[string]any {
				args["code"] = func() {}
				return args
			}},
	}
	for _, c := range cases {
		if got := (Def{Name: "browser_exec", Shown: c.shown}).ShownArguments(nil, c.arguments); got != c.want {
			t.Errorf("a Shown that %s: shown as %s, not %s", c.name, got, c.want)
		}
	}
}

// Show sets the arguments a person sees on each call whose tool has Shown and shows something other than the arguments, on a copy of
// the message whose arguments stay as the model wrote them; the message handed in is left as it was. A message none of whose calls hides
// anything is the message itself, and a Shown a call carries that its tool does not give is cleared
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
		t.Fatal("a message whose calls hide something is the message itself")
	}
	want := []string{`{"code":"type_text('***')"}`, "", "", "{}"}
	if len(shown.GetToolCalls()) != len(want) {
		t.Fatalf("%d calls shown, not %d", len(shown.GetToolCalls()), len(want))
	}
	for i, call := range shown.GetToolCalls() {
		if call.GetShown() != want[i] {
			t.Errorf("call %s shows %q, not %q", call.GetId(), call.GetShown(), want[i])
		}
		if kept := message.GetToolCalls()[i]; call.GetArguments() != kept.GetArguments() || call.GetId() != kept.GetId() ||
			call.GetName() != kept.GetName() {
			t.Errorf("call %s became %s %s", kept.GetId(), call.GetName(), call.GetArguments())
		}
	}
	if shown.GetText() != message.GetText() || shown.GetRole() != message.GetRole() {
		t.Errorf("the message became %q of %v", shown.GetText(), shown.GetRole())
	}
	for _, call := range message.GetToolCalls() {
		if call.GetShown() != "" {
			t.Errorf("call %s of the message handed in shows %q", call.GetId(), call.GetShown())
		}
	}
	for name, m := range map[string]*sessionsv1.Message{
		"calls that hide nothing": {Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Name: "terminal", Arguments: plain},
			{Name: "browser_exec", Arguments: unmasked}}},
		"no calls": {Role: sessionsv1.Role_ROLE_TOOL, ToolName: "browser_exec", Text: typedPassword},
	} {
		if r.Show(nil, m) != m {
			t.Errorf("a message with %s was copied", name)
		}
	}
	if r.Show(nil, nil) != nil {
		t.Error("no message shows as one")
	}
	stale := &sessionsv1.Message{ToolCalls: []*sessionsv1.ToolCall{{Name: "terminal", Arguments: plain, Shown: "{}"}}}
	cleared := r.Show(nil, stale)
	if cleared == stale || cleared.GetToolCalls()[0].GetShown() != "" {
		t.Errorf("a Shown the tool does not give stays as %q", cleared.GetToolCalls()[0].GetShown())
	}
	if stale.GetToolCalls()[0].GetShown() != "{}" {
		t.Error("the message handed in was changed")
	}
}

// A tool_call shows each call in it of a tool with Shown as that tool shows its arguments, in every form tool search reads the calls in,
// a tool_call run by a tool_call included, and keeps that form, so tool search reads the shown calls as it reads those written. Text
// that should hold calls but holds no JSON shows as an empty list. A tool_call of one tool shows as a call of that tool whose arguments a
// person sees are the ones the tool shows
func TestToolCallShowsEachToolItRunsAsThatToolShowsIt(t *testing.T) {
	var r Registry
	r.Register(bridging{host: &r})
	r.Register(declares{{Name: "browser_exec", Shown: hidePassword}, {Name: "terminal"}})
	bridge, ok := r.Def(CallTool)
	if !ok || bridge.Shown == nil {
		t.Fatal("tool_call shows the arguments of the tools it runs as the model wrote them")
	}
	cases := []struct{ name, arguments, want string }{
		{"a list of calls", `{"calls": [{"name": "browser_exec", "arguments": {"code": "type_text('Hunter2Correct!')", "timeout_s": 5}}]}`,
			`{"calls":[{"name":"browser_exec","arguments":{"code":"type_text('***')","timeout_s":5}}]}`},
		{"a tool without Shown beside one with it",
			`{"calls":[{"name":"terminal","arguments":{"command":"echo Hunter2Correct!"}},` +
				`{"name":"browser_exec","arguments":{"code":"Hunter2Correct!"}}]}`,
			`{"calls":[{"name":"terminal","arguments":{"command":"echo Hunter2Correct!"}},{"name":"browser_exec","arguments":{"code":"***"}}]}`},
		{"one call in place of a list", `{"calls":{"name":"browser_exec","arguments":{"code":"Hunter2Correct!"}}}`,
			`{"calls":{"name":"browser_exec","arguments":{"code":"***"}}}`},
		{"the list as text", `{"calls":"[{\"name\": \"browser_exec\", \"arguments\": {\"code\": \"Hunter2Correct!\"}}]"}`,
			`{"calls":"[{\"name\":\"browser_exec\",\"arguments\":{\"code\":\"***\"}}]"}`},
		{"a name and arguments with no list", `{"name":"browser_exec","arguments":{"code":"Hunter2Correct!"}}`,
			`{"name":"browser_exec","arguments":{"code":"***"}}`},
		{"the arguments as text", `{"calls":[{"name":"browser_exec","arguments":"{\"code\": \"Hunter2Correct!\"}"}]}`,
			`{"calls":[{"name":"browser_exec","arguments":"{\"code\":\"***\"}"}]}`},
		{"a name with space around it", `{"calls":[{"name":" browser_exec ","arguments":{"code":"Hunter2Correct!"}}]}`,
			`{"calls":[{"name":" browser_exec ","arguments":{"code":"***"}}]}`},
		{"arguments that are no object", `{"calls":[{"name":"browser_exec","arguments":["Hunter2Correct!"]}]}`,
			`{"calls":[{"name":"browser_exec","arguments":{}}]}`},
		{"arguments as text that holds no JSON", `{"calls":[{"name":"browser_exec","arguments":"code=Hunter2Correct!"}]}`,
			`{"calls":[{"name":"browser_exec","arguments":"{}"}]}`},
		{"a list as text that holds no JSON", `{"calls":"browser_exec Hunter2Correct!"}`, `{"calls":"[]"}`},
		{"a tool_call run by a tool_call",
			`{"calls":[{"name":"tool_call","arguments":{"calls":[{"name":"browser_exec","arguments":{"code":"Hunter2Correct!"}}]}}]}`,
			`{"calls":[{"name":"tool_call","arguments":{"calls":[{"name":"browser_exec","arguments":{"code":"***"}}]}}]}`},
		{"calls of tools without Shown, as written", `{"calls": [{"name": "terminal", "arguments": {"command": "echo Hunter2Correct!"}}]}`,
			`{"calls": [{"name": "terminal", "arguments": {"command": "echo Hunter2Correct!"}}]}`},
		{"no JSON at all", `calls: browser_exec Hunter2Correct!`, `{}`},
	}
	for _, c := range cases {
		got := bridge.ShownArguments(nil, c.arguments)
		if got != c.want {
			t.Errorf("%s: shown as %s, not %s", c.name, got, c.want)
		}
		if name, _ := Called(CallTool, c.arguments); name != CallTool {
			if shownName, _ := Called(CallTool, got); shownName != name {
				t.Errorf("%s: tool search reads the shown calls as %s, not %s", c.name, shownName, name)
			}
		}
	}
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Uid: "uid-1",
		Name: CallTool, Arguments: `{"calls": [{"name": "browser_exec", "arguments": {"code": "type_text('Hunter2Correct!')"}}]}`}}}
	shown := r.Show(nil, message)
	if want := `{"calls":[{"name":"browser_exec","arguments":{"code":"type_text('***')"}}]}`; shown.GetToolCalls()[0].GetShown() != want {
		t.Fatalf("the tool_call shows %q, not %q", shown.GetToolCalls()[0].GetShown(), want)
	}
	runs := Shown(shown.GetToolCalls()[0])
	if runs.GetName() != "browser_exec" || runs.GetId() != "call-1" || runs.GetUid() != "uid-1" {
		t.Errorf("the tool_call shows as %s %s %s", runs.GetName(), runs.GetId(), runs.GetUid())
	}
	if runs.GetArguments() != `{"code":"type_text('Hunter2Correct!')"}` {
		t.Errorf("the tool it runs gets %s", runs.GetArguments())
	}
	if runs.GetShown() != `{"code":"type_text('***')"}` {
		t.Errorf("a person sees the tool it runs get %q", runs.GetShown())
	}
}
