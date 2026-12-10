package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// testAt is the fixed timestamp used by log formatting tests.
var testAt = time.Date(2026, 12, 8, 18, 30, 0, 0, time.UTC)

// testLog builds a sample room log covering replies, settings changes, and membership updates, returning the final room and events.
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

// TestChronicle verifies that chronicle formats member names using historical rosters and describes roster and settings changes accurately.
func TestChronicle(t *testing.T) {
	found, events := testLog()
	stamp := "#%d " + when(testAt) + "  "
	lines := []string{
		fmt.Sprintf(stamp, 1) + "Created room Release with members hermes and Helper.",
		fmt.Sprintf(stamp, 2) + "Nick: @helpy inspect the release",
		fmt.Sprintf(stamp, 3) + "Helper: Inspected.",
		fmt.Sprintf(stamp, 4) + "Helper answered.",
		fmt.Sprintf(stamp, 5) + "Updated room settings: lead Helper assigns each message to selected members and " +
			"purpose is \"Ship the release\". Notes:\n    Line one\n    Line two",
		fmt.Sprintf(stamp, 6) + "Updated members: reviewer joined and Helper left.",
		fmt.Sprintf(stamp, 7) + "Updated room settings: all members reply to each message and no purpose is set. No notes are " +
			"set.",
		fmt.Sprintf(stamp, 8) + "Reordered members: reviewer and hermes.",
	}
	got := chronicle(found, room.Page{Events: events, Cursor: 8, Latest: 8})
	if want := strings.Join(append([]string{"Release, events 1 to 8 of 8:"}, lines...), "\n"); got != want {
		t.Errorf("full log:\nexpected %s\ngot      %s", want, got)
	}
	// A truncated read still resolves the helper's name from the membership event inside the page.
	got = chronicle(found, room.Page{Events: events[2:6], Cursor: 6, Latest: 8, More: true})
	want := strings.Join(append(append([]string{"Release, events 3 to 6 of 8:"}, lines[2:6]...), "Events after #6 did not fit in "+
		"one response. Request fewer events to see the latest, such as /rooms log team 5."), "\n")
	if got != want {
		t.Errorf("truncated log read:\nexpected %s\ngot      %s", want, got)
	}
	// Without a membership event in the page, a departed member still displays using its name from its reply event.
	got = chronicle(found, room.Page{Events: events[2:3], Cursor: 3, Latest: 8, More: true})
	if !strings.Contains(got, "\n"+lines[2]+"\n") {
		t.Errorf("single helper reply read: expected line %q, got %s", lines[2], got)
	}
}

// TestHappenedWordsEveryKind verifies that happened formats every payload kind without falling back to the raw kind, hiding settled discussions.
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
			t.Errorf("event %s: expected formatted text, got %q", payload.Kind(), said)
		}
	}
	if said, shown := happened(room.Event{Payload: room.Activity{Discussion: "user:1", Thread: "topic", Status: room.ActivitySettled,
		Reason: "silent_round"}}, cast{}); shown {
		t.Errorf("settled discussion: expected no output, got %q", said)
	}
	if said, _ := happened(room.Event{Payload: room.Settings{Routing: room.RoutingAuto}}, cast{}); said != "Updated room settings: "+
		"the room selects members for each message and no purpose is set. No notes are set." {
		t.Errorf("automatic routing settings: got %q", said)
	}
	if said, _ := happened(room.Event{Payload: room.Membership{Members: []room.Member{{ID: "helper", Handle: "helpy"}}}}, cast{}); said !=
		"Updated members: helpy joined." {
		t.Errorf("initial roster: got %q", said)
	}
	// Routing events resolve members from the event roster and fall back to the raw ID for unknown members.
	voices := cast{roster: []room.Member{{ID: "default", Handle: "hermes"}, {ID: "helper", Handle: "helpy", Name: "Helper"}}}
	for _, check := range []struct {
		what    string
		payload room.Payload
		want    string
	}{
		{"members selected by router", room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{"helper", "default"}},
			"Routed the message to Helper and hermes."},
		{"unlisted member", room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{"gone"}},
			"Routed the message to gone."},
		{"all members selected by router", room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{}, Everyone: true},
			"Routed the message to all members."},
		{"router fallback", room.Routed{Discussion: "user:1", Thread: "topic", Members: []string{}, Everyone: true,
			Fallback: true}, "Automatic routing failed; all members will reply."},
		{"members assigned by lead", room.Assignment{Discussion: "user:1", Thread: "topic", Task: "dtask:1", Lead: "default",
			Members: []string{"helper", "default"}}, "Lead hermes assigned the message to Helper and hermes."},
		{"lead fallback", room.Assignment{Discussion: "user:1", Thread: "topic", Task: "dtask:1", Lead: "default",
			Members: []string{"default"}, Fallback: true}, "Lead hermes is handling the message directly."},
	} {
		if said, shown := happened(room.Event{Payload: check.payload}, voices); !shown || said != check.want {
			t.Errorf("%s: expected %q, got %q", check.what, check.want, said)
		}
	}
}
