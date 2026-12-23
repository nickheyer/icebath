package server

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
)

// TestSetLoopAndSetHeartbeatAnswerARepeatOnce verifies that SetLoop and SetHeartbeat, sent again with the same request ID, answer as the
// first request did and leave the entry the first one set, with the runs counted since, and that the same request with another request
// ID, and with none, sets the entry again from the start.
func TestSetLoopAndSetHeartbeatAnswerARepeatOnce(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	s := &service{config: cfg, loops: loops}
	ctx := t.Context()
	// counted records runs on the entry of kind, as wakeups do.
	counted := func(kind string, runs int) {
		t.Helper()
		if err := loops.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
			if kind == KindLoop {
				sets[session].Loop.Fired = runs
			} else {
				sets[session].Heartbeat.Count = runs
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// runsOf returns the runs the entry of kind holds.
	runsOf := func(kind string) int {
		t.Helper()
		set := stored(t, loops, cfg, session)
		if kind == KindLoop {
			return set.Loop.Fired
		}
		return set.Heartbeat.Count
	}
	for _, c := range []struct {
		kind, replaced string
		send           func(id string) (*loopsv1.ChangeResponse, error)
	}{
		{KindLoop, "Replaces the previous loop", func(id string) (*loopsv1.ChangeResponse, error) {
			return s.SetLoop(ctx, &loopsv1.SetLoopRequest{Session: session, Every: "1h", Prompt: "check the queue", RequestId: id})
		}},
		{KindHeartbeat, "Replaces the previous heartbeat", func(id string) (*loopsv1.ChangeResponse, error) {
			return s.SetHeartbeat(ctx, &loopsv1.SetHeartbeatRequest{Session: session, Every: "1h", Prompt: "read the inbox", RequestId: id})
		}},
	} {
		first, err := c.send("request-a")
		if err != nil {
			t.Fatalf("setting the %s = %v", c.kind, err)
		}
		if strings.Contains(first.GetMessage(), c.replaced) {
			t.Fatalf("setting the first %s says %q", c.kind, first.GetMessage())
		}
		counted(c.kind, 3)
		again, err := c.send("request-a")
		if err != nil || !proto.Equal(first, again) {
			t.Errorf("the %s request sent again = %v, %v, want the first answer %v", c.kind, again, err, first)
		}
		if runs := runsOf(c.kind); runs != 3 {
			t.Errorf("the %s request sent again left %d runs, want the 3 counted since the first request", c.kind, runs)
		}
		for _, id := range []string{"request-b", ""} {
			counted(c.kind, 3)
			answer, err := c.send(id)
			if err != nil {
				t.Fatalf("setting the %s with request ID %q = %v", c.kind, id, err)
			}
			if runs := runsOf(c.kind); runs != 0 || !strings.Contains(answer.GetMessage(), c.replaced) {
				t.Errorf("setting the %s with request ID %q left %d runs and said %q, want it set again with none", c.kind, id, runs,
					answer.GetMessage())
			}
		}
	}
}
