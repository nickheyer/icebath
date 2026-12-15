package app

import (
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/harness"
)

// TestWindowsKnowWhetherTheirServerSharesThisComputer verifies which servers a window counts as running on another computer.
func TestWindowsKnowWhetherTheirServerSharesThisComputer(t *testing.T) {
	for _, c := range []struct {
		reach harness.Reach
		away  bool
	}{
		{harness.Reach{}, false},
		{harness.Reach{Server: "127.0.0.1:7781", Local: true}, false},
		{harness.Reach{Server: "http://127.0.0.1:7781"}, false},
		{harness.Reach{Server: "http://[::1]:7781"}, false},
		{harness.Reach{Server: "localhost:7781"}, false},
		{harness.Reach{Server: "unix:///run/icebath/server.sock"}, false},
		{harness.Reach{Server: "https://server-a.example:7781"}, true},
		{harness.Reach{Server: "203.0.113.7:7781"}, true},
	} {
		if got := elsewhere(c.reach); got != c.away {
			t.Errorf("elsewhere(%+v) = %v, want %v", c.reach, got, c.away)
		}
	}
}
