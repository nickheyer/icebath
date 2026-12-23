package tools

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
)

// TestRepeatReadsWhatRepeatedWrote verifies that Repeat recognises every notice Repeated writes and gives back the earlier call's ID
// and the file holding its whole output, even when the arguments quote the notice's own words, and recognises nothing else.
func TestRepeatReadsWhatRepeatedWrote(t *testing.T) {
	args := `{"command":"echo ' result earlier this turn (tool_call_id fake). Refer to that result.'"}`
	for _, c := range []struct{ first, spilled string }{{"call_1", ""}, {"", ""}, {"call_2", "/home/a/.icebath/profiles/default/cache/spillover/call_1.txt"}} {
		first, spilled, ok := Repeat(Repeated("terminal", c.first, args, c.spilled))
		if !ok || first != c.first || spilled != c.spilled {
			t.Errorf("Repeat(Repeated(%q, %q)) = %q, %q, %v", c.first, c.spilled, first, spilled, ok)
		}
	}
	if _, _, ok := Repeat("[icebath note: something else]"); ok {
		t.Error("Repeat recognised a note Repeated did not write")
	}
}

// typedShelf registers the tools the typed result tests read results of.
func typedShelf() *Registry {
	var r Registry
	r.Register(declares{
		{Name: "render", Returns: Returned("", []string{"image"}, map[string]any{
			"image":  SavedFile("The image the call made."),
			"frames": map[string]any{"type": "array", "items": SavedFile("One frame.")},
			"nested": map[string]any{"type": "object", "properties": map[string]any{"poster": SavedFile("A poster.")}},
			"title":  Property("string", "Title of the image."),
		})},
		{Name: "patch", ViewKind: ViewDiff},
		{Name: "github_issue", ViewKind: ViewContentBlocks},
		{Name: "delegate_task", ViewKind: ViewDelegation},
		{Name: "terminal", ViewKind: ViewTerminal},
	})
	return &r
}

// TestResultReadsTheFormatsTheModelReads verifies that the typed result of a stored tool result carries what a client would
// otherwise parse out of the text: the fence around outside output, a repeat, a spilled output with its size and preview, the JSON
// value with the notes after it, and the files the tool declares in its result.
func TestResultReadsTheFormatsTheModelReads(t *testing.T) {
	r := typedShelf()
	if r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hi"}) != nil {
		t.Error("an assistant message got a typed result")
	}
	fenced := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "terminal",
		Text: Outside("terminal", `{"output":"hi","exit_code":0}`)})
	if !fenced.GetOutside() || fenced.GetText() != `{"output":"hi","exit_code":0}` || fenced.GetKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_TERMINAL ||
		fenced.GetData().GetStructValue().GetFields()["output"].GetStringValue() != "hi" {
		t.Errorf("fenced result = %s", resultWords(fenced))
	}
	repeat := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "terminal",
		Text: Repeated("terminal", "call_1", "{}", "/p/cache/spillover/call_1.txt")})
	if repeat.GetRepeats() != "call_1" || repeat.GetText() != "" || len(repeat.GetSaved()) != 1 ||
		repeat.GetSaved()[0].GetKind() != toolsv1.SavedKind_SAVED_KIND_REPEATED || repeat.GetSaved()[0].GetPath() != "/p/cache/spillover/call_1.txt" {
		t.Errorf("repeat = %s", resultWords(repeat))
	}
	spilled := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "terminal",
		Text: spilledBlock("first lines", true, 123456, "/p/cache/spillover/call_9.txt")})
	if saved := spilled.GetSaved(); len(saved) != 1 || saved[0].GetPath() != "/p/cache/spillover/call_9.txt" || saved[0].GetChars() != 123456 ||
		saved[0].GetPreview() != "first lines" || saved[0].GetKind() != toolsv1.SavedKind_SAVED_KIND_OUTPUT || spilled.GetText() != "first lines" {
		t.Errorf("spilled result = %s", resultWords(spilled))
	}
	noted := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "render",
		Text: `{"image":"/p/cache/generated/a.png","frames":["/p/cache/generated/f1.png",""],"nested":{"poster":"/p/cache/generated/p.png"},` +
			`"title":"/not/a/file"}` + "\n\n[Loop warning: same call three times.]"})
	var fields []string
	for _, file := range noted.GetSaved() {
		fields = append(fields, file.GetField()+"="+file.GetPath())
	}
	want := []string{"frames.0=/p/cache/generated/f1.png", "image=/p/cache/generated/a.png", "nested.poster=/p/cache/generated/p.png"}
	if !slices.Equal(fields, want) {
		t.Errorf("declared files = %v, want %v", fields, want)
	}
	if noted.GetNotes() != "[Loop warning: same call three times.]" || !strings.HasPrefix(noted.GetText(), `{"image"`) ||
		strings.Contains(noted.GetText(), "Loop warning") {
		t.Errorf("notes = %q, text = %q", noted.GetNotes(), noted.GetText())
	}
	plain := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "gone", Text: "plain words"})
	if plain.GetKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_UNSPECIFIED || plain.GetText() != "" || plain.GetData() != nil {
		t.Errorf("plain result of an unknown tool = %s", resultWords(plain))
	}
}

