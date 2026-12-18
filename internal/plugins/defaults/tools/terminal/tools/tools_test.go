package tools

import (
	"slices"
	"strings"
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

// TestCommandSummaryReadsTheExitCodeEvenFromCutResults verifies that the one-line summary of a terminal call takes the exit code from
// whole and from cut-off result text, adds the last output line on failure, and shows a question mark when no code is present.
func TestCommandSummaryReadsTheExitCodeEvenFromCutResults(t *testing.T) {
	args := map[string]any{"command": "make test"}
	if got, want := commandSummary(args, `{"output": "ok\nFAILED: one", "exit_code": 2}`, 0, 0),
		"[terminal] ran `make test` -> exit 2, 2 lines output | last: FAILED: one"; got != want {
		t.Errorf("summary of a whole failed result = %q, want %q", got, want)
	}
	if got := commandSummary(args, `{"exit_code": -1, "output": "cut sho`, 0, 5); got != "[terminal] ran `make test` -> exit -1, 5 lines output" {
		t.Errorf("summary of a cut result = %q", got)
	}
	if got := commandSummary(args, `{"output": "done"}`, 0, 1); !strings.Contains(got, "-> exit ?, 1 line output") {
		t.Errorf("summary of a result without an exit code = %q", got)
	}
}

// TestOpenRaisesOnlyAWindowItBringsUp verifies that a bare macOS open, with or without a named application, gets the steps that bring the
// opened window to the front, and that an open with a flag that leaves the foreground window alone, or another command, stays unchanged.
func TestOpenRaisesOnlyAWindowItBringsUp(t *testing.T) {
	for _, command := range []string{"open report.pdf", "open -a Preview report.pdf"} {
		if got := macosOpen(command); !strings.HasPrefix(got, command+"; ") || !strings.Contains(got, "osascript") {
			t.Errorf("macosOpen(%q) = %q, want the raise steps after the command", command, got)
		}
	}
	for _, command := range []string{"open -R report.pdf", "open -W report.pdf", "open -a Preview", "ls -R", "open"} {
		if got := macosOpen(command); got != command {
			t.Errorf("macosOpen(%q) = %q, want it unchanged", command, got)
		}
	}
}
