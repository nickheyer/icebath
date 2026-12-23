package server

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// TestTurnEndFollowsTheRunItsTurnRanOn verifies where an editor window queues a turn's end. A turn of a run the window still has a
// place on ends among that run's events, behind everything the turn said, even after the window moved on to the run of a new
// session. A turn of a run the window watches no more, and a turn that never reached a run, end on their own.
func TestTurnEndFollowsTheRunItsTurnRanOn(t *testing.T) {
	placed := func(r *run) place {
		at := place{run: r, events: make(chan *agentv1.WatchResponse), behind: newBacklog()}
		r.watchers[at.events] = at.behind
		return at
	}
	old := &run{watchers: map[chan *agentv1.WatchResponse]*backlog{}}
	next := &run{watchers: map[chan *agentv1.WatchResponse]*backlog{}}
	gone := &run{watchers: map[chan *agentv1.WatchResponse]*backlog{}}
	first, second := placed(old), placed(next)
	w := &window{trail: []place{first, second}, marks: map[*agentv1.WatchResponse]acp.End{}, poke: make(chan struct{}, 1),
		turns: map[string]*ticket{"t-old": {}, "t-next": {}, "t-gone": {}, "t-none": {}, "t-left": {}}}

	// The window moved on to next, and the turn that ran on old still ends among old's events.
	w.mark(old, acp.End{ID: "t-old"})
	w.mark(next, acp.End{ID: "t-next"})
	for name, at := range map[string]place{"old": first, "next": second} {
		queued := at.behind.take()
		if len(queued) != 1 {
			t.Fatalf("the %s run's backlog holds %d events, want its turn's end alone", name, len(queued))
		}
		if end, marked := w.marks[queued[0]]; !marked || end.ID != "t-"+name {
			t.Errorf("the %s run's queued event marks %+v (marked %t), want the end of t-%s", name, end, marked, name)
		}
	}
	if len(w.late) != 0 {
		t.Fatalf("ends sent on their own = %+v, want none while both runs are watched", w.late)
	}

	// A run the window has no place on, no run at all, and a run whose events the window stopped taking.
	w.mark(gone, acp.End{ID: "t-gone"})
	w.mark(nil, acp.End{ID: "t-none"})
	delete(old.watchers, first.events)
	w.mark(old, acp.End{ID: "t-left"})
	if len(w.late) != 3 || w.late[0].ID != "t-gone" || w.late[1].ID != "t-none" || w.late[2].ID != "t-left" {
		t.Fatalf("ends sent on their own = %+v, want t-gone, t-none and t-left in order", w.late)
	}
	if queued := first.behind.take(); len(queued) != 0 {
		t.Errorf("the run the window left got %d more events, want none", len(queued))
	}
	select {
	case <-w.poke:
	default:
		t.Error("an end sent on its own did not wake the forwarder")
	}
	if len(w.turns) != 0 {
		t.Errorf("turns still open after every end = %d, want none", len(w.turns))
	}
}
