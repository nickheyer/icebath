package room

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// testSync keeps what install:home sends for its room id at the epoch given: the events, with the latest seq the newest of them
func testSync(t *testing.T, s *Store, id string, epoch int64, events ...Event) (int64, error) {
	t.Helper()
	var latest int64
	for _, event := range events {
		latest = max(latest, event.Seq)
	}
	return s.Ingest(t.Context(), Pushed{Room: id, Name: "Shared " + id, Members: testMembers(), Authority: "install:home", Epoch: epoch,
		Latest: latest, Events: events, Home: "install:home", Label: "Home", Profile: "default"})
}

// testSent is one event that install:home sends, written at the seq given
func testSent(seq int64, id string, actor Actor, epoch int64, payload Payload) Event {
	return Event{Seq: seq, ID: id, Actor: actor, Epoch: epoch, Payload: payload, At: time.UnixMilli(1000 * seq)}
}

// testMade is the creation of the room id, the first event of its log
func testMade(id string) Event {
	return testSent(1, "system:room-created", system(), 1, Creation{Name: "Shared " + id, Members: []string{"ann", "bob"}})
}

// testSaid is a message of the user at the seq given, at epoch 1
func testSaid(seq int64, id, text string) Event {
	return testSent(seq, id, Actor{Kind: ActorUser, ID: "local", Name: "Nick"}, 1, Message{Thread: "main", Text: text})
}

// testHalted is a stop of the room's work that install:home writes at the seq given, at epoch 1
func testHalted(seq int64, id string) Event {
	return testSent(seq, id, Actor{Kind: ActorHost, ID: "install:home"}, 1, Halt{Cancel: id})
}

// testCopied reads the whole copy of the room id in one read: the seqs of its events and whether the copy goes on past them
func testCopied(t *testing.T, s *Store, id string) ([]int64, bool) {
	t.Helper()
	page, err := s.ReplicaEvents(t.Context(), id, 0, PageLimit)
	testOK(t, "reading the copy of the room "+id, err)
	seqs := []int64{}
	for _, event := range page.Events {
		seqs = append(seqs, event.Seq)
	}
	return seqs, page.More
}

