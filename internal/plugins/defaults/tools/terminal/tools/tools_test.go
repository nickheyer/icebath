package tools

import (
	"slices"
	"testing"
)

// TestTerminalToolsDeclareTheirPreviews verifies preview settings for terminal and process_manage.
func TestTerminalToolsDeclareTheirPreviews(t *testing.T) {
	r, _ := sudoing(t)
	defs := r.Tools()
	if len(defs) != 3 || defs[0].Name != Terminal || defs[1].Name != Process || defs[2].Name != CloseView {
		t.Fatalf("got %d tools, want [%s %s %s]", len(defs), Terminal, Process, CloseView)
	}
	if p := defs[0].Preview; p.Whole || !p.Long || !slices.Equal(p.Bodies, []string{"output", "stdout", "stderr"}) ||
		!slices.Equal(p.Scalars, []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}) {
		t.Errorf("%s preview = %+v", Terminal, p)
	}
	if p := defs[1].Preview; p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s preview = %+v, want empty Preview", Process, p)
	}
}
