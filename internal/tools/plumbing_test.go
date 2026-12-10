package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// A tool_call whose arguments run the entries, each a name and its arguments as written
func batch(id string, entries ...string) *sessionsv1.ToolCall {
	return &sessionsv1.ToolCall{Id: id, Uid: "uid-" + id, Name: CallTool, Shown: "shown", Arguments: `{"calls":[` + strings.Join(entries, ",") + `]}`}
}

// The entries one call of a split runs
func entriesOf(t *testing.T, call *sessionsv1.ToolCall) []string {
	t.Helper()
	var args struct {
		Calls []json.RawMessage `json:"calls"`
	}
	if err := json.Unmarshal([]byte(call.GetArguments()), &args); err != nil {
		t.Fatalf("a split call's arguments are no object: %s", call.GetArguments())
	}
	out := make([]string, len(args.Calls))
	for i, entry := range args.Calls {
		out[i] = string(entry)
	}
	return out
}

// A tool_call of 2 to MostCalls entries splits into one call per entry in order: the first keeps the call's id and uid, every other gets
// an id made from the call's id, its arguments and its place, the same every time; numbers stay as written, and the reply's own call is
// never changed (upstream tool_call_batches.py, test_local_tool_batches.py)
func TestExpandSplitsABatchIntoOneCallPerEntry(t *testing.T) {
	t.Parallel()
	read := `{"name":"read","arguments":{"path":"alpha","limit":1.50}}`
	list := `{"name":"list","arguments":{}}`
	call := batch("call_1", read, list)
	original := call.GetArguments()
	plain := &sessionsv1.ToolCall{Id: "call_0", Name: "read_file", Arguments: `{"path":"x"}`}
	expanded, split := Expand([]*sessionsv1.ToolCall{plain, call})
	if len(expanded) != 3 || expanded[0] != plain || call.GetArguments() != original {
		t.Fatalf("the reply's calls became %v", expanded)
	}
	first, second := expanded[1], expanded[2]
	if first.GetId() != "call_1" || first.GetUid() != "uid-call_1" || first.GetShown() != "" || first.GetName() != CallTool {
		t.Fatalf("the first entry's call is %v", first)
	}
	if got := entriesOf(t, first); len(got) != 1 || !strings.Contains(got[0], `"limit":1.50`) || !strings.Contains(got[0], `"name":"read"`) {
		t.Fatalf("the first entry runs %v", got)
	}
	if got := entriesOf(t, second); len(got) != 1 || !strings.Contains(got[0], `"name":"list"`) {
		t.Fatalf("the second entry runs %v", got)
	}
	if !strings.HasPrefix(second.GetId(), "call_") || len(second.GetId()) != len("call_")+12 || second.GetId() == first.GetId() || second.GetUid() != "" {
		t.Fatalf("the second entry's call is %v", second)
	}
	if children := split["call_1"]; len(children) != 2 || children[0] != first || children[1] != second {
		t.Fatalf("the split calls by id are %v", split)
	}
	again, _ := Expand([]*sessionsv1.ToolCall{batch("call_1", read, list)})
	if again[1].GetId() != second.GetId() {
		t.Fatalf("the same split made the id %s, then %s", second.GetId(), again[1].GetId())
	}
	other, _ := Expand([]*sessionsv1.ToolCall{batch("call_1", read, `{"name":"list","arguments":{"all":true}}`)})
	if other[1].GetId() == second.GetId() {
		t.Fatal("other arguments made the same id")
	}
	// A composite id splits under the half a result pairs on
	if _, split := Expand([]*sessionsv1.ToolCall{batch("call_9|item_9", read, list)}); len(split["call_9"]) != 2 {
		t.Fatalf("a composite id splits under %v", split)
	}
}

