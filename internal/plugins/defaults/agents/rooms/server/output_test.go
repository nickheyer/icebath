package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// testAt is the time for every event in the log tests
var testAt = time.Date(2026, 12, 8, 18, 30, 0, 0, time.UTC)

// testLog returns a room log in which the helper replies, the settings make the helper the lead, a roster edit seats the reviewer in
// place of the helper, the settings change back, and a last roster edit reorders the seats. It also returns the room after the log
func testLog() (room.Room, []room.Event) {
	hermes := room.Member{ID: "default", Profile: "default", Handle: "hermes"}
	helper := room.Member{ID: "helper", Profile: "helper", Handle: "helpy", Name: "Helper"}
	reviewer := room.Member{ID: "reviewer", Profile: "reviewer", Handle: "reviewer"}
	at := room.Coordinates{Discussion: "user:1", Thread: "topic", Member: "helper", Task: "dtask:1", Turn: "d2.r0.p0.s2.m1"}
	payloads := []room.Payload{
		room.Creation{Name: "Release", Members: []string{"default", "helper"}},
		room.Message{Thread: "topic", Text: "@helpy inspect the release"},
		room.Reply{Coordinates: at, Text: "Inspected."},
		room.Settlement{Coordinates: at, Seen: 2, Reply: "e3"},
		room.Settings{Purpose: "Ship the release", Notes: "Line one\nLine two", Routing: room.RoutingLead, Lead: "helper"},
		room.Membership{Previous: []room.Member{hermes, helper}, Members: []room.Member{hermes, reviewer}, Revision: 3},
		room.Settings{Routing: room.RoutingEveryone},
		room.Membership{Previous: []room.Member{hermes, reviewer}, Members: []room.Member{reviewer, hermes}, Revision: 4},
	}
	events := make([]room.Event, len(payloads))
	for i, payload := range payloads {
		events[i] = room.Event{Room: "team", Seq: int64(i + 1), ID: fmt.Sprintf("e%d", i+1), Payload: payload, At: testAt}
	}
	events[1].Actor = room.Actor{Kind: room.ActorUser, ID: "local", Name: "Nick"}
	events[2].Actor = room.Actor{Kind: room.ActorMember, ID: "helper", Name: "Helper", Profile: "helper"}
	return room.Room{ID: "team", Name: "Release", Members: []room.Member{reviewer, hermes}}, events
}

// chronicle gives every member the name from the roster that the room seated when the event was written, and words each roster and
// settings event as what changed
func TestChronicle(t *testing.T) {
	found, events := testLog()
	stamp := "#%d " + when(testAt) + "  "
	lines := []string{
		fmt.Sprintf(stamp, 1) + "The room was made as Release, seating hermes and Helper.",
		fmt.Sprintf(stamp, 2) + "Nick: @helpy inspect the release",
		fmt.Sprintf(stamp, 3) + "Helper: Inspected.",
		fmt.Sprintf(stamp, 4) + "Helper answered.",
		fmt.Sprintf(stamp, 5) + "The room settings changed: the lead, Helper, gives each message to the members who answer it and the " +
			"purpose is \"Ship the release\". The notes say:\n    Line one\n    Line two",
		fmt.Sprintf(stamp, 6) + "The members changed: reviewer joined and Helper left.",
		fmt.Sprintf(stamp, 7) + "The room settings changed: every member answers each message and no purpose is set. The room has no " +
			"notes.",
		fmt.Sprintf(stamp, 8) + "The members were reordered: reviewer and hermes.",
	}
	got := chronicle(found, room.Page{Events: events, Cursor: 8, Latest: 8})
	if want := strings.Join(append([]string{"Release, events 1 to 8 of 8:"}, lines...), "\n"); got != want {
		t.Errorf("the whole log:\nexpected %s\ngot      %s", want, got)
	}
	// A read that stops before the log end still shows the helper by name through the roster edit in the read
	got = chronicle(found, room.Page{Events: events[2:6], Cursor: 6, Latest: 8, More: true})
	want := strings.Join(append(append([]string{"Release, events 3 to 6 of 8:"}, lines[2:6]...), "The events after #6 did not fit in "+
		"one read. A smaller count tells the newest, such as /rooms log team 5."), "\n")
	if got != want {
		t.Errorf("a read that stops before the log end:\nexpected %s\ngot      %s", want, got)
	}
	// Without a roster edit in the read, a member that left keeps its name through its reply
	got = chronicle(found, room.Page{Events: events[2:3], Cursor: 3, Latest: 8, More: true})
	if !strings.Contains(got, "\n"+lines[2]+"\n") {
		t.Errorf("a read with only the helper reply: expected the line %q, got %s", lines[2], got)
	}
}

