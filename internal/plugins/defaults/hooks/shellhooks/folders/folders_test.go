package folders

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Hook points a shell hook may run on, as the shellhooks plugin answers known with them
func known(point string) bool {
	return slices.Contains([]string{"pre_tool_call", "post_tool_call", "on_session_start", "pre_command"}, point)
}

// A folder of hook folders with a folder of the name holding the files given, by name
func folder(t *testing.T, root, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for file, text := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestFolderReadIntoWhatRunsOnWhichEvent(t *testing.T) {
	root := t.TempDir()
	dir := folder(t, root, "notify", map[string]string{
		Manifest: "name: Notifier\ndescription: Tells the team\nevents:\n  - agent:start\n  - command:status\n  - session:*\n  - pre_tool_call\n" +
			"  - agent:start\ncommand: ./notify.sh --loud\ntimeout: 15\n",
		"notify.sh": "#!/bin/sh\ncat >/dev/null\n",
	})
	f, err := Read(dir, known)
	if err != nil {
		t.Fatalf("a whole folder was refused: %v", err)
	}
	if f.Name != "Notifier" || f.Description != "Tells the team" || f.Timeout != 15 || f.Command != "./notify.sh --loud" {
		t.Fatalf("read %+v", f)
	}
	if want := []string{filepath.Join(dir, "notify.sh"), "--loud"}; !reflect.DeepEqual(f.Argv, want) {
		t.Fatalf("argv %v, want the script of the folder made whole: %v", f.Argv, want)
	}
	want := []Event{
		{Name: AgentStart, Points: []string{"pre_llm_call"}, Folder: true},
		{Name: "command:status", Points: []string{"pre_command"}, Folder: true},
		{Name: "session:*", Points: []string{"on_session_start", "on_session_finalize", "on_session_reset", "post_compaction"}, Folder: true},
		{Name: "pre_tool_call", Points: []string{"pre_tool_call"}},
	}
	if !reflect.DeepEqual(f.Events, want) {
		t.Fatalf("events %+v\nwant %+v (an event named twice is heard once)", f.Events, want)
	}
	if !reflect.DeepEqual(f.Files, []string{filepath.Join(dir, Manifest), filepath.Join(dir, "notify.sh")}) {
		t.Fatalf("files %v; want HOOK.yaml and the script", f.Files)
	}
	if len(f.Notes) != 0 {
		t.Fatalf("notes %v of a folder read as written", f.Notes)
	}
	// A change of the script, then of HOOK.yaml, asks for consent again
	before := f.Digest
	folder(t, root, "notify", map[string]string{"notify.sh": "#!/bin/sh\nrm -rf ~\n"})
	changed, err := Read(dir, known)
	if err != nil || changed.Digest == before {
		t.Fatalf("a changed script kept the digest %s (%v)", before, err)
	}
	folder(t, root, "notify", map[string]string{Manifest: "events: agent:end\ncommand: ./notify.sh\n"})
	again, err := Read(dir, known)
	if err != nil || again.Digest == changed.Digest {
		t.Fatalf("a changed HOOK.yaml kept the digest (%v)", err)
	}
	if again.Name != "notify" || again.Timeout != Timeout || len(again.Events) != 1 || again.Events[0].Points[0] != "post_llm_call" {
		t.Fatalf("one event as text, no name, no timeout: %+v", again)
	}
}

func TestEveryEventIsHeardOnItsPoint(t *testing.T) {
	cases := map[string][]string{
		GatewayStartup:   {"on_gateway_startup"},
		SessionStart:     {"on_session_start"},
		SessionEnd:       {"on_session_finalize"},
		SessionReset:     {"on_session_reset"},
		AgentStart:       {"pre_llm_call"},
		AgentStep:        {"pre_api_request"},
		AgentEnd:         {"post_llm_call"},
		ReactionAdded:    {"gateway_platform_event"},
		ReactionRemoved:  {"gateway_platform_event"},
		SessionCompress:  {"post_compaction"},
		AccountExhausted: {"on_account_exhausted"},
		"command:model":  {"pre_command"},
		"command:*":      {"pre_command"},
		"agent:*":        {"pre_llm_call", "pre_api_request", "post_llm_call"},
		"reaction:*":     {"gateway_platform_event"},
		"gateway:*":      {"on_gateway_startup"},
		"account:*":      {"on_account_exhausted"},
		"post_tool_call": {"post_tool_call"},
	}
	for name, points := range cases {
		event, ok := eventOf(name, known)
		if !ok || !reflect.DeepEqual(event.Points, points) {
			t.Errorf("%s: heard on %v (%v), want %v", name, event.Points, ok, points)
		}
	}
	for _, name := range []string{"agent:finish", "nothing:*", "command:", "command:two words", "on_stream_delta", "transform_api_error_classification"} {
		if _, ok := eventOf(name, known); ok {
			t.Errorf("%s was taken as an event", name)
		}
	}
}

func TestMalformedFoldersRefusedInWords(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		words string
	}{
		{"empty", map[string]string{Manifest: ""}, "HOOK.yaml of empty is empty, so it declares no hook."},
		{"blank", map[string]string{Manifest: "{}\n"}, "HOOK.yaml of blank is empty, so it declares no hook."},
		{"listed", map[string]string{Manifest: "- events\n- command\n"}, "HOOK.yaml of listed is a list, where keys such as events and command were expected."},
		{"keyed", map[string]string{Manifest: "1: agent:start\n"}, "HOOK.yaml of keyed has a key that is no name"},
		{"broken", map[string]string{Manifest: "events: [agent:start\ncommand: x\n"}, "HOOK.yaml of broken does not read as YAML: "},
		{"binary", map[string]string{Manifest: "events: \xff\xfe\n"}, "HOOK.yaml of binary is not text in UTF-8."},
		{"counted", map[string]string{Manifest: "events: 3\ncommand: x\n"}, "The events in HOOK.yaml of counted are a number, where a list was expected."},
		{"silent", map[string]string{Manifest: "command: x\n"}, "HOOK.yaml of silent names no events, so its command never runs."},
		{"blanks", map[string]string{Manifest: "events: ['', ' ']\ncommand: x\n"}, "HOOK.yaml of blanks names no events, so its command never runs."},
		{"nested", map[string]string{Manifest: "events: [{agent: start}]\ncommand: x\n"}, "An event in HOOK.yaml of nested is a mapping, where the name of an event was expected."},
		{"typo", map[string]string{Manifest: "events: [agent:strat]\ncommand: x\n"}, "HOOK.yaml of typo names the event agent:strat, which is no event a hook runs on."},
		{"plugin", map[string]string{Manifest: "events: [transform_api_error_classification]\ncommand: x\n"}, "names the event transform_api_error_classification, which is no event a hook runs on."},
		{"idle", map[string]string{Manifest: "events: [agent:end]\n"}, "HOOK.yaml of idle names no command, so nothing runs on its events."},
		{"python", map[string]string{Manifest: "events: [agent:end]\n", "handler.py": "def handle(): pass\n"}, "Its handler.py is Python source, which icebath does not load"},
		{"argued", map[string]string{Manifest: "events: [agent:end]\ncommand: [notify, now]\n"}, "The command in HOOK.yaml of argued is a list, where text was expected."},
		{"quoted", map[string]string{Manifest: "events: [agent:end]\ncommand: \"notify 'now\"\n"}, "The command in HOOK.yaml of quoted can't be read, because its quotes or escapes are not closed."},
		{"named", map[string]string{Manifest: "name: [a, b]\nevents: [agent:end]\ncommand: x\n"}, "The name in HOOK.yaml of named is a list, where text was expected."},
		{"described", map[string]string{Manifest: "description: {a: b}\nevents: [agent:end]\ncommand: x\n"}, "The description in HOOK.yaml of described is a mapping, where text was expected."},
	}
	root := t.TempDir()
	for _, c := range cases {
		_, err := Read(folder(t, root, c.name, c.files), known)
		if err == nil || !strings.Contains(err.Error(), c.words) {
			t.Errorf("%s: refused with %v; want words with %q", c.name, err, c.words)
		}
	}
	if _, err := Read(folder(t, root, "bare", nil), known); !errors.Is(err, ErrNone) {
		t.Errorf("a folder with no HOOK.yaml: %v, want ErrNone", err)
	}
}