// A tool_call that runs one entry, more than the limit, or entries that can't be read is kept whole, for the dispatcher to answer
func TestExpandKeepsWholeWhatItCannotSplit(t *testing.T) {
	t.Parallel()
	entry := `{"name":"read","arguments":{"path":"alpha"}}`
	many := make([]string, toolsearch.MostCalls+1)
	for i := range many {
		many[i] = entry
	}
	for name, call := range map[string]*sessionsv1.ToolCall{
		"one entry":          batch("c", entry),
		"past the limit":     batch("c", many...),
		"an entry no object": batch("c", entry, `{}`),
		"no calls":           {Id: "c", Name: CallTool, Arguments: `{"calls":[]}`},
		"no json":            {Id: "c", Name: CallTool, Arguments: `calls`},
	} {
		original := call.GetArguments()
		expanded, split := Expand([]*sessionsv1.ToolCall{call})
		if len(expanded) != 1 || expanded[0] != call || call.GetArguments() != original || len(split) != 0 {
			t.Errorf("%s became %v", name, expanded)
		}
	}
	if expanded, _ := Expand([]*sessionsv1.ToolCall{batch("c", many[:toolsearch.MostCalls]...)}); len(expanded) != toolsearch.MostCalls {
		t.Fatalf("a batch at the limit became %d calls", len(expanded))
	}
}

// A reply whose calls share an id gets each later one renamed with the first free _d suffix, the item half of a composite id kept
func TestExpandRenamesRepeatedIDs(t *testing.T) {
	t.Parallel()
	calls := []*sessionsv1.ToolCall{
		{Id: "a", Name: "read_file"}, {Id: "a", Name: "read_file"}, {Id: "a_d2", Name: "read_file"}, {Id: "a|item", Name: "read_file"},
		{Id: "", Name: "read_file"}, {Id: "", Name: "read_file"}, {Id: " b ", Name: "read_file"}, {Id: "b", Name: "read_file"},
	}
	expanded, _ := Expand(calls)
	var ids []string
	for _, call := range expanded {
		ids = append(ids, call.GetId())
	}
	if want := []string{"a", "a_d2", "a_d2_d2", "a_d3|item", "", "", " b ", "b_d2"}; !slices.Equal(ids, want) {
		t.Fatalf("the ids are %q, want %q", ids, want)
	}
}

// A refusal before a call ran is the guardrail mark, or for a tool that runs commands the envelope of a command a guard or the approvals
// blocked or held for approval; a command that ran and failed, an error and a hook's block are none
func TestRefusedReadsOnlyARefusalBeforeTheCallRan(t *testing.T) {
	t.Parallel()
	runs, other := Def{Runs: RunsCommands}, Def{}
	envelope := func(code int, status string) string {
		return JSON(map[string]any{"output": "", "exit_code": code, "error": "BLOCKED: no.", "status": status})
	}
	for _, c := range []struct {
		name   string
		def    Def
		result string
		want   bool
	}{
		{"the guardrail mark", other, `{"guardrail_refusal":true,"error":"stopped"}`, true},
		{"the mark as text", other, `{"guardrail_refusal":"true"}`, false},
		{"an approvals block", runs, envelope(-1, "blocked"), true},
		{"a guard's block", runs, envelope(1, "blocked"), true},
		{"a command waiting on approval", runs, envelope(-1, "pending_approval"), true},
		{"the pending mark", runs, JSON(map[string]any{"output": "", "exit_code": -1, "error": "waiting", "approval_pending": true}), true},
		{"a block on a tool that runs no commands", other, envelope(-1, "blocked"), false},
		{"a command that ran and failed", runs, JSON(map[string]any{"output": "boom", "exit_code": 1, "error": "x", "status": "error"}), false},
		{"an exit other than a refusal's", runs, envelope(2, "blocked"), false},
		{"an error status", runs, envelope(-1, "error"), false},
		{"no error", runs, JSON(map[string]any{"output": "", "exit_code": -1, "status": "blocked"}), false},
		{"text", runs, "BLOCKED: no.", false},
		{"a huge envelope", runs, strings.Replace(envelope(-1, "blocked"), `"error":"BLOCKED: no."`, `"error":"`+strings.Repeat("x", refusalChars)+`"`, 1),
			false},
	} {
		if got := Refused(c.def, c.result); got != c.want {
			t.Errorf("%s is refused: %v", c.name, got)
		}
	}
}

