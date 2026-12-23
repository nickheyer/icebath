package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

// batch builds a tool_call ToolCall with raw JSON entry payloads.
func batch(id string, entries ...string) *sessionsv1.ToolCall {
	return &sessionsv1.ToolCall{Id: id, Uid: "uid-" + id, Name: CallTool, Shown: "shown", Arguments: `{"calls":[` + strings.Join(entries, ",") + `]}`}
}

// entriesOf decodes the raw JSON entries from a split tool_call.
func entriesOf(t *testing.T, call *sessionsv1.ToolCall) []string {
	t.Helper()
	var args struct {
		Calls []json.RawMessage `json:"calls"`
	}
	if err := json.Unmarshal([]byte(call.GetArguments()), &args); err != nil {
		t.Fatalf("split call arguments are not a JSON object: %s", call.GetArguments())
	}
	out := make([]string, len(args.Calls))
	for i, entry := range args.Calls {
		out[i] = string(entry)
	}
	return out
}

// TestExpandSplitsABatchIntoOneCallPerEntry verifies that Expand splits batches of 2..MostCalls entries in order,
// preserving the first call's ID/UID, generating deterministic IDs for subsequent entries, and preserving raw number formatting.
func TestExpandSplitsABatchIntoOneCallPerEntry(t *testing.T) {
	t.Parallel()
	read := `{"name":"read","arguments":{"path":"alpha","limit":1.50}}`
	list := `{"name":"list","arguments":{}}`
	call := batch("call_1", read, list)
	original := call.GetArguments()
	plain := &sessionsv1.ToolCall{Id: "call_0", Name: "read_file", Arguments: `{"path":"x"}`}
	expanded, split := Expand([]*sessionsv1.ToolCall{plain, call})
	if len(expanded) != 3 || expanded[0] != plain || call.GetArguments() != original {
		t.Fatalf("expanded = %v", expanded)
	}
	first, second := expanded[1], expanded[2]
	if first.GetId() != "call_1" || first.GetUid() != "uid-call_1" || first.GetShown() != "" || first.GetName() != CallTool {
		t.Fatalf("first entry = %v", first)
	}
	if got := entriesOf(t, first); len(got) != 1 || !strings.Contains(got[0], `"limit":1.50`) || !strings.Contains(got[0], `"name":"read"`) {
		t.Fatalf("first entries = %v", got)
	}
	if got := entriesOf(t, second); len(got) != 1 || !strings.Contains(got[0], `"name":"list"`) {
		t.Fatalf("second entries = %v", got)
	}
	if !strings.HasPrefix(second.GetId(), "call_") || len(second.GetId()) != len("call_")+12 || second.GetId() == first.GetId() || second.GetUid() != "" {
		t.Fatalf("second entry = %v", second)
	}
	if children := split["call_1"]; len(children) != 2 || children[0] != first || children[1] != second {
		t.Fatalf("split[call_1] = %v", split)
	}
	again, _ := Expand([]*sessionsv1.ToolCall{batch("call_1", read, list)})
	if again[1].GetId() != second.GetId() {
		t.Fatalf("non-deterministic split ID: %s vs %s", second.GetId(), again[1].GetId())
	}
	other, _ := Expand([]*sessionsv1.ToolCall{batch("call_1", read, `{"name":"list","arguments":{"all":true}}`)})
	if other[1].GetId() == second.GetId() {
		t.Fatal("distinct arguments produced identical split ID")
	}
	// Composite IDs split under their pairing prefix.
	if _, split := Expand([]*sessionsv1.ToolCall{batch("call_9|item_9", read, list)}); len(split["call_9"]) != 2 {
		t.Fatalf("composite ID split = %v", split)
	}
}

