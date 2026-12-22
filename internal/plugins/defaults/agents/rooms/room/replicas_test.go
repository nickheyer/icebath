package room

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// testSync ingests a test replication batch from install:home for room id at epoch.
func testSync(t *testing.T, s *Store, id string, epoch int64, events ...Event) (int64, error) {
	t.Helper()
	var latest int64
	for _, event := range events {
		latest = max(latest, event.Seq)
	}
	return s.Ingest(t.Context(), Pushed{Room: id, Name: "Shared " + id, Members: testMembers(), Authority: "install:home", Epoch: epoch,
		Latest: latest, Events: events, Home: "install:home", Label: "Home", Profile: "default"})
}

// testSent constructs a replicated Event from install:home at seq.
func testSent(seq int64, id string, actor Actor, epoch int64, payload Payload) Event {
	return Event{Seq: seq, ID: id, Actor: actor, Epoch: epoch, Payload: payload, At: time.UnixMilli(1000 * seq)}
}

// testMade returns the initial room creation event for room id.
func testMade(id string) Event {
	return testSent(1, "system:room-created", system(), 1, Creation{Name: "Shared " + id, Members: []string{"ann", "bob"}})
}

// testSaid returns a user message event at seq and epoch 1.
func testSaid(seq int64, id, text string) Event {
	return testSent(seq, id, Actor{Kind: ActorUser, ID: "local", Name: "Nick"}, 1, Message{Thread: "main", Text: text})
}

// testHalted returns a host halt event at seq and epoch 1.
func testHalted(seq int64, id string) Event {
	return testSent(seq, id, Actor{Kind: ActorHost, ID: "install:home"}, 1, Halt{Cancel: id})
}

// testCopied reads all replicated events for room id in a single page and returns their sequence numbers and More flag.
func testCopied(t *testing.T, s *Store, id string) ([]int64, bool) {
	t.Helper()
	page, err := s.ReplicaEvents(t.Context(), id, 0, PageLimit)
	testOK(t, "reading replica for room "+id, err)
	seqs := []int64{}
	for _, event := range page.Events {
		seqs = append(seqs, event.Seq)
	}
	return seqs, page.More
}