// A pruned result's original is archived byte for byte and the pruned line points at it, before the skill safety rule; a line that holds
// the whole text, one already pointing at its archive, and a call that read an archive are not written again; an archive that cannot be
// written puts the result back whole; DiscardArchives removes what an uncommitted prune wrote
func TestArchivePrunedKeepsEveryOriginalOnDisk(t *testing.T) {
	cfg := spillSettings(t)
	body := `{"rows":[` + strings.Repeat(`"a row of output",`, 200) + `"end"]}`
	call := func(id, name, args string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: id, Name: name, Arguments: args}}}
	}
	result := func(id, text string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: id, Text: text}
	}
	original := []*sessionsv1.Message{
		call("c1", "search", `{}`), result("c1", body),
		call("c2", "search", `{}`), result("c2", "short"),
		call("c3", "search", `{}`), result("c3", body+" plain"),
	}
	pruned := []*sessionsv1.Message{
		original[0], result("c1", "[search: 201 rows]"),
		original[2], result("c2", "short"),
		original[4], result("c3", "[search: pruned]\n\n## Skill Safety Rule\nkeep it safe"),
	}
	rows, written, reverted := ArchivePruned(cfg, "s1", original, pruned)
	if len(written) != 2 || reverted != 0 {
		t.Fatalf("the prune wrote %v and put back %d", written, reverted)
	}
	for i, path := range written {
		data, err := os.ReadFile(path)
		want := []string{body, body + " plain"}[i]
		if err != nil || string(data) != want {
			t.Fatalf("the archive %s holds %q: %v", path, data, err)
		}
	}
	if !strings.HasSuffix(written[0], ".json") || !strings.HasSuffix(written[1], ".txt") {
		t.Fatalf("the archives are named %v", written)
	}
	if line := rows[1].GetSent(); line != "[search: 201 rows]"+pointerLead+filepath.ToSlash(written[0]) || !ArchivePointer(line) {
		t.Fatalf("the pruned line reads %q", line)
	}
	if line := rows[5].GetSent(); !strings.HasPrefix(line, "[search: pruned]"+pointerLead+filepath.ToSlash(written[1])+"\n\n## Skill Safety Rule\n") {
		t.Fatalf("the pointer does not go before the safety rule: %q", line)
	}
	if rows[3] != pruned[3] {
		t.Fatal("a result the prune did not change was archived")
	}
	// A pointer line is never archived again, and a read of an archive points at it again
	again, more, _ := ArchivePruned(cfg, "s1", []*sessionsv1.Message{original[0], rows[1]}, []*sessionsv1.Message{original[0], result("c1", "[gone]")})
	if len(more) != 0 || again[1].GetText() != "[gone]" {
		t.Fatalf("a pointer line was archived again: %v", more)
	}
	readBack := []*sessionsv1.Message{call("r1", "read_file", JSON(map[string]any{"path": written[0]})), result("r1", body)}
	pointedRows, none, _ := ArchivePruned(cfg, "s1", readBack, []*sessionsv1.Message{readBack[0], result("r1", "[read]")})
	if len(none) != 0 || !strings.Contains(pointedRows[1].GetSent(), pointerLead) ||
		!strings.HasSuffix(pointedRows[1].GetSent(), filepath.Base(written[0])) {
		t.Fatalf("a read of an archive wrote %v and points %q", none, pointedRows[1].GetSent())
	}
	DiscardArchives(append(written, filepath.Join(t.TempDir(), "absent.txt")))
	for _, path := range written {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s stays after the prune was discarded", path)
		}
	}
	// No folder to write in puts the result back whole
	folder := archiveFolder(cfg, PrunedDir)
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(folder), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(folder, []byte("taken"), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, written, reverted = ArchivePruned(cfg, "s1", original[:2], pruned[:2])
	if reverted != 1 || len(written) != 0 || rows[1] != original[1] {
		t.Fatalf("an archive that could not be written left %v, put back %d", rows[1], reverted)
	}
}