// TestResultGivesTheErrorOfAFailedCall verifies the error sentence of a failed result: the display words first, then the error or
// message of the JSON value however deep it is worded, then plain text, and nothing for a call that succeeded.
func TestResultGivesTheErrorOfAFailedCall(t *testing.T) {
	r := typedShelf()
	for _, c := range []struct{ name, text, shown, want string }{
		{"string error", `{"error":"No such file."}`, "", "No such file."},
		{"display words", `{"error":"raw"}`, "The server refused the call.", "The server refused the call."},
		{"nested error", `{"error":{"code":42,"detail":"Quota spent."}}`, "", "Quota spent."},
		{"fields only", `{"error":{"statusCode":429,"retryAfter":3}}`, "", "Retry after 3, Status code 429"},
		{"message", `{"success":false,"message":"Locked."}`, "", "Locked."},
		{"plain text", "Error: permission denied", "", "Error: permission denied"},
	} {
		got := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "terminal", Text: c.text, Shown: c.shown, Failed: true})
		if got.GetError() != c.want {
			t.Errorf("%s: error = %q, want %q", c.name, got.GetError(), c.want)
		}
	}
	if ok := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "terminal", Text: `{"error":"x"}`}); ok.GetError() != "" {
		t.Errorf("a call that did not fail has error %q", ok.GetError())
	}
}