// TestExpandKeepsWholeWhatItCannotSplit verifies that single-entry, over-limit, and invalid batches are left unexpanded.
func TestExpandKeepsWholeWhatItCannotSplit(t *testing.T) {
	t.Parallel()
	entry := `{"name":"read","arguments":{"path":"alpha"}}`
	many := make([]string, toolsearch.MostCalls+1)
	for i := range many {
		many[i] = entry
	}
	for name, call := range map[string]*sessionsv1.ToolCall{
		"one entry":        batch("c", entry),
		"over limit":       batch("c", many...),
		"non-object entry": batch("c", entry, `{}`),
		"empty calls":      {Id: "c", Name: CallTool, Arguments: `{"calls":[]}`},
		"invalid json":     {Id: "c", Name: CallTool, Arguments: `calls`},
	} {
		original := call.GetArguments()
		expanded, split := Expand([]*sessionsv1.ToolCall{call})
		if len(expanded) != 1 || expanded[0] != call || call.GetArguments() != original || len(split) != 0 {
			t.Errorf("%s: got %v", name, expanded)
		}
	}
	if expanded, _ := Expand([]*sessionsv1.ToolCall{batch("c", many[:toolsearch.MostCalls]...)}); len(expanded) != toolsearch.MostCalls {
		t.Fatalf("batch at limit expanded to %d calls, want %d", len(expanded), toolsearch.MostCalls)
	}
}

// TestExpandRenamesRepeatedIDs verifies that duplicate call IDs receive _dN suffixes while preserving composite item suffixes.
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
		t.Fatalf("ids = %q, want %q", ids, want)
	}
}

// TestRefusedReadsOnlyARefusalBeforeTheCallRan verifies Refused across guardrail markers, blocked command envelopes,
// pending approvals, and ordinary execution errors.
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
		{"guardrail refusal bool", other, `{"guardrail_refusal":true,"error":"stopped"}`, true},
		{"guardrail refusal string", other, `{"guardrail_refusal":"true"}`, false},
		{"approval block", runs, envelope(-1, "blocked"), true},
		{"guard block", runs, envelope(1, "blocked"), true},
		{"pending approval status", runs, envelope(-1, "pending_approval"), true},
		{"approval_pending flag", runs, JSON(map[string]any{"output": "", "exit_code": -1, "error": "waiting", "approval_pending": true}), true},
		{"block on non-command tool", other, envelope(-1, "blocked"), false},
		{"failed command execution", runs, JSON(map[string]any{"output": "boom", "exit_code": 1, "error": "x", "status": "error"}), false},
		{"unexpected exit code", runs, envelope(2, "blocked"), false},
		{"error status", runs, envelope(-1, "error"), false},
		{"missing error key", runs, JSON(map[string]any{"output": "", "exit_code": -1, "status": "blocked"}), false},
		{"plain text", runs, "BLOCKED: no.", false},
		{"oversized envelope", runs, strings.Replace(envelope(-1, "blocked"), `"error":"BLOCKED: no."`, `"error":"`+strings.Repeat("x", refusalChars)+`"`, 1),
			false},
	} {
		if got := Refused(c.def, c.result); got != c.want {
			t.Errorf("%s: Refused() = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestArchivePrunedKeepsEveryOriginalOnDisk verifies ArchivePruned persistence, pointer placement, deduplication,
// revert-on-failure behavior, and DiscardArchives cleanup.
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
		t.Fatalf("written = %v, reverted = %d", written, reverted)
	}
	for i, path := range written {
		data, err := os.ReadFile(path)
		want := []string{body, body + " plain"}[i]
		if err != nil || string(data) != want {
			t.Fatalf("archive %s = %q, err = %v", path, data, err)
		}
	}
	if !strings.HasSuffix(written[0], ".json") || !strings.HasSuffix(written[1], ".txt") {
		t.Fatalf("archive extensions = %v", written)
	}
	if line := rows[1].GetSent(); line != "[search: 201 rows]"+pointerLead+filepath.ToSlash(written[0]) || !ArchivePointer(line) {
		t.Fatalf("pruned pointer line = %q", line)
	}
	if line := rows[5].GetSent(); !strings.HasPrefix(line, "[search: pruned]"+pointerLead+filepath.ToSlash(written[1])+"\n\n## Skill Safety Rule\n") {
		t.Fatalf("pointer not inserted before safety rule: %q", line)
	}
	if rows[3] != pruned[3] {
		t.Fatal("unchanged result was modified")
	}
	// Existing pointer lines are not re-archived, and archive reads reuse the target archive path.
	again, more, _ := ArchivePruned(cfg, "s1", []*sessionsv1.Message{original[0], rows[1]}, []*sessionsv1.Message{original[0], result("c1", "[gone]")})
	if len(more) != 0 || again[1].GetText() != "[gone]" {
		t.Fatalf("pointer line was re-archived: %v", more)
	}
	readBack := []*sessionsv1.Message{call("r1", "read_file", JSON(map[string]any{"path": written[0]})), result("r1", body)}
	pointedRows, none, _ := ArchivePruned(cfg, "s1", readBack, []*sessionsv1.Message{readBack[0], result("r1", "[read]")})
	if len(none) != 0 || !strings.Contains(pointedRows[1].GetSent(), pointerLead) ||
		!strings.HasSuffix(pointedRows[1].GetSent(), filepath.Base(written[0])) {
		t.Fatalf("archive read wrote %v and set %q", none, pointedRows[1].GetSent())
	}
	DiscardArchives(append(written, filepath.Join(t.TempDir(), "absent.txt")))
	for _, path := range written {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after DiscardArchives", path)
		}
	}
	// Unwritable archive directory reverts to the full original message.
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
		t.Fatalf("unwritable archive returned %v, reverted = %d", rows[1], reverted)
	}
}