// TestIngestRefusesWhatAHomeNeverWrites verifies that invalid replicated events are rejected with clear errors while preserving earlier events in the batch.
func TestIngestRefusesWhatAHomeNeverWrites(t *testing.T) {
	reply := Reply{Coordinates: Coordinates{Discussion: "user:1", Thread: "main", Member: "ann", Task: "task-1", Turn: "turn-1"}, Text: "hi"}
	_, inner := Decode(KindMessage, `{"thread":"bad thread","text":"hi"}`)
	if inner == nil {
		t.Fatal("decoding message with malformed thread: expected refusal, got nil")
	}
	cases := []struct {
		name  string
		epoch int64
		sent  []Event
		kept  int64
		want  string
	}{
		{"payload over size limit", 1, []Event{testMade("big"), testSaid(2, "m", strings.Repeat("a", MaxEventBytes))}, 1,
			"Event 2 sent for room big exceeds the room event size limit."},
		{"author over size limit", 1, []Event{testMade("wide"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local",
			Name: strings.Repeat("n", maxActorBytes)}, 1, Message{Thread: "main", Text: "hi"})}, 1,
			"Event 2 sent for room wide exceeds the room event size limit."},
		{"payload rejected by Decode", 1, []Event{testMade("bent"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local"}, 1,
			Message{Thread: "bad thread", Text: "hi"})}, 1, "Invalid event 2 sent for room bent: " + inner.Error()},
		{"wrong actor kind", 1, []Event{testMade("kind"), testSent(2, "m", Actor{Kind: ActorMember, ID: "ann"}, 1,
			Message{Thread: "main", Text: "hi"})}, 1,
			"A message.user event requires actor kind user; event 2 sent for room kind is invalid."},
		{"reply by wrong member", 1, []Event{testMade("other"), testSent(2, "r", Actor{Kind: ActorMember, ID: "bob"}, 1, reply)}, 1,
			"A reply must be authored by its assigned member; event 2 sent for room other is invalid."},
		{"author name with surrounding spaces", 1, []Event{testMade("spaced"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local",
			Name: " Nick"}, 1, Message{Thread: "main", Text: "hi"})}, 1,
			"Author names cannot exceed 200 characters or have leading or trailing spaces; event 2 sent for room spaced is invalid."},
		{"invalid author profile", 1, []Event{testMade("profile"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local",
			Profile: "a b"}, 1, Message{Thread: "main", Text: "hi"})}, 1,
			`"a b" is not a valid profile name.`},
		{"host actor with extra fields", 1, []Event{testMade("named"), testSent(2, "h", Actor{Kind: ActorHost, ID: "install:home",
			Profile: "default"}, 1, Halt{Cancel: "h"})}, 1, "Host event 2 sent for room named cannot specify a display name or profile."},
		{"host event by wrong host", 1, []Event{testMade("foreign"), testSent(2, "h", Actor{Kind: ActorHost, ID: "install:other"}, 1,
			Halt{Cancel: "h"})}, 1,
			"Host event 2 sent for room foreign is authored by install:other, but install:home hosts the room at epoch 1."},
		{"system event with wrong actor", 1, []Event{testMade("forged"), testSent(2, "n", Actor{Kind: ActorSystem, ID: "someone"}, 1,
			Renaming{Name: "New"})}, 1, "System event 2 sent for room forged has an invalid actor."},
		{"authority loss event", 1, []Event{testMade("lost"), testSent(2, lossID(2), handover(), 1, Loss{Previous: "install:home",
			Authority: "install:next", Epoch: 2})}, 1,
			"Event 2 sent for room lost records authority loss, which a host never replicates."},
		{"duplicate creation", 1, []Event{testMade("twice"), testSent(2, "again", system(), 1, Creation{Name: "Shared twice"})}, 1,
			"Event 2 sent for room twice is invalid: a room log must start with a single creation event."},
		{"missing initial creation", 1, []Event{testSaid(1, "m", "hi")}, 0,
			"Event 1 sent for room headless is invalid: a room log must start with a single creation event."},
		{"creation past epoch 1", 2, []Event{testSent(1, "system:room-created", system(), 2, Creation{Name: "Shared late"})}, 0,
			"Room late must be created at epoch 1, not epoch 2."},
		{"epoch past room epoch", 1, []Event{testMade("ahead"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local"}, 2,
			Message{Thread: "main", Text: "hi"})}, 1, "Event 2 sent for room ahead has epoch 2, outside 1..1."},
		{"new epoch without claim", 2, []Event{testMade("drift"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local"}, 2,
			Message{Thread: "main", Text: "hi"})}, 1,
			"Event 2 sent for room drift has epoch 2 instead of 1; only an authority claim starts a new epoch."},
		{"non-consecutive claim epoch", 3, []Event{testMade("leap"), testSent(2, claimID(3), handover(), 3, Claim{Previous: "install:old",
			Authority: "install:home", Epoch: 3})}, 1,
			"Event 2 sent for room leap claims authority at a non-consecutive epoch."},
		{"claim for wrong host", 2, []Event{testMade("usurped"), testSent(2, claimID(2), handover(), 2, Claim{Previous: "install:old",
			Authority: "install:other", Epoch: 2})}, 1,
			"Event 2 sent for room usurped claims authority for install:other, but install:home hosts the room at epoch 2."},
		{"event after disbanding", 1, []Event{testMade("gone"), testSent(2, "system:room-disbanded", system(), 1, Disbanding{}),
			testSaid(3, "m", "hi")}, 2, "Room gone was disbanded at event 2, so event 3 cannot follow."},
		{"duplicate id against replica", 1, []Event{testMade("taken"), testSaid(2, "system:room-created", "hi")}, 1,
			"Event 2 sent for room taken duplicates event ID system:room-created already in the replica."},
		{"duplicate id within batch", 1, []Event{testMade("echo"), testSaid(2, "m", "hi"), testSaid(3, "m", "again")}, 2,
			"Event 3 sent for room echo duplicates event ID m already in the replica."},
		{"event for another room", 1, []Event{testMade("mixed"), {Room: "elsewhere", Seq: 2, ID: "m", Actor: Actor{Kind: ActorUser,
			ID: "local"}, Epoch: 1, Payload: Message{Thread: "main", Text: "hi"}}}, 1,
			"Event 2 sent for room mixed belongs to room elsewhere."},
		{"event without payload", 1, []Event{testMade("empty"), {Seq: 2, ID: "m", Actor: Actor{Kind: ActorUser, ID: "local"},
			Epoch: 1}}, 1, "Event 2 sent for room empty has no payload."},
		{"sequence gap", 1, []Event{testMade("gap"), testSaid(3, "m", "hi")}, 1,
			"Events sent for room gap start at 3, but this replica stops at 1."},
	}
	ids := []string{"big", "wide", "bent", "kind", "other", "spaced", "profile", "named", "foreign", "forged", "lost", "twice", "headless",
		"late", "ahead", "drift", "leap", "usurped", "gone", "taken", "echo", "mixed", "empty", "gap"}
	if len(ids) != len(cases) {
		t.Fatalf("test setup lists %d room IDs for %d cases", len(ids), len(cases))
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := testStore(t)
			id := ids[i]
			stored, err := testSync(t, s, id, c.epoch, c.sent...)
			testWords(t, "ingesting sync", err, c.want)
			testSame(t, "highest stored seq", stored, c.kept)
			copied, err := s.Replica(t.Context(), id, true)
			testOK(t, "reading replica after refusal", err)
			testSame(t, "replica latest seq", copied.Room.Latest, c.kept)
			seqs, more := testCopied(t, s, id)
			want := []int64{}
			for seq := int64(1); seq <= c.kept; seq++ {
				want = append(want, seq)
			}
			testDeep(t, "stored replica seqs", seqs, want)
			testTrue(t, "single-page read complete", !more)
		})
	}
}