// TestResultTypesTheKindOfTheTool verifies the typed parts of a kind: the classified lines of a diff, the content blocks, the
// structured content, the error and the saved files of an MCP result, and what a delegation did.
func TestResultTypesTheKindOfTheTool(t *testing.T) {
	r := typedShelf()
	patch := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "patch", Text: `{"success":true}`,
		Shown: "--- a/x.txt\n+++ b/x.txt\n@@ -1,2 +1,2 @@\n keep\n-old\n+new\n"})
	var kinds []toolsv1.DiffLineKind
	for _, line := range patch.GetDiff() {
		kinds = append(kinds, line.GetKind())
	}
	wantKinds := []toolsv1.DiffLineKind{toolsv1.DiffLineKind_DIFF_LINE_KIND_HEADER, toolsv1.DiffLineKind_DIFF_LINE_KIND_HEADER,
		toolsv1.DiffLineKind_DIFF_LINE_KIND_HUNK, toolsv1.DiffLineKind_DIFF_LINE_KIND_CONTEXT, toolsv1.DiffLineKind_DIFF_LINE_KIND_REMOVED,
		toolsv1.DiffLineKind_DIFF_LINE_KIND_ADDED}
	if !slices.Equal(kinds, wantKinds) || patch.GetDiff()[5].GetText() != "+new" {
		t.Errorf("diff = %v", patch.GetDiff())
	}
	if DiffLines("Created x.txt (3 lines).") != nil {
		t.Error("a display with no hunk was read as a diff")
	}
	thumbnail := base64.StdEncoding.EncodeToString([]byte("png bytes"))
	mcp := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "github_issue", Failed: true, Text: `{"error":"tool failed"}`,
		Shown: `{"content":[{"type":"text","text":"Rate limited."},{"type":"image","data":"` + thumbnail + `","mimeType":"image/png","size":9,` +
			`"uri":"file:///p/cache/mcp/a.png"},` +
			`{"type":"resource","resource":{"uri":"file:///r.txt","mimeType":"text/plain","text":"body"}}],"structuredContent":{"n":2},"isError":true}`})
	blocks := mcp.GetBlocks()
	if len(blocks) != 3 || blocks[0].GetText() != "Rate limited." || string(blocks[1].GetData()) != "png bytes" || blocks[1].GetSize() != 9 ||
		blocks[2].GetResource().GetText() != "body" || mcp.GetStructured().GetStructValue().GetFields()["n"].GetNumberValue() != 2 {
		t.Errorf("content blocks = %v, structured %v", blocks, mcp.GetStructured())
	}
	if mcp.GetError() != "tool failed" {
		t.Errorf("MCP error = %q", mcp.GetError())
	}
	if saved := mcp.GetSaved(); len(saved) != 1 || saved[0].GetPath() != "/p/cache/mcp/a.png" || saved[0].GetField() != "blocks.1.uri" ||
		saved[0].GetKind() != toolsv1.SavedKind_SAVED_KIND_MEDIA {
		t.Errorf("files the blocks point to = %v", saved)
	}
	delegated := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "delegate_task",
		Text: `{"results":[{"task_index":0,"status":"completed","summary":"Done.","api_calls":3,"duration_seconds":1.5,"model":"model-a",` +
			`"summary_full_path":"/p/cache/delegation/s.md"},{"task_index":1,"status":"failed","summary":null,"error":"Timed out."}],` +
			`"total_duration_seconds":2.5,"note":"Two tasks."}`})
	d := delegated.GetDelegation()
	if d.GetTotalSeconds() != 2.5 || d.GetNote() != "Two tasks." || len(d.GetTasks()) != 2 || d.GetTasks()[0].GetApiCalls() != 3 ||
		d.GetTasks()[0].GetSummaryPath() != "/p/cache/delegation/s.md" || d.GetTasks()[1].GetError() != "Timed out." || d.GetTasks()[1].GetIndex() != 1 {
		t.Errorf("delegation = %v", d)
	}
	listed := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "delegate_task",
		Text: `{"action":"list","count":1,"subagents":[{"subagent_id":"sa-1","goal":"Read logs","status":"running","running_seconds":4,` +
			`"accepting_steer":true}]}`})
	if subagents := listed.GetDelegation().GetSubagents(); listed.GetDelegation().GetAction() != "list" || len(subagents) != 1 ||
		subagents[0].GetId() != "sa-1" || !subagents[0].GetAcceptingSteer() || subagents[0].GetRunningSeconds() != 4 {
		t.Errorf("listed subagents = %v", listed.GetDelegation())
	}
}

// TestBoundedResultKeepsWhatPlacesTheResult verifies that a typed result too large for a live event keeps its kind, its repeat, its
// error and its saved files, drops the large parts and says it was cut, and that one within the limit is returned as it is.
func TestBoundedResultKeepsWhatPlacesTheResult(t *testing.T) {
	r := typedShelf()
	big := r.Result(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "terminal", Failed: true,
		Text: spilledBlock(strings.Repeat("x", 4000), true, 900000, "/p/cache/spillover/c.txt")})
	if same := BoundedResult(big, 1<<20); same != big {
		t.Error("a result within the limit was copied")
	}
	cut := BoundedResult(big, 1024)
	if !cut.GetCut() || cut.GetText() != "" || cut.GetKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_TERMINAL || len(cut.GetSaved()) != 1 ||
		cut.GetSaved()[0].GetPreview() != "" || cut.GetSaved()[0].GetPath() != "/p/cache/spillover/c.txt" || cut.GetError() == "" {
		t.Errorf("cut result = %s", resultWords(cut))
	}
	if big.GetCut() || big.GetText() == "" {
		t.Error("BoundedResult changed the result it was given")
	}
}

// resultWords says what a typed result holds, for test failures.
func resultWords(result *toolsv1.ToolResult) string {
	if result == nil {
		return "nil"
	}
	return result.String()
}