// A pushed event that a hosted room would never write is refused with words that say why, every event before it stays kept with the
// rest of the sync, and the copy reads whole without stalling at the refused event, then takes the next events the home sends
func TestIngestRefusesWhatAHomeNeverWrites(t *testing.T) {
	reply := Reply{Coordinates: Coordinates{Discussion: "user:1", Thread: "main", Member: "ann", Task: "task-1", Turn: "turn-1"}, Text: "hi"}
	_, inner := Decode(KindMessage, `{"thread":"bad thread","text":"hi"}`)
	if inner == nil {
		t.Fatal("decoding a message with a malformed thread: expected a refusal, got none")
	}
	cases := []struct {
		name  string
		epoch int64
		sent  []Event
		kept  int64
		want  string
	}{
		{"payload over the size limit", 1, []Event{testMade("big"), testSaid(2, "m", strings.Repeat("a", MaxEventBytes))}, 1,
			"The event 2 sent for the room big is over the size limit for a room event."},
		{"author over the size limit", 1, []Event{testMade("wide"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local",
			Name: strings.Repeat("n", maxActorBytes)}, 1, Message{Thread: "main", Text: "hi"})}, 1,
			"The event 2 sent for the room wide is over the size limit for a room event."},
		{"payload that Decode refuses", 1, []Event{testMade("bent"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local"}, 1,
			Message{Thread: "bad thread", Text: "hi"})}, 1, "The event 2 sent for the room bent is not valid. " + inner.Error()},
		{"author of another kind", 1, []Event{testMade("kind"), testSent(2, "m", Actor{Kind: ActorMember, ID: "ann"}, 1,
			Message{Thread: "main", Text: "hi"})}, 1,
			"A message.user event is written by the user, so the event 2 sent for the room kind is not valid."},
		{"reply by another member", 1, []Event{testMade("other"), testSent(2, "r", Actor{Kind: ActorMember, ID: "bob"}, 1, reply)}, 1,
			"A reply must be written by its own member, so the event 2 sent for the room other is not valid."},
		{"author name with spaces around it", 1, []Event{testMade("spaced"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local",
			Name: " Nick"}, 1, Message{Thread: "main", Text: "hi"})}, 1,
			"An event author's name has 200 characters at most and no spaces around it, so the event 2 sent for the room spaced is not valid."},
		{"author profile not an id", 1, []Event{testMade("profile"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local",
			Profile: "a b"}, 1, Message{Thread: "main", Text: "hi"})}, 1,
			`"a b" is not a valid event author profile. It has up to 128 letters, digits, dots, dashes, underscores and colons, and starts ` +
				"with a letter or a digit."},
		{"host named with more than its id", 1, []Event{testMade("named"), testSent(2, "h", Actor{Kind: ActorHost, ID: "install:home",
			Profile: "default"}, 1, Halt{Cancel: "h"})}, 1, "The event 2 sent for the room named names its host with more than the host's id."},
		{"host event by another host", 1, []Event{testMade("foreign"), testSent(2, "h", Actor{Kind: ActorHost, ID: "install:other"}, 1,
			Halt{Cancel: "h"})}, 1,
			"The event 2 sent for the room foreign is written by install:other, but install:home hosts the room at the epoch 1."},
		{"room change the room did not write", 1, []Event{testMade("forged"), testSent(2, "n", Actor{Kind: ActorSystem, ID: "someone"}, 1,
			Renaming{Name: "New"})}, 1, "The event 2 sent for the room forged changes the room, but the room itself did not write it."},
		{"loss of the room", 1, []Event{testMade("lost"), testSent(2, lossID(2), handover(), 1, Loss{Previous: "install:home",
			Authority: "install:next", Epoch: 2})}, 1,
			"The event 2 sent for the room lost says that the room's home gave the room up, which a home never sends to a copy."},
		{"second creation", 1, []Event{testMade("twice"), testSent(2, "again", system(), 1, Creation{Name: "Shared twice"})}, 1,
			"A room log starts with the room's creation and has it only once, so the event 2 sent for the room twice is not valid."},
		{"log that does not start with the creation", 1, []Event{testSaid(1, "m", "hi")}, 0,
			"A room log starts with the room's creation and has it only once, so the event 1 sent for the room headless is not valid."},
		{"creation past epoch 1", 2, []Event{testSent(1, "system:room-created", system(), 2, Creation{Name: "Shared late"})}, 0,
			"The room late was made at the epoch 1, but its creation was sent at the epoch 2."},
		{"epoch past the room's epoch", 1, []Event{testMade("ahead"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local"}, 2,
			Message{Thread: "main", Text: "hi"})}, 1, "The event 2 sent for the room ahead is at the epoch 2, outside 1 to the room's epoch 1."},
		{"new epoch without a takeover", 2, []Event{testMade("drift"), testSent(2, "m", Actor{Kind: ActorUser, ID: "local"}, 2,
			Message{Thread: "main", Text: "hi"})}, 1,
			"The event 2 sent for the room drift is at the epoch 2, but the event before it is at the epoch 1, and only a takeover starts a " +
				"new epoch."},
		{"takeover past the next epoch", 3, []Event{testMade("leap"), testSent(2, claimID(3), handover(), 3, Claim{Previous: "install:old",
			Authority: "install:home", Epoch: 3})}, 1,
			"The event 2 sent for the room leap takes the room over at an epoch that does not come right after the epoch of the event " +
				"before it."},
		{"takeover by another host", 2, []Event{testMade("usurped"), testSent(2, claimID(2), handover(), 2, Claim{Previous: "install:old",
			Authority: "install:other", Epoch: 2})}, 1,
			"The event 2 sent for the room usurped hands the room to install:other, but install:home hosts it at the epoch 2."},
		{"event after the disbanding", 1, []Event{testMade("gone"), testSent(2, "system:room-disbanded", system(), 1, Disbanding{}),
			testSaid(3, "m", "hi")}, 2, "The room gone was disbanded at the event 2, so its log has no event 3."},
		{"id the copy has", 1, []Event{testMade("taken"), testSaid(2, "system:room-created", "hi")}, 1,
			"The event 2 sent for the room taken has the id system:room-created, which an earlier event in the copy has."},
		{"id an earlier event of the sync has", 1, []Event{testMade("echo"), testSaid(2, "m", "hi"), testSaid(3, "m", "again")}, 2,
			"The event 3 sent for the room echo has the id m, which an earlier event in the copy has."},
		{"event of another room", 1, []Event{testMade("mixed"), {Room: "elsewhere", Seq: 2, ID: "m", Actor: Actor{Kind: ActorUser,
			ID: "local"}, Epoch: 1, Payload: Message{Thread: "main", Text: "hi"}}}, 1,
			"The event 2 sent for the room mixed belongs to the room elsewhere."},
		{"event that holds nothing", 1, []Event{testMade("empty"), {Seq: 2, ID: "m", Actor: Actor{Kind: ActorUser, ID: "local"},
			Epoch: 1}}, 1, "The event 2 sent for the room empty holds nothing."},
		{"gap in the events", 1, []Event{testMade("gap"), testSaid(3, "m", "hi")}, 1,
			"The events sent for the room gap start at 3, but this icebath only has 1."},
	}
	ids := []string{"big", "wide", "bent", "kind", "other", "spaced", "profile", "named", "foreign", "forged", "lost", "twice", "headless",
		"late", "ahead", "drift", "leap", "usurped", "gone", "taken", "echo", "mixed", "empty", "gap"}
	if len(ids) != len(cases) {
		t.Fatalf("the test names %d rooms for %d cases", len(ids), len(cases))
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := testStore(t)
			id := ids[i]
			stored, err := testSync(t, s, id, c.epoch, c.sent...)
			testWords(t, "keeping the sync", err, c.want)
			testSame(t, "the seq of the newest kept event", stored, c.kept)
			copied, err := s.Replica(t.Context(), id, true)
			testOK(t, "reading the copy after the refusal", err)
			testSame(t, "the newest event the copy keeps", copied.Room.Latest, c.kept)
			seqs, more := testCopied(t, s, id)
			want := []int64{}
			for seq := int64(1); seq <= c.kept; seq++ {
				want = append(want, seq)
			}
			testDeep(t, "the events the copy reads", seqs, want)
			testTrue(t, "the copy reads to its end in one read", !more)
		})
	}
}