// TestAnnounceTellsEveryListenerInOrderWithSecretsMasked verifies ordered broadcast, secret redaction,
// key withdrawal via empty text, and listener unsubscription.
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
		t.Fatalf("received %v: %+v", heard, notes)
	}
	nested.Announce("p-w4", "ext:a", "")
	if len(notes) != 2 || notes[1].text != "" || notes[1].key != "ext:a" {
		t.Fatalf("withdrawal note = %+v", notes)
	}
	stopFirst()
	stopFirst()
	host.Announce("p-w4", "ext:b", "b")
	if len(notes) != 2 || heard[len(heard)-1] != "second" {
		t.Fatalf("unsubscribed listener received %+v", notes)
	}
}

// TestCleanAuthorTrustsNothingOfTheRecord verifies sanitization, hop clamping, length truncation,
// bot origin qualification, and Author.Key formatting.
func TestCleanAuthorTrustsNothingOfTheRecord(t *testing.T) {
	t.Parallel()
	family := "👨‍👩‍👧"
	author, ok := CleanAuthor(" u1\x00\x1b[31m ", "Ann‮"+family+"\xff", false, 3, "")
	if !ok || author.ID != "u1[31m" || author.Name != "Ann‮"+family || author.Hops != 3 || author.Bot {
		t.Fatalf("cleaned author = %+v", author)
	}
	for hops, want := range map[int]int{0: 0, -1: 0, MaxHops: MaxHops, MaxHops + 1: 0} {
		if got, _ := CleanAuthor("u", "", false, hops, ""); got.Hops != want {
			t.Errorf("hops=%d -> %d, want %d", hops, got.Hops, want)
		}
	}
	if got, _ := CleanAuthor("u", strings.Repeat("n", MaxAuthorField+50), false, 0, ""); len([]rune(got.Name)) != MaxAuthorField {
		t.Fatalf("truncated name length = %d, want %d", len([]rune(got.Name)), MaxAuthorField)
	}
	if _, ok := CleanAuthor("\x00\x01", "", true, 1, "relay"); ok {
		t.Fatal("accepted empty sanitized author")
	}
	if got, _ := CleanAuthor("bot:work", "Work", true, 1, " box-2 "); got.ID != "bot:box-2/work" || got.Key() != "a2a:bot:box-2/work" {
		t.Fatalf("remote bot = %+v", got)
	}
	if got, _ := CleanAuthor("bot:box-1/work", "Work", true, 1, "box-2"); got.ID != "bot:box-1/work" {
		t.Fatalf("qualified bot ID altered: %+v", got)
	}
	if got, _ := CleanAuthor("bot:work", "Work", true, 1, ""); got.ID != "bot:work" {
		t.Fatalf("local bot = %+v", got)
	}
	if BotID("work", "") != "bot:work" || BotID("work", " relay-1 ") != "bot:relay-1/work" {
		t.Fatal("unexpected BotID output")
	}
	if (Author{ID: "u1"}).Key() != "" || (Author{Bot: true}).Key() != "" {
		t.Fatal("unexpected non-empty Key for human or unidentified bot")
	}
	if strings.Contains(LocalOrigin(), "/") {
		t.Fatalf("LocalOrigin() %q contains '/'", LocalOrigin())
	}
}
