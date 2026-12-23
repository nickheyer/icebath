package tools

import (
	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Toolset and group heading for the Codex built-in steps recorded in session history.
const (
	Toolset = "codex_app"
	Group   = "Codex app"
)

// recorded describes the steps Codex runs with its own built-in tools, which the transport records in session history as tool calls.
type recorded struct{}

func Register(registry *tools.Registry) {
	registry.Register(recorded{})
}

// Tools offers the model nothing: Codex runs its built-in steps itself.
func (recorded) Tools() []tools.Def { return nil }

// Recorded returns the Codex built-in step definitions, so their stored calls are labelled with a kind of result, a subject and a
// task list, and their results have a declared shape.
func (recorded) Recorded() []tools.Def {
	field := func(kind, description string) map[string]any {
		return map[string]any{"type": kind, "description": description}
	}
	return []tools.Def{
		{Name: codexapptransport.ToolCommand, Toolset: Toolset, Group: Group, Title: "Codex command",
			About: "A shell command Codex ran in its own sandbox", Icon: tools.IconShell, ViewKind: tools.ViewTerminal, Subject: "command",
			Exits: true, Fallible: true, Returns: map[string]any{"type": "object", "properties": map[string]any{
				"output": field("string", "What the command printed, at most 100,000 characters, or a sentence saying it printed nothing "+
					"or was declined."),
				"exit_code": map[string]any{"type": []any{"integer", "null"}, "description": "The command's exit code, or null when Codex " +
					"did not report it."},
				"declined": field("boolean", "True when the user or an icebath rule declined the command, so it did not run."),
			}}},
		{Name: codexapptransport.ToolPatch, Toolset: Toolset, Group: Group, Title: "Codex file change",
			About: "Files Codex changed with its own patch tool", Icon: tools.IconEdit, ViewKind: tools.ViewDiff, Subject: "path"},
		{Name: codexapptransport.ToolPlan, Toolset: Toolset, Group: Group, Title: "Codex plan",
			About: "The plan Codex keeps for the task, as the session task list", Icon: tools.IconPlan, Tasks: true,
			Returns: map[string]any{"type": "object", "description": "The result holds this object, then the plan in words.",
				"properties": map[string]any{
					"todos": map[string]any{"type": "array", "description": "The plan's steps in order.", "items": map[string]any{
						"type": "object", "properties": map[string]any{
							"id":      field("string", "Position of the step, from 1."),
							"content": field("string", "The step."),
							"status":  map[string]any{"type": "string", "enum": []any{"pending", "in_progress", "completed"}},
						}}},
					"revision": field("integer", "Revision of the session task list, growing with every plan."),
				}}},
		{Name: codexapptransport.ToolSearch, Toolset: Toolset, Group: Group, Title: "Codex web search",
			About: "A web search or page Codex opened with its own search tool", Icon: tools.IconSearch, ViewKind: tools.ViewSearchResults,
			Subject: "query"},
		{Name: codexapptransport.ToolView, Toolset: Toolset, Group: Group, Title: "Codex image view",
			About: "An image file Codex looked at", Icon: tools.IconRead, ViewKind: tools.ViewMediaImage, Subject: "path"},
		{Name: codexapptransport.ToolDraw, Toolset: Toolset, Group: Group, Title: "Codex image generation",
			About: "An image Codex generated", Icon: tools.IconWrite, ViewKind: tools.ViewMediaImage, Subject: "prompt"},
	}
}
