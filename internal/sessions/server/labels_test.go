package server

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

type labelShelf struct {
	defs []tools.Def
}

func (s labelShelf) Tools() []tools.Def { return s.defs }

func hiddenTag(text string) string {
	var b strings.Builder
	for _, r := range text {
		b.WriteRune(0xE0000 + r)
	}
	return b.String()
}

func labelTestRegistry() *tools.Registry {
	reg := &tools.Registry{}
	reg.Register(labelShelf{defs: []tools.Def{
		{
			Name:     "read_file",
			Toolset:  "files",
			Title:    "Read file",
			Group:    "Files",
			Icon:     tools.IconRead,
			Subject:  "path",
			ViewKind: tools.ViewFileRead,
		},
		{
			Name:     "patch",
			Toolset:  "files",
			Title:    "Patch file",
			Icon:     tools.IconEdit,
			Subject:  "path",
			View:     "patch_view",
			ViewKind: tools.ViewDiff,
		},
		{
			Name:    "todo",
			Toolset: "todo",
			Title:   "Todo list",
			Group:   "Planning",
			Icon:    tools.IconPlan,
			Tasks:   true,
		},
		{
			Name:     "mcp__github__create_pull_request_review_comment_for_branch_1a2b3c4d",
			Toolset:  "mcp-github",
			Title:    "github · Create Pull Request Review Comment",
			Action:   "Create Pull Request Review Comment",
			Group:    "github",
			Icon:     tools.IconServer,
			Subject:  "repo",
			View:     "mcp",
			ViewKind: tools.ViewContentBlocks,
			MCP:      "github",
		},
		{
			Name:     "mcp__issue_tracker__list_open_issues_for_milestone_9f8e7d6c",
			Toolset:  "mcp-issue-tracker",
			Title:    "issue-tracker · List open issues",
			Group:    "issue-tracker",
			Icon:     tools.IconServer,
			View:     "mcp",
			ViewKind: tools.ViewContentBlocks,
			MCP:      "issue-tracker",
		},
		{
			Name:     "mcp__dirty__send",
			Toolset:  "mcp-dirty",
			Title:    "dirty · Send",
			Action:   "Send\x1b]0;pwn\x07" + hiddenTag("secret") + "\u202e",
			Group:    "dirty\x1b[31m",
			Icon:     tools.IconServer,
			Subject:  "target",
			View:     "mcp",
			ViewKind: tools.ViewContentBlocks,
			MCP:      "dirty\x1b]0;bad\x07",
		},
		{
			Name:      "ext_deploy",
			Toolset:   "deployer",
			Title:     "Deploy release",
			Group:     "Deployer",
			Subject:   "env",
			View:      "extension",
			ViewKind:  tools.ViewContentBlocks,
			Extension: "deployer",
		},
	}})
	return reg
}

