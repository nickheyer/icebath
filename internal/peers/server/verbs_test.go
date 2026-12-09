package server

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/peers"
)

// TestStandingShowsPeerTextSafely checks the run state that /peers status and /peers stop show, the cases of upstream
// test_run_ctl_output_and_error_sanitized and test_status_output_sanitized_e2e: the run id and the status stay on the first line, and the
// answer and the failure reason lose their escape sequences and control characters but keep their words and line breaks.
func TestStandingShowsPeerTextSafely(t *testing.T) {
	for _, c := range []struct {
		standing peers.Standing
		want     string
	}{
		{peers.Standing{Target: "spark", Run: "run_1\x1b[2J", Status: "in_progress\x1b[31m\n", Output: "partial out\x1b[2J\x1b[H\r\nnext",
			Waiting: 1}, "run_1 of spark: in progress\nIt waits on 1 approval there.\npartial out\nnext"},
		{peers.Standing{Target: "spark/work", Run: "run_2", Status: "failed\x1b[31m", Error: "boom\x1b[2J\x07"},
			"run_2 of spark/work: failed\nBoom."},
		{peers.Standing{Target: "spark", Run: "run_3", Status: "completed", Output: "\x1b[2J\x07", Error: "\x1b]0;x\x07"},
			"run_3 of spark: completed"},
	} {
		if got := standingSaid(c.standing); got != c.want {
			t.Errorf("the run state is %q, want %q", got, c.want)
		}
	}
}

// TestShownLineKeepsPeerTextOnOneLine checks the one-line form for the version, the profile and the run id that a peer sends.
func TestShownLineKeepsPeerTextOnOneLine(t *testing.T) {
	for in, want := range map[string]string{
		"":                                  "",
		"1.4.2":                             "1.4.2",
		"1.4\x1b]0;pwned\x07.2\r\nwork\x08": "1.4.2 work",
		"\x1b[2J\u009b31m":                  "",
	} {
		if got := shownLine(in); got != want {
			t.Errorf("%q shows as %q, want %q", in, got, want)
		}
	}
}
