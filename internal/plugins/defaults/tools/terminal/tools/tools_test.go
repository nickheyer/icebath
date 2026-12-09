package tools

import (
	"slices"
	"testing"
)

// A read of a transcript with previews cuts a command's output inside its JSON object with the exit code and status kept, and declares
// nothing for the processes tool, whose results are cut as text (upstream GENERIC_LARGE_TEXT_TOOL_NAMES and TOOL_PREVIEW_ENVELOPE_FAMILIES,
// persistence/conversation/messages.py)
func TestTerminalToolsDeclareTheirPreviews(t *testing.T) {
	r, _ := sudoing(t)
	defs := r.Tools()
	if len(defs) != 2 || defs[0].Name != Terminal || defs[1].Name != Process {
		t.Fatalf("the plugin declares %d tools, want %s and %s", len(defs), Terminal, Process)
	}
	if p := defs[0].Preview; p.Whole || !p.Long || !slices.Equal(p.Bodies, []string{"output", "stdout", "stderr"}) ||
		!slices.Equal(p.Scalars, []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}) {
		t.Errorf("%s previews its results as %+v", Terminal, p)
	}
	if p := defs[1].Preview; p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s previews its results as %+v, want nothing declared", Process, p)
	}
}
