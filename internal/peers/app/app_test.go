package app

import (
	"errors"
	"testing"

	peersv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/peers/v1"
)

// TestPeerTextShowsOnOneSafeLine checks the text a peer sends about its runs, and the text the profile stores about a peer, the way
// the Peers screen draws it: no escape sequence, control character or line break is left, and the words around them stay.
func TestPeerTextShowsOnOneSafeLine(t *testing.T) {
	for in, want := range map[string]string{
		"":                                       "",
		"run_42":                                 "run_42",
		"run\x1b]0;pwned\x07_\x1b[2J42\r\nspoof": "run_42 spoof",
		"bell\x07 back\x08 \u009b31mred\tand  tab": "bell back red and tab",
	} {
		if got := plain(in); got != want {
			t.Errorf("%q shows as %q, want %q", in, got, want)
		}
	}
}

// TestRunStatusShowsPeerTextSafely checks the status a run shows in its row: the status word the peer sent, without escape sequences or
// control characters and with spaces for its underscores, or the status from here while the run starts or can't be read.
func TestRunStatusShowsPeerTextSafely(t *testing.T) {
	for _, c := range []struct {
		started *run
		want    string
	}{
		{&run{}, "Starting"},
		{&run{err: errors.New("the peer did not answer")}, "Status unknown"},
		{&run{stood: &peersv1.Standing{Status: "waiting_for_approval"}}, "Waiting for approval"},
		{&run{stood: &peersv1.Standing{Status: "\x1b[2Jrun\x07ning\x1b]0;x\x07"}}, "Running"},
		{&run{stood: &peersv1.Standing{Status: "in_progress\r\x08"}}, "In progress"},
	} {
		if got := runStatus(c.started); got != c.want {
			t.Errorf("the status shows as %q, want %q", got, c.want)
		}
	}
}