// TestIngestReadsOnPastARefusedEvent verifies replica reads remain usable after a rejected event and subsequent valid syncs resume cleanly.
func TestIngestReadsOnPastARefusedEvent(t *testing.T) {
	s := testStore(t)
	stored, err := testSync(t, s, "copy", 1, testMade("copy"), testSaid(2, "first", "hi"),
		testSaid(3, "huge", strings.Repeat("a", MaxEventBytes+1)), testSaid(4, "after", "later"))
	testRefused(t, "ingesting oversized event", err, ErrInvalid)
	testSame(t, "highest stored seq", stored, 2)
	seqs, more := testCopied(t, s, "copy")
	testDeep(t, "stored seqs after refusal", seqs, []int64{1, 2})
	testTrue(t, "single-page read complete after refusal", !more)
	stored, err = testSync(t, s, "copy", 1, testSaid(3, "smaller", "hi again"), testSaid(4, "after", "later"))
	testOK(t, "ingesting follow-up batch", err)
	testSame(t, "highest stored seq after follow-up", stored, 4)
	seqs, more = testCopied(t, s, "copy")
	testDeep(t, "stored seqs after follow-up", seqs, []int64{1, 2, 3, 4})
	testTrue(t, "single-page read complete after follow-up", !more)
}

// TestIngestKeepsTheLimitsOfTheHome verifies replica enforcement of event-count, byte-size, host-reserve, and disbanding quotas.
func TestIngestKeepsTheLimitsOfTheHome(t *testing.T) {
	s := testStore(t)
	_, err := testSync(t, s, "full", 1, testMade("full"))
	testOK(t, "ingesting creation", err)
	fill := func(seq int64) {
		testExec(t, s, `INSERT INTO replica_events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, `+
			`?, ?)`, "full", seq, fmt.Sprintf("filled-%d", seq), KindMessage, `{"kind":"user","id":"local"}`, 1,
			`{"thread":"main","text":"hi"}`, 1000)
		testExec(t, s, `UPDATE replicas SET last_seq = ?, latest_seq = ? WHERE room_id = ?`, seq, seq, "full")
	}
	fill(MaxEvents)
	_, err = testSync(t, s, "full", 1, testSaid(MaxEvents+1, "late", "hi"))
	testWords(t, "ingesting message past event limit", err, "Replica for room full cannot accept more events.")
	stored, err := testSync(t, s, "full", 1, testHalted(MaxEvents+1, "stop-a"))
	testOK(t, "ingesting halt within host reserve", err)
	testSame(t, "stored halt seq", stored, MaxEvents+1)
	fill(MaxEvents + reserveEvents)
	_, err = testSync(t, s, "full", 1, testHalted(MaxEvents+reserveEvents+1, "stop-b"))
	testWords(t, "ingesting halt past host reserve", err, "Replica for room full cannot accept more events.")
	stored, err = testSync(t, s, "full", 1, testSent(MaxEvents+reserveEvents+1, "system:room-disbanded", system(), 1, Disbanding{}))
	testOK(t, "ingesting disbanding past reserve", err)
	testSame(t, "stored disbanding seq", stored, MaxEvents+reserveEvents+1)

	_, err = testSync(t, s, "bytes", 1, testMade("bytes"))
	testOK(t, "ingesting creation for byte-limit room", err)
	testExec(t, s, `UPDATE replicas SET event_bytes = ? WHERE room_id = ?`, maxRoomBytes-10, "bytes")
	_, err = testSync(t, s, "bytes", 1, testSaid(2, "late", "hi"))
	testWords(t, "ingesting message past byte limit", err, "Replica for room bytes cannot accept more events.")
	stored, err = testSync(t, s, "bytes", 1, testHalted(2, "stop-c"))
	testOK(t, "ingesting halt past byte limit", err)
	testSame(t, "stored halt seq past byte limit", stored, 2)
}

