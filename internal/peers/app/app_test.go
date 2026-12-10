package app

import (
	"errors"
	"testing"

	peersv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/peers/v1"
)

// TestPeerTextShowsOnOneSafeLine verifies plain strips escape sequences, control characters, and newlines.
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

// TestRunStatusShowsPeerTextSafely verifies runStatus formats sanitized remote status strings and fallback states.
func TestRunStatusShowsPeerTextSafely(t *testing.T) {
	for _, c := range []struct {
		started *run
		want    string
	}{
		{&run{}, "Starting"},
		{&run{err: errors.New("peer did not respond")}, "Status unknown"},
		{&run{stood: &peersv1.Standing{Status: "waiting_for_approval"}}, "Waiting for approval"},
		{&run{stood: &peersv1.Standing{Status: "\x1b[2Jrun\x07ning\x1b]0;x\x07"}}, "Running"},
		{&run{stood: &peersv1.Standing{Status: "in_progress\r\x08"}}, "In progress"},
	} {
		if got := runStatus(c.started); got != c.want {
			t.Errorf("runStatus() = %q, want %q", got, c.want)
		}
	}
}
