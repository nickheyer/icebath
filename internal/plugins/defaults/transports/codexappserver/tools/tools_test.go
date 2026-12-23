package tools

import (
	"testing"

	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// TestTheSixCodexStepsAreRecordedNotOffered verifies that the Codex built-in steps are described for session history and never offered
// to a model: the command reports its exit code, the plan is the session task list, and each declares its subject.
func TestTheSixCodexStepsAreRecordedNotOffered(t *testing.T) {
	if defs := (recorded{}).Tools(); len(defs) != 0 {
		t.Fatalf("Tools() = %d tools, want an empty list", len(defs))
	}
	defs := map[string]tools.Def{}
	for _, def := range (recorded{}).Recorded() {
		if def.Toolset != Toolset || def.Group != Group || def.Title == "" || def.About == "" || def.Handler != nil || def.Schema != nil {
			t.Errorf("%s = %+v, want a described step with no schema or handler", def.Name, def)
		}
		defs[def.Name] = def
	}
	want := map[string]string{codexapptransport.ToolCommand: "command", codexapptransport.ToolPatch: "path", codexapptransport.ToolPlan: "",
		codexapptransport.ToolSearch: "query", codexapptransport.ToolView: "path", codexapptransport.ToolDraw: "prompt"}
	if len(defs) != len(want) {
		t.Fatalf("Recorded() = %d steps, want %d", len(defs), len(want))
	}
	for name, subject := range want {
		if def, ok := defs[name]; !ok || def.Subject != subject {
			t.Errorf("%s subject = %q, want %q", name, def.Subject, subject)
		}
	}
	if command := defs[codexapptransport.ToolCommand]; !command.Exits || command.EffectiveViewKind() != tools.ViewTerminal || command.Returns == nil {
		t.Errorf("command = %+v, want a terminal call that reports its exit code and declares its result", command)
	}
	if plan := defs[codexapptransport.ToolPlan]; !plan.Tasks || plan.EffectiveViewKind() != tools.ViewTaskList || !plan.EffectiveLatestOnly() {
		t.Errorf("plan = %+v, want the session task list", plan)
	}
}

// TestRecordedCommandsAreLabelledAsTerminalCalls verifies that a stored Codex command is labelled from its recorded definition: a
// terminal call previewing its command, in the Codex app group, and a plan as the call that carries the task list.
func TestRecordedCommandsAreLabelledAsTerminalCalls(t *testing.T) {
	registry := &tools.Registry{}
	Register(registry)
	if def, ok := registry.Def(codexapptransport.ToolCommand); !ok || def.Name != codexapptransport.ToolCommand {
		t.Fatalf("Def(%s) = %v, want the recorded definition", codexapptransport.ToolCommand, ok)
	}
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{
		{Id: "call-a", Name: codexapptransport.ToolCommand, Arguments: `{"command":"ls -la","cwd":"/work"}`},
		{Id: "call-b", Name: codexapptransport.ToolPlan, Arguments: `{"explanation":"","plan":[]}`},
	}}
	calls := sessionsserver.Labelled(lang.English(), registry, message).GetToolCalls()
	command, plan := calls[0].GetLabels(), calls[1].GetLabels()
	if len(command) != 1 || command[0].GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_TERMINAL || command[0].GetPreview() != "ls -la" ||
		command[0].GetGroup() != Group {
		t.Errorf("command labels = %v, want a terminal call previewing its command", command)
	}
	if len(plan) != 1 || !plan[0].GetCarriesTasks() || plan[0].GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_TASK_LIST {
		t.Errorf("plan labels = %v, want the call that carries the task list", plan)
	}
}
