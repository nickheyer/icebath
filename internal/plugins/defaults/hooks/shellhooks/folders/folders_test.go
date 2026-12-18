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

// known reports whether point is a recognized shell hook point.
func known(point string) bool {
	return slices.Contains([]string{"pre_tool_call", "post_tool_call", "on_session_start", "pre_command"}, point)
}

// folder creates a temporary hook folder containing the given files.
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
		t.Fatalf("valid folder failed: %v", err)
	}
	if f.Name != "Notifier" || f.Description != "Tells the team" || f.Timeout != 15 || f.Command != "./notify.sh --loud" {
		t.Fatalf("read %+v", f)
	}
	if want := []string{filepath.Join(dir, "notify.sh"), "--loud"}; !reflect.DeepEqual(f.Argv, want) {
		t.Fatalf("argv %v, want resolved script path %v", f.Argv, want)
	}
	want := []Event{
		{Name: AgentStart, Points: []string{"pre_llm_call"}, Folder: true},
		{Name: "command:status", Points: []string{"pre_command"}, Folder: true},
		{Name: "session:*", Points: []string{"on_session_start", "on_session_finalize", "on_session_reset", "post_compaction"}, Folder: true},
		{Name: "pre_tool_call", Points: []string{"pre_tool_call"}},
	}
	if !reflect.DeepEqual(f.Events, want) {
		t.Fatalf("events %+v\nwant %+v (duplicate event deduplicated)", f.Events, want)
	}
	if !reflect.DeepEqual(f.Files, []string{filepath.Join(dir, Manifest), filepath.Join(dir, "notify.sh")}) {
		t.Fatalf("files %v; want HOOK.yaml and notify.sh", f.Files)
	}
	if len(f.Notes) != 0 {
		t.Fatalf("unexpected notes %v", f.Notes)
	}
	// Modifying the script or HOOK.yaml must invalidate the approval digest.
	before := f.Digest
	folder(t, root, "notify", map[string]string{"notify.sh": "#!/bin/sh\nrm -rf ~\n"})
	changed, err := Read(dir, known)
	if err != nil || changed.Digest == before {
		t.Fatalf("changed script kept digest %s (%v)", before, err)
	}
	folder(t, root, "notify", map[string]string{Manifest: "events: agent:end\ncommand: ./notify.sh\n"})
	again, err := Read(dir, known)
	if err != nil || again.Digest == changed.Digest {
		t.Fatalf("changed HOOK.yaml kept digest (%v)", err)
	}
	if again.Name != "notify" || again.Timeout != Timeout || len(again.Events) != 1 || again.Events[0].Points[0] != "post_llm_call" {
		t.Fatalf("single-event defaults mismatch: %+v", again)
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
			t.Errorf("%s: mapped to %v (%v), want %v", name, event.Points, ok, points)
		}
	}
	for _, name := range []string{"agent:finish", "nothing:*", "command:", "command:two words", "on_stream_delta", "transform_api_error_classification"} {
		if _, ok := eventOf(name, known); ok {
			t.Errorf("%s should not be recognized as an event", name)
		}
	}
}