// happened words every event kind and never falls back to the raw kind name. Only a discussion that settled shows nothing
func TestHappenedWordsEveryKind(t *testing.T) {
	at := room.Coordinates{Discussion: "user:1", Thread: "topic", Member: "helper", Task: "dtask:1", Turn: "d2.r0.p0.s2.m1"}
	for _, payload := range []room.Payload{
		room.Message{Thread: "topic", Text: "Hello."},
		room.Reply{Coordinates: at, Text: "Hi."},
		room.Start{Coordinates: at, Generation: 2},
		room.Settlement{Coordinates: at, Seen: 2, Passed: true},
		room.Failure{Coordinates: at, Seen: 2, Error: "Boom."},
		room.Cancellation{Coordinates: at, Seen: 2, Reason: "stopped"},
		room.Deferral{Coordinates: at, Seen: 2, Generation: 1, Reason: "busy"},
		room.Creation{Name: "Release", Members: []string{"helper"}},
		room.Renaming{Name: "Ship"},
		room.Disbanding{},
		room.Settings{Routing: room.RoutingAuto},
		room.Membership{Members: []room.Member{{ID: "helper", Handle: "helpy"}}, Revision: 1},
		room.Halt{Cancel: "stop-1"},
		room.Activity{Discussion: "user:1", Thread: "topic", Status: room.ActivityBounded, Reason: "max_rounds"},
		room.Continuation{Discussion: "user:1", Thread: "topic", Grant: 1},
		room.Outage{Error: "Down."},
		room.Claim{Previous: "install:a", Authority: "install:b", Epoch: 2},
		room.Loss{Previous: "install:a", Authority: "install:b", Epoch: 2},
		room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{"helper"}},
		room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{}, Everyone: true},
		room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{}, Everyone: true, Fallback: true},
		room.Assignment{Discussion: "user:1", Thread: "topic", Task: "dtask:1", Lead: "default", Members: []string{"helper"}},
		room.Assignment{Discussion: "user:1", Thread: "topic", Task: "dtask:1", Lead: "default", Members: []string{"default"},
			Fallback: true},
	} {
		said, shown := happened(room.Event{Payload: payload}, cast{})
		if !shown || said == "" || strings.Contains(said, payload.Kind()) {
			t.Errorf("the line for a %s event: expected words, got %q", payload.Kind(), said)
		}
	}
	if said, shown := happened(room.Event{Payload: room.Activity{Discussion: "user:1", Thread: "topic", Status: room.ActivitySettled,
		Reason: "silent_round"}}, cast{}); shown {
		t.Errorf("the line for a settled discussion: expected nothing, got %q", said)
	}
	if said, _ := happened(room.Event{Payload: room.Settings{Routing: room.RoutingAuto}}, cast{}); said != "The room settings changed: "+
		"the room picks the members who answer each message and no purpose is set. The room has no notes." {
		t.Errorf("the line for automatic routing: got %q", said)
	}
	if said, _ := happened(room.Event{Payload: room.Membership{Members: []room.Member{{ID: "helper", Handle: "helpy"}}}}, cast{}); said !=
		"The members changed: helpy joined." {
		t.Errorf("the line for a first roster: got %q", said)
	}
	// The pick of who takes a message names each member from the roster of the event, and an id that no roster lists as itself
	voices := cast{roster: []room.Member{{ID: "default", Handle: "hermes"}, {ID: "helper", Handle: "helpy", Name: "Helper"}}}
	for _, check := range []struct {
		what    string
		payload room.Payload
		want    string
	}{
		{"members the router picked", room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{"helper", "default"}},
			"The room gave the message to Helper and hermes."},
		{"a member no roster lists", room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{"gone"}},
			"The room gave the message to gone."},
		{"every member the router picked", room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{}, Everyone: true},
			"The room gave the message to every member."},
		{"a router call that failed", room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{}, Everyone: true,
			Fallback: true}, "The room could not pick who answers the message, so every member answers it."},
		{"members the lead picked", room.Assignment{Discussion: "user:1", Thread: "topic", Task: "dtask:1", Lead: "default",
			Members: []string{"helper", "default"}}, "The lead, hermes, gave the message to Helper and hermes."},
		{"a lead that could not pick", room.Assignment{Discussion: "user:1", Thread: "topic", Task: "dtask:1", Lead: "default",
			Members: []string{"default"}, Fallback: true}, "The lead, hermes, takes the message itself."},
	} {
		if said, shown := happened(room.Event{Payload: check.payload}, voices); !shown || said != check.want {
			t.Errorf("the line for %s: expected %q, got %q", check.what, check.want, said)
		}
	}
}
