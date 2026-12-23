package tools

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestProcessActionStartsOnlyOnceNothingRefusesIt runs process_manage actions through the tool registry and checks that Starter
// registrants hear no start for an action the tool refuses or answers with nothing done (an unknown action, a missing session_id, a
// process that does not exist, a hand-off by a session that is no subagent), and one start for an action that goes ahead.
func TestProcessActionStartsOnlyOnceNothingRefusesIt(t *testing.T) {
	r, cfg := stilled(t)
	heard := &counted{}
	registry := &tools.Registry{}
	registry.Register(r)
	registry.Register(heard)
	def := r.Tools()[1]
	if def.Name != Process {
		t.Fatalf("the second definition is %q, want %q", def.Name, Process)
	}
	for _, c := range []struct {
		name string
		args map[string]any
		want int
	}{
		{name: "unknown action", args: map[string]any{"action": "restart", "session_id": "proc_absent00"}, want: 0},
		{name: "kill with no session_id", args: map[string]any{"action": "kill"}, want: 0},
		{name: "kill of a missing process", args: map[string]any{"action": "kill", "session_id": "proc_absent00"}, want: 0},
		{name: "close of a missing process", args: map[string]any{"action": "close", "session_id": "proc_absent00"}, want: 0},
		{name: "handoff outside a subagent", args: map[string]any{"action": "handoff", "session_id": "proc_absent00", "data": "serves"}, want: 0},
		{name: "handoff with no session_id", args: map[string]any{"action": "handoff"}, want: 0},
		{name: "list", args: map[string]any{"action": "list"}, want: 1},
	} {
		heard.starts = 0
		call := &tools.Call{Name: Process, ToolCallID: "call-1", SessionID: "session-a", Args: c.args, Env: &tools.Env{Config: cfg}}
		registry.Whole(t.Context(), def, call)
		if heard.starts != c.want {
			t.Errorf("%s: heard %d starts, want %d", c.name, heard.starts, c.want)
		}
	}
}
