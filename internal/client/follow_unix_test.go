//go:build unix

package client

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/server"
)

// A channel that does not answer counts as the host a client attached to only while the registry records that host's process. The
// error a look at such a channel gets is the one a real silent socket gives within a short wait, and sameHost judges it as it judges
// any look, so the rule holds without waiting out the request wait twice.
func TestASilentChannelIsTheSameHostOnlyWhileItsProcessLives(t *testing.T) {
	dir := lone(t)
	channel(t, dir, func(server.ControlRequest) []byte { return nil })
	asked, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	var answered server.Identity
	err := server.Query(asked, dir, server.VerbIdentify, nil, &answered)
	if !noAnswer(err) {
		t.Fatalf("a look at a channel that does not answer failed with %v, want it to time out", err)
	}
	joined := server.Identity{Instance: "instance-a", PID: os.Getppid()}
	if hostProcessAlive(dir, joined.PID) {
		t.Fatal("hostProcessAlive finds a host process the registry does not record")
	}
	if said := judgeLook(joined, answered, err, false); said != lookGone {
		t.Fatalf("a silent channel of a host whose process is gone is judged %d, want gone", said)
	}
	registered(t, dir, joined.PID)
	if !hostProcessAlive(dir, joined.PID) {
		t.Fatal("hostProcessAlive misses a host process the registry records")
	}
	if said := judgeLook(joined, answered, err, true); said != lookSilent {
		t.Fatalf("a silent channel of a live host is judged %d, want silent", said)
	}
	// The channel is this account's alone, so a host that stays silent while it lives is kept.
	if unsafe := inspect(dir); unsafe != nil {
		t.Fatalf("inspect(the silent channel) = %v, want nothing wrong", unsafe)
	}
}