// After a refused event the copy reads on, and the home's next sync from the kept seq goes on past the place of the refused event
func TestIngestReadsOnPastARefusedEvent(t *testing.T) {
	s := testStore(t)
	stored, err := testSync(t, s, "copy", 1, testMade("copy"), testSaid(2, "first", "hi"),
		testSaid(3, "huge", strings.Repeat("a", MaxEventBytes+1)), testSaid(4, "after", "later"))
	testRefused(t, "keeping a sync with an event over the size limit", err, ErrInvalid)
	testSame(t, "the seq of the newest kept event", stored, 2)
	seqs, more := testCopied(t, s, "copy")
	testDeep(t, "the events the copy reads after the refusal", seqs, []int64{1, 2})
	testTrue(t, "the copy reads to its end after the refusal", !more)
	stored, err = testSync(t, s, "copy", 1, testSaid(3, "smaller", "hi again"), testSaid(4, "after", "later"))
	testOK(t, "keeping the events the home sends next", err)
	testSame(t, "the seq of the newest kept event after the next sync", stored, 4)
	seqs, more = testCopied(t, s, "copy")
	testDeep(t, "the events the copy reads after the next sync", seqs, []int64{1, 2, 3, 4})
	testTrue(t, "the copy reads to its end after the next sync", !more)
}