// TestReplicaEventsRefusesAnEventTooLargeToRead verifies that an oversized stored event returns a skip error rather than an empty page with More set.
func TestReplicaEventsRefusesAnEventTooLargeToRead(t *testing.T) {
	s := testStore(t)
	_, err := testSync(t, s, "old", 1, testMade("old"))
	testOK(t, "ingesting creation", err)
	testExec(t, s, `INSERT INTO replica_events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"old", 2, "huge", KindMessage, `{"kind":"user","id":"local"}`, 1, `{"thread":"main","text":"`+strings.Repeat("a", pageBytes)+`"}`, 2000)
	testExec(t, s, `INSERT INTO replica_events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"old", 3, "after", KindMessage, `{"kind":"user","id":"local"}`, 1, `{"thread":"main","text":"hi"}`, 3000)
	testExec(t, s, `UPDATE replicas SET last_seq = 3, latest_seq = 3 WHERE room_id = ?`, "old")
	page, err := s.ReplicaEvents(t.Context(), "old", 0, PageLimit)
	testOK(t, "reading replica from start", err)
	testSame(t, "events before oversized entry", len(page.Events), 1)
	testTrue(t, "more flag before oversized entry", page.More)
	_, err = s.ReplicaEvents(t.Context(), "old", page.Cursor, PageLimit)
	testWords(t, "reading oversized entry", err, "Event 2 in replica of room Shared old is too large to read; resume after seq 2 to skip it.")
	page, err = s.ReplicaEvents(t.Context(), "old", 2, PageLimit)
	testOK(t, "reading after oversized entry", err)
	seqs := []int64{}
	for _, event := range page.Events {
		seqs = append(seqs, event.Seq)
	}
	testTrue(t, "read after oversized entry reaches end", slices.Equal(seqs, []int64{3}) && !page.More)
}

