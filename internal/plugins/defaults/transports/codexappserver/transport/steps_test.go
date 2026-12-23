package transport

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// listed is the session task list a plan result leads with, read the way the agent reads a task-list result: the leading JSON value.
type listed struct {
	Todos *[]struct {
		ID      string `json:"id"`
		Content string `json:"content"`
		Status  string `json:"status"`
	} `json:"todos"`
	Revision int `json:"revision"`
}

// TestAPlanIsTheSessionTaskList verifies that a Codex plan update is stored as the session task list at the revision given, every step
// with an ID and a status the task list knows, followed by the plan in words for the model.
func TestAPlanIsTheSessionTaskList(t *testing.T) {
	call, answer := planned("turn-a", 2, 5, appserver.Plan{Explanation: "Fix the parser.", Plan: []appserver.PlanStep{
		{Step: "Read the parser", Status: "completed"}, {Step: "Change it", Status: "inProgress"}, {Step: "Test it", Status: "pending"},
		{Step: "Ship it", Status: "statusFromLater"}}})
	if call.GetName() != ToolPlan || answer.GetToolName() != ToolPlan || answer.GetToolCallId() != call.GetId() ||
		answer.GetRole() != sessionsv1.Role_ROLE_TOOL {
		t.Fatalf("planned() = %v, %v, want a plan call and its result", call, answer)
	}
	var list listed
	if err := json.NewDecoder(strings.NewReader(answer.GetText())).Decode(&list); err != nil || list.Todos == nil || list.Revision != 5 {
		t.Fatalf("plan result %q decodes to %+v, %v, want the task list at revision 5", answer.GetText(), list, err)
	}
	var statuses, ids []string
	for _, todo := range *list.Todos {
		statuses, ids = append(statuses, todo.Status), append(ids, todo.ID)
	}
	if !slices.Equal(statuses, []string{"completed", "in_progress", "pending", "pending"}) || !slices.Equal(ids, []string{"1", "2", "3", "4"}) {
		t.Errorf("task list statuses %q, ids %q", statuses, ids)
	}
	if !strings.HasSuffix(answer.GetText(), "Fix the parser.\n[x] Read the parser\n[~] Change it\n[ ] Test it\n[ ] Ship it") {
		t.Errorf("plan result %q, want the plan in words after the task list", answer.GetText())
	}
	if _, empty := planned("turn-a", 3, 6, appserver.Plan{}); !strings.HasSuffix(empty.GetText(), "Plan is empty.") ||
		!strings.HasPrefix(empty.GetText(), `{"revision":6,"todos":[]}`) {
		t.Errorf("empty plan result = %q", empty.GetText())
	}
}

// TestPlanRevisionsOnlyGrow verifies that the next plan revision is above every plan revision in the session history and above the one
// the thread wrote before, so a later turn's plan replaces the task list an earlier turn showed.
func TestPlanRevisionsOnlyGrow(t *testing.T) {
	_, first := planned("turn-a", 1, 3, appserver.Plan{Plan: []appserver.PlanStep{{Step: "Step a", Status: "pending"}}})
	history := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: `{"revision":99}`},
		first,
		{Role: sessionsv1.Role_ROLE_TOOL, ToolName: "todo", Text: `{"todos":[],"revision":50}`},
	}
	for _, c := range []struct {
		history []*sessionsv1.Message
		last    int
		want    int
	}{{nil, 0, 1}, {history, 0, 4}, {history, 7, 8}, {history[:1], 2, 3}} {
		if got := planRevision(c.history, c.last); got != c.want {
			t.Errorf("planRevision(%d messages, %d) = %d, want %d", len(c.history), c.last, got, c.want)
		}
	}
}

// TestCommandResultsCarryTheirExitCode verifies that a Codex command result is the terminal tool's shape: output, exit_code (null when
// Codex did not report it) and declined, with a sentence for a declined command and for a silent one.
func TestCommandResultsCarryTheirExitCode(t *testing.T) {
	two, zero := 2, 0
	for _, c := range []struct {
		item     appserver.Item
		output   string
		exit     any
		declined bool
	}{
		{appserver.Item{AggregatedOutput: "boom\n", ExitCode: &two}, "boom\n", float64(2), false},
		{appserver.Item{ExitCode: &zero}, commandSilent, float64(0), false},
		{appserver.Item{}, commandSilent, nil, false},
		{appserver.Item{Status: "declined", AggregatedOutput: "partial"}, commandRefused, nil, true},
		{appserver.Item{ExitCode: &two}, "", float64(2), false},
	} {
		var result map[string]any
		if err := json.Unmarshal([]byte(commandResult(c.item)), &result); err != nil {
			t.Fatal(err)
		}
		if result["output"] != c.output || result["exit_code"] != c.exit || result["declined"] != c.declined {
			t.Errorf("commandResult(%+v) = %v, want output %q exit_code %v declined %v", c.item, result, c.output, c.exit, c.declined)
		}
		if _, has := result["exit_code"]; !has {
			t.Errorf("commandResult(%+v) = %v, want exit_code present", c.item, result)
		}
	}
	failed := answered(appserver.Item{Type: appserver.ItemCommand, ExitCode: &two}, &sessionsv1.ToolCall{Id: "call-a", Name: ToolCommand})
	if !failed.GetFailed() {
		t.Errorf("answered(exit 2) = %v, want it failed", failed)
	}
}

// TestASingleFileChangeNamesItsPath verifies that the call recorded when Codex changes one file puts its path at the top, so that file is
// the call's subject, while a change to several files only lists them.
func TestASingleFileChangeNamesItsPath(t *testing.T) {
	one, _ := called(appserver.Item{Type: appserver.ItemFileChange, ID: "item-a", Changes: []appserver.Change{{Path: "a.go"}}})
	two, _ := called(appserver.Item{Type: appserver.ItemFileChange, ID: "item-b", Changes: []appserver.Change{{Path: "a.go"}, {Path: "b.go"}}})
	var single, several map[string]any
	if json.Unmarshal([]byte(one.GetArguments()), &single) != nil || single["path"] != "a.go" || one.GetName() != ToolPatch {
		t.Errorf("one file change = %v, want its path at the top", one)
	}
	if json.Unmarshal([]byte(two.GetArguments()), &several) != nil || several["path"] != nil || several["changes"] == nil {
		t.Errorf("two file changes = %v, want the list only", two)
	}
}