// A copy keeps no more events than its home may write: past the event limit only the host's events and stops take the reserve, past
// the reserve only the disbanding of the room passes, and past the byte limit only the host's events go on
func TestIngestKeepsTheLimitsOfTheHome(t *testing.T) {
	s := testStore(t)
	_, err := testSync(t, s, "full", 1, testMade("full"))
	testOK(t, "keeping the creation", err)
	fill := func(seq int64) {
		testExec(t, s, `INSERT INTO replica_events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, `+
			`?, ?)`, "full", seq, fmt.Sprintf("filled-%d", seq), KindMessage, `{"kind":"user","id":"local"}`, 1,
			`{"thread":"main","text":"hi"}`, 1000)
		testExec(t, s, `UPDATE replicas SET last_seq = ?, latest_seq = ? WHERE room_id = ?`, seq, seq, "full")
	}
	fill(MaxEvents)
	_, err = testSync(t, s, "full", 1, testSaid(MaxEvents+1, "late", "hi"))
	testWords(t, "keeping a message past the event limit", err, "The copy of the room full keeps no more events.")
	stored, err := testSync(t, s, "full", 1, testHalted(MaxEvents+1, "stop-a"))
	testOK(t, "keeping a stop past the event limit", err)
	testSame(t, "the seq of the stop past the event limit", stored, MaxEvents+1)
	fill(MaxEvents + reserveEvents)
	_, err = testSync(t, s, "full", 1, testHalted(MaxEvents+reserveEvents+1, "stop-b"))
	testWords(t, "keeping a stop past the reserve", err, "The copy of the room full keeps no more events.")
	stored, err = testSync(t, s, "full", 1, testSent(MaxEvents+reserveEvents+1, "system:room-disbanded", system(), 1, Disbanding{}))
	testOK(t, "keeping the disbanding past the reserve", err)
	testSame(t, "the seq of the disbanding past the reserve", stored, MaxEvents+reserveEvents+1)

	_, err = testSync(t, s, "bytes", 1, testMade("bytes"))
	testOK(t, "keeping the creation of the second room", err)
	testExec(t, s, `UPDATE replicas SET event_bytes = ? WHERE room_id = ?`, maxRoomBytes-10, "bytes")
	_, err = testSync(t, s, "bytes", 1, testSaid(2, "late", "hi"))
	testWords(t, "keeping a message past the byte limit", err, "The copy of the room bytes keeps no more events.")
	stored, err = testSync(t, s, "bytes", 1, testHalted(2, "stop-c"))
	testOK(t, "keeping a stop past the byte limit", err)
	testSame(t, "the seq of the stop past the byte limit", stored, 2)
}

// A copy that holds an event too large for one read, as no copy kept by Ingest does, answers a read that reaches it with words that name
// the event and how to read past it, never an empty page that says more follows
func TestReplicaEventsRefusesAnEventTooLargeToRead(t *testing.T) {
	s := testStore(t)
	_, err := testSync(t, s, "old", 1, testMade("old"))
	testOK(t, "keeping the creation", err)
	testExec(t, s, `INSERT INTO replica_events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"old", 2, "huge", KindMessage, `{"kind":"user","id":"local"}`, 1, `{"thread":"main","text":"`+strings.Repeat("a", pageBytes)+`"}`, 2000)
	testExec(t, s, `INSERT INTO replica_events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"old", 3, "after", KindMessage, `{"kind":"user","id":"local"}`, 1, `{"thread":"main","text":"hi"}`, 3000)
	testExec(t, s, `UPDATE replicas SET last_seq = 3, latest_seq = 3 WHERE room_id = ?`, "old")
	page, err := s.ReplicaEvents(t.Context(), "old", 0, PageLimit)
	testOK(t, "reading the copy from its start", err)
	testSame(t, "the events read before the large event", len(page.Events), 1)
	testTrue(t, "the read says more follows", page.More)
	_, err = s.ReplicaEvents(t.Context(), "old", page.Cursor, PageLimit)
	testWords(t, "reading the large event", err, "The event 2 in the copy of the room Shared old is too large to read. A read after the "+
		"event 2 goes on past it.")
	page, err = s.ReplicaEvents(t.Context(), "old", 2, PageLimit)
	testOK(t, "reading after the large event", err)
	seqs := []int64{}
	for _, event := range page.Events {
		seqs = append(seqs, event.Seq)
	}
	testTrue(t, "the read after the large event reaches the end", slices.Equal(seqs, []int64{3}) && !page.More)
}