// A note goes to every listener in the order they were added, with every value held for the profile masked; a stopped listener hears
// nothing more, and an empty note reaches the listeners as the withdrawal of its key
func TestAnnounceTellsEveryListenerInOrderWithSecretsMasked(t *testing.T) {
	host := &Registry{}
	nested := host
	type note struct{ profile, key, text string }
	var heard []string
	var notes []note
	stopFirst := nested.Hear(func(profile, key, text string) {
		heard = append(heard, "first")
		notes = append(notes, note{profile, key, text})
	})
	host.Hear(func(string, string, string) { heard = append(heard, "second") })
	nested.Hear(nil)()
	secret := "sk-test-" + strings.Repeat("q", 24)
	redact.Fill("p-w4", secret)
	t.Cleanup(func() { redact.Forget("p-w4") })
	host.Announce("p-w4", "ext:a", "Extension a is live with key "+secret+".")
	if !slices.Equal(heard, []string{"first", "second"}) || len(notes) != 1 || notes[0].profile != "p-w4" || notes[0].key != "ext:a" ||
		strings.Contains(notes[0].text, secret) || !strings.HasPrefix(notes[0].text, "Extension a is live") {
		t.Fatalf("the listeners heard %v: %+v", heard, notes)
	}
	nested.Announce("p-w4", "ext:a", "")
	if len(notes) != 2 || notes[1].text != "" || notes[1].key != "ext:a" {
		t.Fatalf("the withdrawal reached the listeners as %+v", notes)
	}
	stopFirst()
	stopFirst()
	host.Announce("p-w4", "ext:b", "b")
	if len(notes) != 2 || heard[len(heard)-1] != "second" {
		t.Fatalf("a stopped listener heard %+v", notes)
	}
}

// An author read from an untrusted record: control, surrogate, private use and unassigned characters and broken bytes left out, joiners
// kept, cut to MaxAuthorField; hops only from 1 to MaxHops; a bare bot id qualified with the origin; nothing when no id or name is left
func TestCleanAuthorTrustsNothingOfTheRecord(t *testing.T) {
	t.Parallel()
	family := "👨‍👩‍👧"
	author, ok := CleanAuthor(" u1\x00\x1b[31m ", "Ann‮"+family+"\xff", false, 3, "")
	if !ok || author.ID != "u1[31m" || author.Name != "Ann‮"+family || author.Hops != 3 || author.Bot {
		t.Fatalf("the cleaned author is %+v", author)
	}
	for hops, want := range map[int]int{0: 0, -1: 0, MaxHops: MaxHops, MaxHops + 1: 0} {
		if got, _ := CleanAuthor("u", "", false, hops, ""); got.Hops != want {
			t.Errorf("%d hops are kept as %d", hops, got.Hops)
		}
	}
	if got, _ := CleanAuthor("u", strings.Repeat("n", MaxAuthorField+50), false, 0, ""); len([]rune(got.Name)) != MaxAuthorField {
		t.Fatalf("a long name is kept at %d characters", len([]rune(got.Name)))
	}
	if _, ok := CleanAuthor("\x00\x01", "", true, 1, "relay"); ok {
		t.Fatal("an author with nothing left of the id and the name was kept")
	}
	if got, _ := CleanAuthor("bot:work", "Work", true, 1, " box-2 "); got.ID != "bot:box-2/work" || got.Key() != "a2a:bot:box-2/work" {
		t.Fatalf("a bot of another install is %+v", got)
	}
	if got, _ := CleanAuthor("bot:box-1/work", "Work", true, 1, "box-2"); got.ID != "bot:box-1/work" {
		t.Fatalf("a qualified bot id was qualified again: %+v", got)
	}
	if got, _ := CleanAuthor("bot:work", "Work", true, 1, ""); got.ID != "bot:work" {
		t.Fatalf("a bot of this install is %+v", got)
	}
	if BotID("work", "") != "bot:work" || BotID("work", " relay-1 ") != "bot:relay-1/work" {
		t.Fatal("bot ids are not bot:<profile> and bot:<origin>/<profile>")
	}
	if (Author{ID: "u1"}).Key() != "" || (Author{Bot: true}).Key() != "" {
		t.Fatal("a person or a bot with no id has a key")
	}
	if strings.Contains(LocalOrigin(), "/") {
		t.Fatalf("the local origin %q holds a slash", LocalOrigin())
	}
}