func TestLabelledCoversOriginsIconsAndViews(t *testing.T) {
	t.Parallel()
	reg := labelTestRegistry()
	msg := &sessionsv1.Message{
		Role: sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{
			{Id: "1", Name: "patch", Arguments: `{"path":"secret.go"}`, Shown: `{"path":"safe.go"}`},
			{Id: "2", Name: "todo", Arguments: `{}`},
			{Id: "3", Name: "mcp__github__create_pull_request_review_comment_for_branch_1a2b3c4d", Arguments: `{"repo":"icebath"}`},
			{Id: "4", Name: "mcp__issue_tracker__list_open_issues_for_milestone_9f8e7d6c", Arguments: `{}`},
			{Id: "5", Name: "ext_deploy", Arguments: `{"env":"staging"}`},
			{Id: "6", Name: tools.SearchTool, Arguments: `{"queries":["github issues","pull requests"]}`},
			{Id: "7", Name: tools.DescribeTool, Arguments: `{"names":["patch","todo"]}`},
			{Id: "8", Name: "codex_command", Arguments: `{"cmd":"ls"}`},
		},
	}

	got := Labelled(lang.English(), reg, msg)
	if len(msg.GetToolCalls()[0].GetLabels()) != 0 {
		t.Fatal("Labelled mutated original message in place")
	}

	// Built-in tool uses Shown for preview and resolves Group from sibling toolset def.
	patch := got.GetToolCalls()[0].GetLabels()[0]
	if patch.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN ||
		patch.GetApp() != "Patch file" || patch.GetText() != "Patch file" ||
		patch.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_EDIT || patch.GetEmoji() != "✏️" || patch.GetBadge() != "edit" ||
		patch.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_DIFF || patch.GetViewHint() != "patch_view" ||
		patch.GetGroup() != "Files" || patch.GetPreview() != "safe.go" || patch.GetCarriesTasks() || patch.GetLatestOnly() {
		t.Errorf("patch label = %+v", patch)
	}

	// Task-carrying tool sets TASK_LIST, carries_tasks, and latest_only.
	todo := got.GetToolCalls()[1].GetLabels()[0]
	if todo.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN ||
		todo.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_PLAN || todo.GetBadge() != "plan" ||
		todo.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_TASK_LIST ||
		!todo.GetCarriesTasks() || !todo.GetLatestOnly() || todo.GetGroup() != "Planning" {
		t.Errorf("todo label = %+v", todo)
	}

	// Hash-truncated MCP tool uses Def.Action and never leaks the 8-char hash suffix.
	gh := got.GetToolCalls()[2].GetLabels()[0]
	if gh.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_MCP ||
		gh.GetApp() != "Github" || gh.GetAction() != "Create Pull Request Review Comment" ||
		gh.GetText() != "Github · Create Pull Request Review Comment" ||
		strings.Contains(gh.GetText(), "1a2b3c4d") ||
		gh.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_SERVER || gh.GetEmoji() != "🔌" || gh.GetBadge() != "server" ||
		gh.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONTENT_BLOCKS || gh.GetViewHint() != "mcp" ||
		gh.GetGroup() != "github" || gh.GetPreview() != "icebath" {
		t.Errorf("github MCP label = %+v", gh)
	}

	// MCP tool without Def.Action strips the server prefix from Def.Title without parsing Def.Name.
	tracker := got.GetToolCalls()[3].GetLabels()[0]
	if tracker.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_MCP ||
		tracker.GetApp() != "Issue Tracker" || tracker.GetAction() != "List open issues" ||
		tracker.GetText() != "Issue Tracker · List open issues" ||
		strings.Contains(tracker.GetText(), "9f8e7d6c") {
		t.Errorf("tracker MCP label = %+v", tracker)
	}

	// Extension tool reports TOOL_ORIGIN_EXTENSION, kind "extension", and default gear/tool fallbacks.
	ext := got.GetToolCalls()[4].GetLabels()[0]
	if ext.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_EXTENSION ||
		ext.GetApp() != "Deploy release" || ext.GetText() != "Deploy release" ||
		ext.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED || ext.GetEmoji() != "⚙️" || ext.GetBadge() != "tool" ||
		ext.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONTENT_BLOCKS || ext.GetViewHint() != "extension" ||
		ext.GetGroup() != "Deployer" || ext.GetPreview() != "staging" {
		t.Errorf("extension label = %+v", ext)
	}

	// tool_search matches tools.IconSign(tools.IconSearch) without emoji drift.
	search := got.GetToolCalls()[5].GetLabels()[0]
	if search.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN ||
		search.GetApp() != "Searching tools" || search.GetAction() != "github issues" ||
		search.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_SEARCH || search.GetEmoji() != tools.IconSign(tools.IconSearch) ||
		search.GetEmoji() != "🔍" || search.GetBadge() != "search" ||
		search.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_SEARCH_RESULTS || search.GetGroup() != "Tool search" {
		t.Errorf("tool_search label = %+v", search)
	}

	// tool_describe uses IconRead and ViewFileRead.
	describe := got.GetToolCalls()[6].GetLabels()[0]
	if describe.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN ||
		describe.GetApp() != "Reading tool details" || describe.GetAction() != "2 tools" ||
		describe.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_READ || describe.GetEmoji() != "📖" || describe.GetBadge() != "read" ||
		describe.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_FILE_READ {
		t.Errorf("tool_describe label = %+v", describe)
	}

	// Unknown transport tool gets guaranteed plain-text fallbacks.
	unknown := got.GetToolCalls()[7].GetLabels()[0]
	if unknown.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_UNSPECIFIED ||
		unknown.GetText() != "Codex Command" || unknown.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED ||
		unknown.GetEmoji() != "⚙️" || unknown.GetBadge() != "tool" ||
		unknown.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_UNSPECIFIED {
		t.Errorf("unknown label = %+v", unknown)
	}
}