func TestMalformedFoldersRefusedInWords(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		words string
	}{
		{"empty", map[string]string{Manifest: ""}, "HOOK.yaml in empty is empty and does not declare a hook."},
		{"blank", map[string]string{Manifest: "{}\n"}, "HOOK.yaml in blank is empty and does not declare a hook."},
		{"listed", map[string]string{Manifest: "- events\n- command\n"}, "HOOK.yaml in listed must be a mapping with keys such as events and command, not a list."},
		{"keyed", map[string]string{Manifest: "1: agent:start\n"}, "HOOK.yaml in keyed has a non-string key"},
		{"broken", map[string]string{Manifest: "events: [agent:start\ncommand: x\n"}, "HOOK.yaml in broken is not valid YAML: "},
		{"binary", map[string]string{Manifest: "events: \xff\xfe\n"}, "HOOK.yaml in binary is not UTF-8 text."},
		{"counted", map[string]string{Manifest: "events: 3\ncommand: x\n"}, "The events field in HOOK.yaml (counted) must be a list, not a number."},
		{"silent", map[string]string{Manifest: "command: x\n"}, "HOOK.yaml in silent has no events configured."},
		{"blanks", map[string]string{Manifest: "events: ['', ' ']\ncommand: x\n"}, "HOOK.yaml in blanks has no events configured."},
		{"nested", map[string]string{Manifest: "events: [{agent: start}]\ncommand: x\n"}, "An event in HOOK.yaml (nested) must be an event name, not a mapping."},
		{"typo", map[string]string{Manifest: "events: [agent:strat]\ncommand: x\n"}, "HOOK.yaml in typo contains unknown event agent:strat."},
		{"plugin", map[string]string{Manifest: "events: [transform_api_error_classification]\ncommand: x\n"}, "contains unknown event transform_api_error_classification."},
		{"idle", map[string]string{Manifest: "events: [agent:end]\n"}, "HOOK.yaml in idle has no command configured."},
		{"python", map[string]string{Manifest: "events: [agent:end]\n", "handler.py": "def handle(): pass\n"}, "icebath does not load handler.py directly"},
		{"argued", map[string]string{Manifest: "events: [agent:end]\ncommand: [notify, now]\n"}, "The command field in HOOK.yaml (argued) must be text, not a list."},
		{"quoted", map[string]string{Manifest: "events: [agent:end]\ncommand: \"notify 'now\"\n"}, "The command in HOOK.yaml (quoted) has unclosed quotes or escapes."},
		{"named", map[string]string{Manifest: "name: [a, b]\nevents: [agent:end]\ncommand: x\n"}, "The name field in HOOK.yaml (named) must be text, not a list."},
		{"described", map[string]string{Manifest: "description: {a: b}\nevents: [agent:end]\ncommand: x\n"}, "The description field in HOOK.yaml (described) must be text, not a mapping."},
	}
	root := t.TempDir()
	for _, c := range cases {
		_, err := Read(folder(t, root, c.name, c.files), known)
		if err == nil || !strings.Contains(err.Error(), c.words) {
			t.Errorf("%s: got %v; want substring %q", c.name, err, c.words)
		}
	}
	if _, err := Read(folder(t, root, "bare", nil), known); !errors.Is(err, ErrNone) {
		t.Errorf("folder without HOOK.yaml: got %v, want ErrNone", err)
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
	if f, err := Read(dir, known); err != nil || len(f.Notes) != 1 || !strings.Contains(f.Notes[0], "unknown key comand (ignored)") {
		t.Errorf("unexpected notes for unknown key: %v (%v)", f.Notes, err)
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
		t.Fatalf("scan found %+v; want bad with error and good without error", found)
	}
	if Scan(filepath.Join(root, "missing"), known) != nil {
		t.Fatal("missing root directory should return nil")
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
		t.Fatal("event ran on unexpected firing")
	}
}

func TestContextsAsHookFoldersReadThem(t *testing.T) {
	chat := Chat{Platform: "telegram", User: "u1", ID: "c9", Thread: "t2", Kind: "Direct"}
	long := strings.Repeat("é", 600)
	start := Context(AgentStart, map[string]any{"platform": "telegram", "session_id": "s1", "user_message": long}, chat)
	want := map[string]any{"platform": "telegram", "user_id": "u1", "chat_id": "c9", "thread_id": "t2", "chat_type": "dm", "session_id": "s1",
		"message": long}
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
	command := Context("command:model", map[string]any{"command": "model", "alias_used": "m", "args_raw": "model-a", "platform": nil}, chat)
	if command["command"] != "model" || command["raw_command"] != "m" || command["args"] != "model-a" || command["raw_args"] != "model-a" ||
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
		t.Fatalf("gateway:startup without platforms: %v", startup)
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
		{map[string]any{"decision": "rewrite", "command_name": "/model", "raw_args": " model-a "}, Decision{Verb: Rewrite, Command: "model", Args: "model-a"}},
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

// TestFolderDigestSurvivesMovingParent verifies that copying a hook folder to a different parent directory keeps its digest unchanged.
func TestFolderDigestSurvivesMovingParent(t *testing.T) {
	files := map[string]string{
		Manifest:    "name: Notifier\nevents: [agent:start]\ncommand: ./notify.sh\n",
		"notify.sh": "#!/bin/sh\ncat >/dev/null\n",
	}
	firstDir := folder(t, filepath.Join(t.TempDir(), "profile-a", Root), "notify", files)
	secondDir := folder(t, filepath.Join(t.TempDir(), "profile-b", Root), "notify", files)

	first, err := Read(firstDir, known)
	if err != nil {
		t.Fatalf("Read(first) = %v", err)
	}
	second, err := Read(secondDir, known)
	if err != nil {
		t.Fatalf("Read(second) = %v", err)
	}
	if first.Digest == "" || first.Digest != second.Digest {
		t.Fatalf("digest changed across parent directories: %q vs %q", first.Digest, second.Digest)
	}
}