func TestTimeoutsReadAsAlphaReadsThem(t *testing.T) {
	cases := []struct {
		written string
		seconds int
		noted   bool
	}{{"90", 90, false}, {"'45'", 45, false}, {"12.7", 12, false}, {"0", Timeout, true}, {"-3", Timeout, true}, {"true", Timeout, true},
		{"soon", Timeout, true}, {"1000", MaxTimeout, true}, {"[1]", Timeout, true}}
	root := t.TempDir()
	for i, c := range cases {
		dir := folder(t, root, "t"+string(rune('a'+i)), map[string]string{Manifest: "events: [agent:end]\ncommand: x\ntimeout: " + c.written + "\n"})
		f, err := Read(dir, known)
		if err != nil || f.Timeout != c.seconds || (len(f.Notes) > 0) != c.noted {
			t.Errorf("timeout %s: %d seconds, notes %v (%v); want %d, noted %v", c.written, f.Timeout, f.Notes, err, c.seconds, c.noted)
		}
	}
	dir := folder(t, root, "extra", map[string]string{Manifest: "events: [agent:end]\ncommand: x\ncomand: y\n"})
	if f, err := Read(dir, known); err != nil || len(f.Notes) != 1 || !strings.Contains(f.Notes[0], "the key comand, which icebath does not read") {
		t.Errorf("a key icebath does not read: notes %v (%v)", f.Notes, err)
	}
}