func TestLabelledBatchedCallsLocalizationAndSanitization(t *testing.T) {
	t.Parallel()
	reg := labelTestRegistry()
	de := lang.New(lang.Known{ID: "de", Endonym: "Deutsch", English: "German"}, lang.Catalog{
		"tool:read_file:title": {Text: "Datei lesen"},
		"Unnamed call":         {Text: "Unbenannter Aufruf"},
		"Searching tools":      {Text: "Werkzeuge suchen"},
	})
	msg := &sessionsv1.Message{
		Role: sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{
			{
				Id:   "batch-1",
				Name: tools.CallTool,
				Arguments: `{"calls":[` +
					`{"name":"read_file","arguments":{"path":"notes.md"}},` +
					`{"name":"mcp__dirty__send","arguments":{"target":"room\u001b]0;x\u0007"}},` +
					`{"name":"custom_tool","arguments":{}}` +
					`]}`,
			},
			{
				Id:        "search-1",
				Name:      tools.SearchTool,
				Arguments: `{"queries":["calendar"]}`,
			},
			{
				Id:        "unnamed-1",
				Name:      "",
				Arguments: `{}`,
			},
		},
	}

	got := Labelled(de, reg, msg)
	batch := got.GetToolCalls()[0].GetLabels()
	if len(batch) != 3 {
		t.Fatalf("batched tool_call produced %d labels, want 3", len(batch))
	}
	if batch[0].GetApp() != "Datei lesen" || batch[0].GetText() != "Datei lesen" || batch[0].GetPreview() != "notes.md" ||
		batch[0].GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_FILE_READ {
		t.Errorf("localized read_file label = %+v", batch[0])
	}
	dirty := batch[1]
	for field, value := range map[string]string{
		"app":     dirty.GetApp(),
		"action":  dirty.GetAction(),
		"text":    dirty.GetText(),
		"group":   dirty.GetGroup(),
		"preview": dirty.GetPreview(),
	} {
		if strings.ContainsAny(value, "\x1b\x07\u202e") || term.StripTags(value) != value || strings.Contains(value, "pwn") {
			t.Errorf("dirty MCP label %s was not sanitized: %q", field, value)
		}
	}
	if dirty.GetApp() != "Dirty" || dirty.GetAction() != "Send" || dirty.GetText() != "Dirty · Send" {
		t.Errorf("dirty MCP label = %+v", dirty)
	}
	if batch[2].GetApp() != "Custom Tool" || batch[2].GetEmoji() != "⚙️" || batch[2].GetBadge() != "tool" {
		t.Errorf("unknown batch call label = %+v", batch[2])
	}
	unnamed := got.GetToolCalls()[2].GetLabels()[0]
	if unnamed.GetEmoji() != "⚙️" || unnamed.GetBadge() != "tool" {
		t.Errorf("unnamed call label = %+v", unnamed)
	}
	search := got.GetToolCalls()[1].GetLabels()[0]
	if search.GetApp() != "Werkzeuge suchen" || search.GetText() != "Werkzeuge suchen · calendar" {
		t.Errorf("localized tool_search label = %+v", search)
	}

	// Labelled delegates with English defaults.
	en := Labelled(lang.English(), reg, &sessionsv1.Message{
		Role:      sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{{Id: "r1", Name: "read_file", Arguments: `{"path":"a.go"}`}},
	})
	if lbl := en.GetToolCalls()[0].GetLabels()[0]; lbl.GetApp() != "Read file" || lbl.GetOrigin() != sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN {
		t.Errorf("Labelled wrapper returned %+v", lbl)
	}
}
