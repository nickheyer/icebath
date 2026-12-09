package server

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// testMessages counts the messages at the text size limit in each room log below, more than one log read takes within its byte budget
const testMessages = 40

// testVerbs returns the rooms verbs over a store under a settings folder that the test owns, closed when the test ends
func testVerbs(t *testing.T) *Verbs {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	return &Verbs{config: cfg, store: store}
}

// testFine stops the test on an unexpected error
func testFine(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// testSeats returns hermes and the helper Helen, who sit in the room first, and the reviewer Rita, who takes the seat that the helper
// leaves
func testSeats() (room.Member, room.Member, room.Member) {
	return room.Member{ID: "default", Profile: "default", Handle: "hermes"},
		room.Member{ID: "helper", Profile: "helper", Handle: "helpy", Name: "Helen"},
		room.Member{ID: "reviewer", Profile: "reviewer", Handle: "reviewer", Name: "Rita"}
}

// testCutRead runs /rooms log on the room with a count that passes the byte budget for one read. The read must stop short of the
// roster edit at the log end. The room creation must then name hermes and Helen, the members that the room seated when the read ends
func testCutRead(t *testing.T, v *Verbs, id string) {
	t.Helper()
	said, ok, err := v.Run(t.Context(), From{}, "log "+id+" 100")
	testFine(t, "reading the room log", err)
	if !ok {
		t.Fatalf("reading the room log: expected the words understood, got %q", said)
	}
	if !strings.Contains(said, "The events after #") || !strings.Contains(said, "did not fit in one read") {
		t.Fatalf("reading the room log: expected a read that the byte budget cut short, got %d bytes without the note", len(said))
	}
	if !strings.Contains(said, "  The room was made as Release, seating hermes and Helen.\n") {
		t.Errorf("reading the room log: expected the room made with hermes and Helen, got the first lines %q", firstLines(said))
	}
	if strings.Contains(said, "seating hermes and helper") || strings.Contains(said, "Rita") {
		t.Errorf("reading the room log: expected every name from the roster before the edit, got the first lines %q", firstLines(said))
	}
}

// firstLines returns the first two lines in a log answer, which carry the header and the room creation
func firstLines(said string) string {
	lines := strings.SplitN(said, "\n", 3)
	return strings.Join(lines[:min(len(lines), 2)], "\n")
}

// When the byte budget cuts a hosted room read short, the log calls each member by the roster that the room seated at the last event
// in the read, so a roster edit after the read never renames the members in it
func TestLoggedCutHostedRoom(t *testing.T) {
	v := testVerbs(t)
	ctx := t.Context()
	hermes, helper, reviewer := testSeats()
	// The room is made as the verbs make it, owned by the user this icebath runs as, so /rooms reads it
	subject, rule, err := v.actor()
	testFine(t, "naming the owner of this computer", err)
	made, _, err := v.store.Create(ctx, room.Spec{ID: "team", Name: "Release", Members: []room.Member{hermes, helper},
		Owner: &room.OwnerClaim{Epoch: 1, Actor: subject, Rule: rule}})
	testFine(t, "making the room", err)
	text := strings.Repeat("a", policy.MaxTextBytes)
	for i := range testMessages {
		draft, err := policy.Say(made, fmt.Sprintf("m%d", i), room.Actor{Name: "Nick"}, "", text, nil)
		testFine(t, "drafting a message", err)
		_, _, err = v.store.Append(ctx, draft)
		testFine(t, "posting a message", err)
	}
	found, err := v.store.Room(ctx, "team", false)
	testFine(t, "reading the room before the roster edit", err)
	_, _, err = v.store.ReplaceMembers(ctx, found.Binding(), "roster", []room.Member{hermes, reviewer}, found.Revision, found.Latest, true)
	testFine(t, "editing the roster", err)
	testCutRead(t, v, "team")
}

// When the byte budget cuts a room copy read short, the roster edit after the read is found among the copy events, so the log calls
// each member in the copy the same way
func TestLoggedCutRoomCopy(t *testing.T) {
	v := testVerbs(t)
	hermes, helper, reviewer := testSeats()
	text := strings.Repeat("a", policy.MaxTextBytes)
	payloads := []room.Payload{room.Creation{Name: "Release", Members: []string{hermes.ID, helper.ID}}}
	for range testMessages {
		payloads = append(payloads, room.Message{Thread: policy.Thread, Text: text})
	}
	payloads = append(payloads, room.Membership{Previous: []room.Member{hermes, helper}, Members: []room.Member{hermes, reviewer},
		Revision: 1})
	events := make([]room.Event, len(payloads))
	for i, payload := range payloads {
		actor := room.Actor{Kind: room.ActorSystem, ID: "room-control"}
		if _, said := payload.(room.Message); said {
			actor = room.Actor{Kind: room.ActorUser, ID: "local", Name: "Nick"}
		}
		events[i] = room.Event{Room: "copy", Seq: int64(i + 1), ID: fmt.Sprintf("e%d", i+1), Actor: actor, Epoch: 1, Payload: payload,
			At: testAt}
	}
	_, err := v.store.Ingest(t.Context(), room.Pushed{Room: "copy", Name: "Release", Members: []room.Member{hermes, reviewer},
		Authority: "install:home", Epoch: 1, Latest: int64(len(events)), Events: events, Home: "home", Label: "Home", Profile: "default"})
	testFine(t, "keeping the room copy", err)
	testCutRead(t, v, "copy")
}