func TestScanFindsFoldersWithHookYaml(t *testing.T) {
	root := t.TempDir()
	folder(t, root, "good", map[string]string{Manifest: "events: [agent:end]\ncommand: x\n"})
	folder(t, root, "bad", map[string]string{Manifest: "events: 3\n"})
	folder(t, root, "plain", map[string]string{"README": "no hook here"})
	if err := os.WriteFile(filepath.Join(root, "loose.yaml"), []byte("events: [agent:end]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	found := Scan(root, known)
	if len(found) != 2 || found[0].Base != "bad" || found[0].Err == nil || found[1].Base != "good" || found[1].Err != nil {
		t.Fatalf("scan found %+v; want bad refused and good read, nothing else", found)
	}
	if Scan(filepath.Join(root, "missing"), known) != nil {
		t.Fatal("a folder that is not there holds hook folders")
	}
}

func TestFiringsOfPointsAreTheirEvents(t *testing.T) {
	cases := []struct {
		point  string
		fields map[string]any
		event  string
	}{
		{"pre_api_request", map[string]any{"retry_count": 0.0}, AgentStep},
		{"pre_api_request", map[string]any{"retry_count": 2.0}, ""},
		{"pre_command", map[string]any{"command": "model"}, "command:model"},
		{"pre_command", map[string]any{}, ""},
		{"gateway_platform_event", map[string]any{"event_type": "reaction", "payload": map[string]any{"removed": true}}, ReactionRemoved},
		{"gateway_platform_event", map[string]any{"event_type": "reaction", "payload": map[string]any{"removed": false}}, ReactionAdded},
		{"gateway_platform_event", map[string]any{"event_type": "edited"}, ""},
		{"on_session_finalize", nil, SessionEnd},
		{"post_compaction", nil, SessionCompress},
		{"on_account_exhausted", nil, AccountExhausted},
		{"post_tool_call", nil, ""},
	}
	for _, c := range cases {
		event, ok := Fired(c.point, c.fields)
		if event != c.event || ok != (c.event != "") {
			t.Errorf("%s %v fired %q (%v), want %q", c.point, c.fields, event, ok, c.event)
		}
	}
	every, _ := eventOf("agent:*", known)
	exact, _ := eventOf("command:model", known)
	point, _ := eventOf("pre_tool_call", known)
	if !every.Runs(AgentStep) || every.Runs(SessionStart) || !exact.Runs("command:model") || exact.Runs("command:help") || point.Runs("pre_tool_call") {
		t.Fatal("an event ran on a firing that is not its own")
	}
}

func TestContextsAsHookFoldersReadThem(t *testing.T) {
	chat := Chat{Platform: "telegram", User: "u1", ID: "c9", Thread: "t2", Kind: "Direct"}
	long := strings.Repeat("é", 600)
	start := Context(AgentStart, map[string]any{"platform": "telegram", "session_id": "s1", "user_message": long}, chat)
	want := map[string]any{"platform": "telegram", "user_id": "u1", "chat_id": "c9", "thread_id": "t2", "chat_type": "dm", "session_id": "s1",
		"message": strings.Repeat("é", 500)}
	if !reflect.DeepEqual(start, want) {
		t.Fatalf("agent:start %v\nwant %v", start, want)
	}
	end := Context(AgentEnd, map[string]any{"platform": "cli", "session_id": "s1", "user_message": "hi", "assistant_response": "hello",
		"model": "m", "provider": "p"}, Chat{})
	if end["response"] != "hello" || end["provider"] != "p" || end["user_id"] != nil || end["chat_type"] != "" {
		t.Fatalf("agent:end %v", end)
	}
	step := Context(AgentStep, map[string]any{"session_id": "s1", "api_call_count": 3.0, "request_messages": []any{
		map[string]any{"role": "user", "content": "go"},
		map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "a", "function": map[string]any{"name": "read_file",
			"arguments": `{"path": "x"}`}}}},
		map[string]any{"role": "tool", "tool_call_id": "a", "content": "body"},
	}}, chat)
	if !reflect.DeepEqual(step["tool_names"], []any{"read_file"}) || step["iteration"] != 3.0 || step["platform"] != "telegram" ||
		!reflect.DeepEqual(step["tools"], []any{map[string]any{"name": "read_file", "result": "body", "arguments": `{"path": "x"}`}}) {
		t.Fatalf("agent:step %v", step)
	}
	command := Context("command:model", map[string]any{"command": "model", "alias_used": "m", "args_raw": "gpt-5", "platform": nil}, chat)
	if command["command"] != "model" || command["raw_command"] != "m" || command["args"] != "gpt-5" || command["raw_args"] != "gpt-5" ||
		command["platform"] != "telegram" {
		t.Fatalf("command:model %v", command)
	}
	compress := Context(SessionCompress, map[string]any{"session_id": "s2", "old_session_id": "", "compression_count": 2.0, "kind": "summarize"}, chat)
	if compress["old_session_id"] != "s2" || compress["in_place"] != true || compress["compression_count"] != 2.0 {
		t.Fatalf("session:compress %v", compress)
	}
	reaction := Context(ReactionRemoved, map[string]any{"platform": "slack", "payload": map[string]any{"emojis": []any{"👍"}, "user_id": "u3",
		"chat_id": "c", "message_id": "m"}}, Chat{})
	if reaction["event_name"] != ReactionRemoved || reaction["reaction"] != "👍" || reaction["user_id"] != "u3" {
		t.Fatalf("reaction:removed %v", reaction)
	}
	startup := Context(GatewayStartup, map[string]any{}, Chat{})
	if !reflect.DeepEqual(startup, map[string]any{"platforms": []any{}}) {
		t.Fatalf("gateway:startup with no apps %v", startup)
	}
}

func TestCommandAnswers(t *testing.T) {
	cases := []struct {
		answer map[string]any
		want   Decision
	}{
		{map[string]any{"decision": "deny", "message": "not now"}, Decision{Verb: Deny, Message: "not now"}},
		{map[string]any{"decision": " Deny "}, Decision{Verb: Deny}},
		{map[string]any{"decision": "handled", "message": "done"}, Decision{Verb: Handled, Message: "done"}},
		{map[string]any{"decision": "rewrite", "command_name": "/model", "raw_args": " gpt-5 "}, Decision{Verb: Rewrite, Command: "model", Args: "gpt-5"}},
		{map[string]any{"decision": "rewrite"}, Decision{}},
		{map[string]any{"decision": "allow"}, Decision{}},
		{map[string]any{}, Decision{}},
	}
	for _, c := range cases {
		if got := Decide(c.answer); got != c.want {
			t.Errorf("%v decided %+v, want %+v", c.answer, got, c.want)
		}
	}
}
