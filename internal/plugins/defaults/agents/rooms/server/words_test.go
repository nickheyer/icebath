package server

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// testMessages is the count of max-length messages used to exceed the log read byte budget.
const testMessages = 40

// testVerbs creates a Verbs instance backed by a temporary store.
func testVerbs(t *testing.T) *Verbs {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	return &Verbs{config: cfg, store: store}
}

// testFine fails the test if err is non-nil.
func testFine(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// testSeats returns the initial members (hermes, Helen) and the replacement reviewer (Rita).
func testSeats() (room.Member, room.Member, room.Member) {
	return room.Member{ID: "default", Profile: "default", Handle: "hermes"},
		room.Member{ID: "helper", Profile: "helper", Handle: "helpy", Name: "Helen"},
		room.Member{ID: "reviewer", Profile: "reviewer", Handle: "reviewer", Name: "Rita"}
}

// testCutRead runs /rooms log with a count exceeding the byte budget and verifies that historical member names use the roster active at the truncation point.
func testCutRead(t *testing.T, v *Verbs, id string) {
	t.Helper()
	said, ok, err := v.Run(t.Context(), From{}, "log "+id+" 100")
	testFine(t, "reading the room log", err)
	if !ok {
		t.Fatalf("reading room log: expected ok=true, got %q", said)
	}
	if !strings.Contains(said, "Events after #") || !strings.Contains(said, "did not fit in one response") {
		t.Fatalf("reading room log: expected truncated output, got %d bytes without notice", len(said))
	}
	if !strings.Contains(said, "  Created room Release with members hermes and Helen.\n") {
		t.Errorf("reading room log: expected creation with hermes and Helen, got %q", firstLines(said))
	}
	if strings.Contains(said, "with members hermes and helper") || strings.Contains(said, "Rita") {
		t.Errorf("reading room log: expected historical names before roster edit, got %q", firstLines(said))
	}
}

// firstLines returns the first two lines of a log response.
func firstLines(said string) string {
	lines := strings.SplitN(said, "\n", 3)
	return strings.Join(lines[:min(len(lines), 2)], "\n")
}

// TestLoggedCutHostedRoom verifies that truncated log reads for hosted rooms resolve member names using the roster active at the truncation point.
func TestLoggedCutHostedRoom(t *testing.T) {
	v := testVerbs(t)
	ctx := t.Context()
	hermes, helper, reviewer := testSeats()
	// Create the room owned by the current OS user so /rooms can read it.
	subject, rule, err := v.actor()
	testFine(t, "resolving local owner", err)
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

// TestLoggedCutRoomCopy verifies that truncated log reads for room replicas resolve member names using the roster active at the truncation point.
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
	testFine(t, "ingesting room replica", err)
	testCutRead(t, v, "copy")
}