// TestARemovedCopySaysWhy verifies that a copy its host stops sharing, and a disbanded copy past ReplicaDisbandedKept, leave a record that
// makes a later read say why the copy went, that sharing the room again clears the record, and that a record goes after uncopiedKept.
func TestARemovedCopySaysWhy(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	_, err := testSync(t, s, "copy", 1, testMade("copy"))
	testOK(t, "ingesting the copy", err)
	dropped, err := s.DropReplica(ctx, "copy", "install:home")
	testOK(t, "dropping the copy", err)
	testTrue(t, "copy dropped", dropped)
	_, err = s.Replica(ctx, "copy", true)
	testRefused(t, "reading the dropped copy", err, ErrUncopied)
	testTrue(t, "a dropped copy still counts as no room", errors.Is(err, ErrNoRoom) && !errors.Is(err, ErrExpired))
	testSame(t, "words for the dropped copy", err.Error(),
		"Home stopped sharing room Shared copy with this icebath, so its copy here was removed.")
	_, err = s.Room(ctx, "copy", true)
	testRefused(t, "reading the dropped copy as a hosted room", err, ErrUncopied)
	_, err = s.Room(ctx, "never", true)
	testTrue(t, "an unknown room is plain not found", errors.Is(err, ErrNoRoom) && !errors.Is(err, ErrUncopied))
	// Sharing the room again makes it readable and forgets why the old copy went.
	_, err = testSync(t, s, "copy", 1, testMade("copy"))
	testOK(t, "ingesting the copy again", err)
	_, err = s.Replica(ctx, "copy", true)
	testOK(t, "reading the copy shared again", err)
	testSame(t, "records after sharing again", testValue[int](t, s, `SELECT COUNT(*) FROM uncopied`), 0)
	// A disbanded copy past its retention goes with its own words.
	testExec(t, s, `UPDATE replicas SET disbanded_at = ? WHERE room_id = 'copy'`,
		time.Now().Add(-ReplicaDisbandedKept-time.Hour).UnixMilli())
	gone, err := s.PruneReplicas(ctx)
	testOK(t, "pruning the disbanded copy", err)
	testSame(t, "pruned copies", gone, 1)
	_, err = s.Room(ctx, "copy", true)
	testRefused(t, "reading the pruned copy", err, ErrUncopied)
	testSame(t, "words for the pruned copy", err.Error(),
		"Home disbanded room Shared copy, and this icebath removed its copy after keeping it for 24 hours.")
	// The record goes once it is older than uncopiedKept.
	testExec(t, s, `UPDATE uncopied SET uncopied_at = ?`, time.Now().Add(-uncopiedKept-time.Hour).UnixMilli())
	_, err = s.PruneReplicas(ctx)
	testOK(t, "pruning old records", err)
	_, err = s.Room(ctx, "copy", true)
	testTrue(t, "a forgotten copy is plain not found", errors.Is(err, ErrNoRoom) && !errors.Is(err, ErrUncopied))
}

// TestIngestTakesOverADemotedRoomInOneStep verifies that Ingest replaces a room this icebath hosted before another host took it over
// with the replica in the same write, removing its hosted sessions and leaving the removal records empty.
func TestIngestTakesOverADemotedRoomInOneStep(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	testRoom(t, s, "room")
	testOK(t, "seating a session", s.Seat(ctx, "room", "ann", "s-1"))
	_, err := s.Demote(ctx, "room", "install:home", 2)
	testOK(t, "demoting the room", err)
	_, err = testSync(t, s, "room", 2, testMade("room"))
	testOK(t, "ingesting the room from its new host", err)
	copied, err := s.Replica(ctx, "room", true)
	testOK(t, "reading the room as a copy", err)
	testSame(t, "copy host", copied.Room.Authority, "install:home")
	testSame(t, "hosted rows left", testValue[int](t, s, `SELECT COUNT(*) FROM rooms WHERE id = 'room'`), 0)
	testSame(t, "sessions left", testValue[int](t, s, `SELECT COUNT(*) FROM sessions WHERE room_id = 'room'`), 0)
	testSame(t, "removal records", testValue[int](t, s, `SELECT COUNT(*) FROM uncopied`), 0)
}
