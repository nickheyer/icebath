package policy

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// testLimits lets a discussion take three rounds and six replies
var testLimits = Limits{Rounds: 3, Messages: 6}

// testRoster returns the roster before the roster edit: the default profile as hermes, and the helper profile as helpy with a name
func testRoster() []room.Member {
	return []room.Member{{ID: "default", Profile: "default", Handle: "hermes"},
		{ID: "helper", Profile: "helper", Handle: "helpy", Name: "Helper"}}
}

// testReviewer returns the member that the roster edit seats in place of the helper
func testReviewer() room.Member {
	return room.Member{ID: "reviewer", Profile: "reviewer", Handle: "reviewer"}
}

// testOK stops the test on an unexpected error
func testOK(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// testWords notes a failure unless the error says exactly the words given
func testWords(t *testing.T, what string, err error, words string) {
	t.Helper()
	if err == nil || err.Error() != words {
		t.Errorf("%s: expected the error %q, got %v", what, words, err)
	}
}

// testStore opens the rooms store under the settings folder, and closes it when the test ends
func testStore(t *testing.T, cfg *config.Config) *room.Store {
	t.Helper()
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	return store
}

// testSettings returns the settings for a folder that the test owns
func testSettings(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// testRoom makes the room team with the roster before the edit, with the members seated through Seat
func testRoom(t *testing.T, store *room.Store) {
	t.Helper()
	seated, err := Seat(testRoster(), nil)
	testOK(t, "seating the members", err)
	_, fresh, err := store.Create(t.Context(), room.Spec{ID: "team", Name: "Release", Members: seated})
	testOK(t, "making the room", err)
	if !fresh {
		t.Fatalf("making the room: expected a new room")
	}
}

// testSay posts the user message with the client id on the topic thread
func testSay(t *testing.T, store *room.Store, client, text string) {
	t.Helper()
	found, err := store.Room(t.Context(), "team", false)
	testOK(t, "reading the room before the message "+client, err)
	draft, err := Say(found, client, room.Actor{Name: "Nick", Profile: "default"}, "topic", text, nil)
	testOK(t, "drafting the message "+client, err)
	_, _, err = store.Append(t.Context(), draft)
	testOK(t, "posting the message "+client, err)
}

// testEdit replaces the roster with the members while the room is ready, at the revision and log position that the room has now
func testEdit(t *testing.T, store *room.Store, members []room.Member) {
	t.Helper()
	found, err := store.Room(t.Context(), "team", false)
	testOK(t, "reading the room before the roster edit", err)
	_, _, err = store.ReplaceMembers(t.Context(), found.Binding(), "roster", members, found.Revision, found.Latest, true)
	testOK(t, "editing the roster", err)
}

// testLog returns every event in the room log, oldest first
func testLog(t *testing.T, store *room.Store) []room.Event {
	t.Helper()
	page, err := store.Events(t.Context(), "team", 0, room.PageLimit, false)
	testOK(t, "reading the room log", err)
	return page.Events
}

// testPublish writes the outcome for one ended task that the log is missing, the way a room preparation writes it, and reports
// whether it wrote one
func testPublish(t *testing.T, store *room.Store, found room.Room, shot room.Snapshot) bool {
	t.Helper()
	ctx := t.Context()
	owed, err := store.Unpublished(ctx, found.ID)
	testOK(t, "reading the unpublished replies", err)
	if len(owed) == 0 {
		return false
	}
	events, err := store.TaskEvents(ctx, owed[0])
	testOK(t, "reading the task events", err)
	rosters, err := store.Rosters(ctx, found.ID, events)
	testOK(t, "reading the task event rosters", err)
	drafts, err := Publish(found, owed[0], events, rosters)
	testOK(t, "publishing the reply from "+owed[0].Work.Member, err)
	latest := shot.Through
	for _, draft := range drafts {
		draft.After, draft.Fenced = latest, true
		written, _, err := store.Append(ctx, draft)
		testOK(t, "writing the outcome for the reply from "+owed[0].Work.Member, err)
		latest = written.Seq
	}
	return true
}

// testAnswer runs the queued task with the answer that its member gives, a pass when the member has no answer
func testAnswer(t *testing.T, store *room.Store, found room.Room, task room.Task, answer string) {
	t.Helper()
	ctx := t.Context()
	lease, err := store.Acquire(ctx, found.Binding(), "test", room.LeaseTTL)
	testOK(t, "taking the room lease", err)
	attempt, err := store.Start(ctx, task.Identity, lease, task.Cancels)
	testOK(t, "starting the reply from "+task.Work.Member, err)
	if answer == "" {
		answer = "(pass)"
	}
	_, err = store.Settle(ctx, attempt, task.Task, room.Settled, room.Result{Text: answer})
	testOK(t, "settling the reply from "+task.Work.Member, err)
}

// testRouter keys the answer of the router call among the answers testDrive gives, as no member id has parentheses
const testRouter = "(router)"

// testContext returns the room settings saved before the newest message in the snapshot, the way the runtime reads them for the plan,
// and the default settings when none were saved before it
func testContext(t *testing.T, store *room.Store, shot room.Snapshot) room.Settings {
	t.Helper()
	var source int64
	for _, event := range shot.Events {
		if _, ok := event.Payload.(room.Message); ok {
			source = max(source, event.Seq)
		}
	}
	if source == 0 {
		return room.Settings{Routing: room.RoutingEveryone}
	}
	payload, ok, err := store.LatestPayload(t.Context(), "team", room.KindSettings, source)
	testOK(t, "reading the room settings", err)
	if !ok {
		return room.Settings{Routing: room.RoutingEveryone}
	}
	return payload.(room.Settings)
}

// testDrive prepares the room the way the runtime does until the policy finds nothing to do: it writes the outcomes that the log is
// missing, runs each queued reply with the answer for its member, writes the pick of the router call from the answer under testRouter,
// and plans under the rosters and the settings that the store reads. It returns every decision that the policy made, in order
func testDrive(t *testing.T, store *room.Store, limits Limits, answers map[string]string) []Decision {
	t.Helper()
	ctx := t.Context()
	var decisions []Decision
	for range 64 {
		found, err := store.Room(ctx, "team", false)
		testOK(t, "reading the room", err)
		shot, err := store.Snapshot(ctx, "team")
		testOK(t, "reading the room snapshot", err)
		if testPublish(t, store, found, shot) {
			continue
		}
		queued, err := store.Tasks(ctx, "team", room.Queued)
		testOK(t, "reading the queued replies", err)
		if len(queued) > 0 {
			testAnswer(t, store, found, queued[0], answers[queued[0].Work.Member])
			continue
		}
		rosters, err := store.Rosters(ctx, "team", shot.Events)
		testOK(t, "reading the snapshot rosters", err)
		decision, err := Plan(found, shot, limits, rosters, testContext(t, store, shot))
		testOK(t, "planning the room", err)
		decisions = append(decisions, decision)
		switch decision.Kind {
		case Idle:
			return decisions
		case Route:
			picked, answered := Picked(answers[testRouter], found.Members)
			_, _, err := store.Append(ctx, Routing(found, decision.Draft, picked, answered))
			testOK(t, "writing the router's pick", err)
		case Admit:
			_, err := store.Admit(ctx, decision.Identity, decision.Work, shot.Through)
			testOK(t, "queueing the reply from "+decision.Work.Member, err)
		case Rest:
			_, _, err := store.Append(ctx, decision.Draft)
			testOK(t, "writing the end of the discussion", err)
		}
	}
	t.Fatalf("the room did not come to rest after 64 steps")
	return nil
}

// testKinds notes a failure unless the decisions have the kinds given, in order
func testKinds(t *testing.T, what string, decisions []Decision, kinds ...string) {
	t.Helper()
	got := make([]string, len(decisions))
	for i, decision := range decisions {
		got[i] = decision.Kind
	}
	if !slices.Equal(got, kinds) {
		t.Errorf("%s: expected the decisions %v, got %v", what, kinds, got)
	}
}

// testAdmitted returns the member for every reply that the decisions queue, in order
func testAdmitted(decisions []Decision) []string {
	var out []string
	for _, decision := range decisions {
		if decision.Kind == Admit {
			out = append(out, decision.Work.Member)
		}
	}
	return out
}

// testSteps notes a failure unless the decisions read as the steps given, in order. A queued reply reads as its member, round, place
// and whether the member may pass, such as "default r0 p1 may pass". A decision to rest reads as rest and the status and the reason
// in the room.activity event, and an idle room reads as idle
func testSteps(t *testing.T, what string, decisions []Decision, steps ...string) {
	t.Helper()
	got := make([]string, len(decisions))
	for i, decision := range decisions {
		switch decision.Kind {
		case Admit:
			ask := "may pass"
			if strings.HasSuffix(decision.Work.Prompt, mustAnswer) {
				ask = "must answer"
			}
			got[i] = fmt.Sprintf("%s r%d p%d %s", decision.Work.Member, decision.Work.Round, decision.Work.Index, ask)
		case Rest:
			rest, _ := decision.Draft.Payload.(room.Activity)
			got[i] = "rest " + rest.Status + " " + rest.Reason
		default:
			got[i] = decision.Kind
		}
	}
	if !slices.Equal(got, steps) {
		t.Errorf("%s: expected the steps %q, got %q", what, steps, got)
	}
}

// testPaused edits the room roster while its discussion is paused, seating the reviewer in place of the helper. The edit ends
// the pause, so Continue refuses it. The continue for the discussion that the message with the client id opened is then written
// straight to the log, to see how the policy plans a discussion that continues across a roster edit
func testPaused(t *testing.T, store *room.Store, client string) {
	t.Helper()
	ctx := t.Context()
	pause, err := store.Pause(ctx, "team", "")
	testOK(t, "reading the discussion before the roster edit", err)
	if !pause.Paused {
		t.Fatalf("the discussion before the roster edit: expected a pause, got %+v", pause)
	}
	testEdit(t, store, []room.Member{testRoster()[0], testReviewer()})
	found, err := store.Room(ctx, "team", false)
	testOK(t, "reading the room after the roster edit", err)
	pause, err = store.Pause(ctx, "team", "")
	testOK(t, "reading the discussion after the roster edit", err)
	_, err = Continue(found, pause)
	testWords(t, "continuing the discussion after the roster edit", err, "This discussion is not paused, so there is nothing to continue.")
	discussion, err := room.UserEventID(client)
	testOK(t, "making the discussion id", err)
	_, _, err = store.Append(ctx, room.Draft{Binding: found.Binding(), ID: continueID(discussion, 1), After: found.Latest, Fenced: true,
		Payload: room.Continuation{Discussion: discussion, Thread: "topic", Grant: 1}})
	testOK(t, "writing the continue", err)
}

// A roster edit keeps the replies from a member that left as valid history. The next discussion on the same thread plans and publishes
// under the roster that the room seated when each event was written, across a store opened again from disk, the member that joined
// replies, and the member that left is never addressed again. This ports the upstream test
// test_membership_edit_keeps_old_replies_and_allows_same_thread_after_restart from tests/tui_gateway/test_hosted_room_membership.py
func TestPlanAcrossRosterEdit(t *testing.T) {
	cfg := testSettings(t)
	ctx := t.Context()
	store := testStore(t, cfg)
	testRoom(t, store)
	testSay(t, store, "first", "@helpy inspect the release")
	first := testDrive(t, store, testLimits, map[string]string{"helper": "Inspected."})
	testKinds(t, "the first discussion", first, Admit, Rest, Idle)
	before := testLog(t, store)
	testEdit(t, store, []room.Member{testRoster()[0], testReviewer()})
	testOK(t, "closing the store", store.Close())
	again := testStore(t, cfg)
	testSay(t, again, "second", "@reviewer follow up")
	found, err := again.Room(ctx, "team", false)
	testOK(t, "reading the room from the store opened again", err)
	if !reflect.DeepEqual(found.Members, []room.Member{testRoster()[0], testReviewer()}) {
		t.Errorf("the roster that the store opened again reads: expected hermes and reviewer, got %+v", found.Members)
	}
	shot, err := again.Snapshot(ctx, "team")
	testOK(t, "reading the snapshot for the second discussion", err)
	// The plan needs the roster for every snapshot event, so a call without them or with one roster too few is refused before any
	// event is judged
	counted := strs.Count(len(shot.Events), "event")
	_, err = Plan(found, shot, testLimits, nil, room.Settings{Routing: room.RoutingEveryone})
	testWords(t, "planning without rosters", err, "The log came with no rosters for "+counted+".")
	seated, err := again.Rosters(ctx, "team", shot.Events)
	testOK(t, "reading the snapshot rosters", err)
	_, err = Plan(found, shot, testLimits, seated[1:], room.Settings{Routing: room.RoutingEveryone})
	testWords(t, "planning with a roster too few", err, "The log came with "+strs.Count(len(seated)-1, "roster")+" for "+counted+".")
	second := testDrive(t, again, testLimits, map[string]string{"reviewer": "Following up."})
	testKinds(t, "the second discussion", second, Admit, Rest, Idle)
	if admitted := testAdmitted(second); !slices.Equal(admitted, []string{"reviewer"}) {
		t.Errorf("the replies queued in the second discussion: expected one from reviewer, got %v", admitted)
	}
	if work := second[0].Work; work.Round != 0 || !strings.Contains(work.Prompt, "\n  @helpy (Helper): Inspected.\n") {
		t.Errorf("the reply from reviewer: expected round 0 with the helper reply under its old handle and name, got round %d and "+
			"the prompt %q", work.Round, work.Prompt)
	}
	after := testLog(t, again)
	if len(after) < len(before) || !reflect.DeepEqual(after[:len(before)], before) {
		t.Errorf("the log after the roster edit: expected the events before the edit unchanged")
	}
	var repliers []string
	for _, event := range after {
		if event.Kind() == room.KindReply {
			repliers = append(repliers, event.Actor.ID)
		}
	}
	if !slices.Equal(repliers, []string{"helper", "reviewer"}) {
		t.Errorf("the members that replied: expected helper and reviewer, got %v", repliers)
	}
	// The reply from reviewer publishes again only under the rosters, and its drafts replay the events already in the log
	settled, err := again.Tasks(ctx, "team", room.Settled)
	testOK(t, "reading the settled replies", err)
	byMember := map[string]room.Task{}
	for _, task := range settled {
		byMember[task.Work.Member] = task
	}
	reviewed, ok := byMember["reviewer"]
	if !ok {
		t.Fatalf("the settled replies: expected one from reviewer, got %d replies", len(settled))
	}
	events, err := again.TaskEvents(ctx, reviewed)
	testOK(t, "reading the events for the reply from reviewer", err)
	_, err = Publish(found, reviewed, events, nil)
	testWords(t, "publishing the reply from reviewer without rosters", err, "The log came with no rosters for "+
		strs.Count(len(events), "event")+".")
	rosters, err := again.Rosters(ctx, "team", events)
	testOK(t, "reading the rosters for the reply from reviewer", err)
	drafts, err := Publish(found, reviewed, events, rosters)
	testOK(t, "publishing the reply from reviewer under the rosters", err)
	for _, draft := range drafts {
		written, replayed, err := again.Append(ctx, draft)
		testOK(t, "writing the draft "+draft.ID+" again", err)
		if !replayed || written.ID != draft.ID {
			t.Errorf("writing the draft %s again: expected the event in the log to replay", draft.ID)
		}
	}
	// The helper left, so its earlier reply can't be published under the current roster
	helped, ok := byMember["helper"]
	if !ok {
		t.Fatalf("the settled replies: expected one from helper, got %d replies", len(settled))
	}
	events, err = again.TaskEvents(ctx, helped)
	testOK(t, "reading the events for the reply from helper", err)
	rosters, err = again.Rosters(ctx, "team", events)
	testOK(t, "reading the rosters for the reply from helper", err)
	_, err = Publish(found, helped, events, rosters)
	testWords(t, "publishing the reply from helper after it left", err, "The reply "+helped.Task+" belongs to helper, which is not a "+
		"member in the room.")
	// A message to the handle that the helper had addresses nobody seated now, so every member seated now is asked, and never the
	// helper
	testSay(t, again, "third", "@helpy are you there?")
	third := testDrive(t, again, testLimits, nil)
	testKinds(t, "the third discussion", third, Admit, Admit, Rest, Idle)
	if admitted := testAdmitted(third); !slices.Equal(admitted, []string{"default", "reviewer"}) {
		t.Errorf("the replies queued in the third discussion: expected default and reviewer, got %v", admitted)
	}
}

// A discussion that continues across a roster edit is planned the way the upstream policy plans it: every user message and every reply
// is read against the roster that the room seats now, and each reply author keeps the handle and the name from its own roster in the
// prompt. The helper leaves and the reviewer joins between the pause and the continue in each case
func TestPlanContinuedAcrossRosterEdit(t *testing.T) {
	// A message to a member who left addresses nobody seated now, so the first round asks every member seated now, and nobody seated
	// now was addressed directly
	t.Run("a message to a member who left", func(t *testing.T) {
		store := testStore(t, testSettings(t))
		testRoom(t, store)
		testSay(t, store, "first", "@helpy inspect the release")
		limits := Limits{Rounds: 2, Messages: 1}
		testSteps(t, "the discussion before the pause", testDrive(t, store, limits, map[string]string{"helper": "Inspected."}),
			"helper r0 p0 must answer", "rest bounded max_messages", "idle")
		testPaused(t, store, "first")
		after := testDrive(t, store, limits, nil)
		testSteps(t, "the continued discussion", after,
			"default r0 p0 may pass", "reviewer r0 p1 may pass", "rest settled silent_round", "idle")
		if prompt := after[0].Work.Prompt; !strings.Contains(prompt, "\n  @helpy (Helper): Inspected.\n") {
			t.Errorf("the reply from default: expected the helper reply under its old handle and name, got the prompt %q", prompt)
		}
	})
	// A message to everyone addresses every member seated now, the reviewer that joined after the message included, so the reviewer
	// answers in the first round and may not pass
	t.Run("a message to everyone written before a member joined", func(t *testing.T) {
		store := testStore(t, testSettings(t))
		testRoom(t, store)
		testSay(t, store, "first", "@all check the release")
		limits := Limits{Rounds: 1, Messages: 1}
		testSteps(t, "the discussion before the pause", testDrive(t, store, limits, map[string]string{"default": "Checked."}),
			"default r0 p0 must answer", "rest bounded max_messages", "idle")
		testPaused(t, store, "first")
		testSteps(t, "the continued discussion", testDrive(t, store, limits, map[string]string{"reviewer": "Reviewed."}),
			"reviewer r0 p1 must answer", "rest bounded max_messages", "idle")
	})
	// A message to a handle that nobody had when it was written asked every member back then. Once the reviewer takes that handle, the
	// message addresses the reviewer alone and directly, so a pass from the reviewer is published as a failure
	t.Run("a message to a member who joined later", func(t *testing.T) {
		store := testStore(t, testSettings(t))
		testRoom(t, store)
		testSay(t, store, "first", "@reviewer are you there?")
		limits := Limits{Rounds: 1, Messages: 1}
		testSteps(t, "the discussion before the pause", testDrive(t, store, limits, map[string]string{"default": "Here."}),
			"default r0 p0 may pass", "rest bounded max_messages", "idle")
		testPaused(t, store, "first")
		testSteps(t, "the continued discussion", testDrive(t, store, limits, nil),
			"reviewer r0 p0 must answer", "rest settled silent_round", "idle")
		var failed []string
		for _, event := range testLog(t, store) {
			if said, ok := event.Payload.(room.Failure); ok {
				failed = append(failed, said.Member+": "+said.Error)
			}
		}
		if want := []string{"reviewer: @reviewer was addressed directly and passed instead of answering."}; !slices.Equal(failed, want) {
			t.Errorf("the failed replies in the log: expected %q, got %q", want, failed)
		}
	})
	// A reply to a member who left pulls nobody into the next round, and a reply to a handle that a member took when it joined later
	// pulls that member into the round after the reply, ahead of the round where the discussion resumes
	t.Run("a reply that mentions a member who left and a member who joined later", func(t *testing.T) {
		store := testStore(t, testSettings(t))
		testRoom(t, store)
		testSay(t, store, "first", "@hermes start the release")
		limits := Limits{Rounds: 2, Messages: 3}
		testSteps(t, "the discussion before the pause", testDrive(t, store, limits, map[string]string{
			"default": "@helpy and @reviewer, take a look.", "helper": "Done."}),
			"default r0 p0 must answer", "helper r1 p0 may pass", "rest bounded max_rounds", "idle")
		testPaused(t, store, "first")
		after := testDrive(t, store, limits, map[string]string{"reviewer": "Reviewed."})
		testSteps(t, "the continued discussion", after,
			"reviewer r1 p0 may pass", "default r2 p0 may pass", "rest settled silent_round", "idle")
		if prompt := after[0].Work.Prompt; !strings.Contains(prompt, "\n  @helpy (Helper): Done.\n") {
			t.Errorf("the reply from reviewer: expected the helper reply under its old handle and name, got the prompt %q", prompt)
		}
	})
}

// unaddressed and direct read every message and reply against the roster given, which the plan and the publication give as the roster
// that the room seats now: the old handle for a member who left addresses nobody, and a handle that a member took when it joined later
// addresses that member, even in a text written before it joined
func TestAddressingReadsTheRosterSeatedNow(t *testing.T) {
	old, now := testRoster(), []room.Member{testRoster()[0], testReviewer()}
	mention := room.Event{Seq: 4, Payload: room.Reply{Coordinates: room.Coordinates{Member: "default"},
		Text: "@reviewer and @helpy, take a look."}}
	answered := room.Event{Seq: 6, Payload: room.Reply{Coordinates: room.Coordinates{Member: "reviewer"}, Text: "Looked."}}
	itself := room.Event{Seq: 7, Payload: room.Reply{Coordinates: room.Coordinates{Member: "default"}, Text: "@hermes follows up."}}
	ids := func(members []room.Member) []string {
		out := []string{}
		for _, member := range members {
			out = append(out, member.ID)
		}
		return out
	}
	for _, check := range []struct {
		what    string
		replies []room.Event
		members []room.Member
		want    []string
	}{
		{"a reply read while the helper sits in the room", []room.Event{mention}, old, []string{"helper"}},
		{"the same reply read once the reviewer took the seat", []room.Event{mention}, now, []string{"reviewer"}},
		{"a reply that the addressed member answered", []room.Event{mention, answered}, now, []string{}},
		{"a reply in which a member addresses itself", []room.Event{itself}, now, []string{}},
	} {
		if got := ids(unaddressed(check.replies, check.members)); !slices.Equal(got, check.want) {
			t.Errorf("the members that %s pulls into the next round: expected %v, got %v", check.what, check.want, got)
		}
	}
	for _, check := range []struct {
		text  string
		round int
		want  bool
	}{
		{"@helpy look", 0, false},
		{"@all look", 0, true},
		{"@EVERYONE look", 0, true},
		{"@reviewer, look.", 0, true},
		{"@reviewer. Look", 0, true},
		{"Look at the release.", 0, false},
		{"@reviewer look", 1, false},
	} {
		if got := direct(now, room.Message{Text: check.text}, testReviewer(), check.round); got != check.want {
			t.Errorf("whether %q at round %d addresses the reviewer directly: expected %v, got %v", check.text, check.round, check.want,
				got)
		}
	}
	if direct(old, room.Message{Text: "@reviewer look"}, testReviewer(), 0) {
		t.Errorf("whether a message read against the roster before the edit addresses the reviewer directly: expected false, got true")
	}
}

// follow takes one roster per event and refuses a roster list that does not line up with the events, nil included, and a roster that
// can't hold a discussion at the first event written under it
func TestFollowNeedsOneRosterPerEvent(t *testing.T) {
	found := room.Room{ID: "team", Members: testRoster(), Epoch: 1}
	one := []room.Event{{Room: "team", Seq: 1}}
	for _, check := range []struct {
		what    string
		rosters [][]room.Member
		words   string
	}{
		{"no rosters", nil, "The log came with no rosters for 1 event."},
		{"an empty roster list", [][]room.Member{}, "The log came with 0 rosters for 1 event."},
		{"a roster too many", [][]room.Member{testRoster(), testRoster()}, "The log came with 2 rosters for 1 event."},
	} {
		_, err := follow(found, one, check.rosters)
		testWords(t, "following one event with "+check.what, err, check.words)
	}
	_, err := follow(found, nil, nil)
	testWords(t, "following an empty log with no rosters", err, "The log came with no rosters for 0 events.")
	seated, err := follow(found, nil, [][]room.Member{})
	testOK(t, "following an empty log with the empty roster list that Store.Rosters gives", err)
	if len(seated) != 0 {
		t.Errorf("the rosters for an empty log: expected none, got %d", len(seated))
	}
	message := room.Event{Room: "team", Seq: 1, ID: "user:" + strings.Repeat("a", 64), Epoch: 1,
		Actor: room.Actor{Kind: room.ActorUser, ID: "local"}, Payload: room.Message{Thread: "topic", Text: "Hello."}}
	changed := func(change func(helper *room.Member)) []room.Member {
		roster := testRoster()
		change(&roster[1])
		return roster
	}
	for _, check := range []struct {
		what   string
		roster []room.Member
		words  string
	}{
		{"one member", testRoster()[:1], "The roster for the event 1 seats 1 member, and a discussion is held among 2 to 6."},
		{"a handle that starts with a dash", changed(func(helper *room.Member) { helper.Handle = "-helpy" }),
			"The roster for the event 1 seats the member helper without a valid handle."},
		{"a handle that addresses everyone", changed(func(helper *room.Member) { helper.Handle = "All" }),
			"The roster for the event 1 seats the member helper as @All, which addresses every member at once."},
		{"a handle twice", changed(func(helper *room.Member) { helper.Handle = "HERMES" }),
			"The roster for the event 1 seats two members with the handle @HERMES."},
		{"an id twice", changed(func(helper *room.Member) { helper.ID = "DEFAULT" }),
			"The roster for the event 1 seats two members with the id DEFAULT."},
		{"a profile twice", changed(func(helper *room.Member) { helper.Profile = "DEFAULT" }),
			"The roster for the event 1 seats the profile DEFAULT twice."},
	} {
		_, err := follow(found, []room.Event{message}, [][]room.Member{check.roster})
		testWords(t, "following a message written under a roster with "+check.what, err, check.words)
	}
	seated, err = follow(found, []room.Event{message}, [][]room.Member{testRoster()})
	testOK(t, "following a message written under the roster before the edit", err)
	if got := seated[1]; !reflect.DeepEqual(got, testRoster()) {
		t.Errorf("the roster for the message: expected the roster at the time it was written, got %+v", got)
	}
}

// testRoute saves the room settings with the routing and the lead given, the purpose and the notes the routing tests read
func testRoute(t *testing.T, store *room.Store, routing, lead string) {
	t.Helper()
	found, err := store.Room(t.Context(), "team", false)
	testOK(t, "reading the room before its settings", err)
	_, _, _, err = store.SaveSettings(t.Context(), found.Binding(), "settings:"+routing, "Ship the release", "Keep it short.\nAsk first.",
		&routing, &lead, []string{"default", "helper"})
	testOK(t, "saving the "+routing+" routing", err)
}

// testLogged returns the payloads in the room log of the type given, oldest first
func testLogged[T room.Payload](t *testing.T, store *room.Store) []T {
	t.Helper()
	var out []T
	for _, event := range testLog(t, store) {
		if said, ok := event.Payload.(T); ok {
			out = append(out, said)
		}
	}
	return out
}

// TestPlanLeadRouting pins lead routing (upstream hosted_room_lead.py): a message that opens its thread and names nobody goes to the
// lead first, in a routing task read through the event before the message that is never posted as a reply. The pick is the list under
// assign in the first JSON object of the answer that has the key, written as room.assignment ahead of the task's outcome, and only the
// members picked answer the first round, told that the lead gave them the message. An answer that picks nobody gives the message to the
// lead alone, which then answers it like any member. The purpose and the notes open every prompt
func TestPlanLeadRouting(t *testing.T) {
	store := testStore(t, testSettings(t))
	testRoom(t, store)
	testRoute(t, store, room.RoutingLead, "default")
	testSay(t, store, "m1", "What should we do next?")
	decisions := testDrive(t, store, testLimits, map[string]string{
		"default": `Picking now, see {notes}: {"note": "the helper knows"} then {"assign": ["@HELPY"]}`, "helper": "I will take it."})
	testKinds(t, "a message the lead routes", decisions, Admit, Admit, Rest, Idle)
	routing, picked := decisions[0].Work, decisions[1].Work
	switch {
	case routing.Member != "default" || !routing.Routing || routing.Round != 0 || routing.Index != 0 || routing.Seen != routing.Source-1:
		t.Errorf("the routing task: expected the lead's reply at r0 p0 read through the event before the message, got %+v", routing)
	case !strings.Contains(routing.Prompt, "- @helpy (Helper)") || !strings.HasSuffix(routing.Prompt, routingAnswer) ||
		!strings.Contains(routing.Prompt, "  What should we do next?"):
		t.Errorf("the routing prompt: expected the members, the message and the answer it asks for, got %q", routing.Prompt)
	case picked.Member != "helper" || !strings.HasSuffix(picked.Prompt, fmt.Sprintf(assignedAsk, "hermes")):
		t.Errorf("the reply the lead gave out: expected the helper told the lead gave it the message, got %+v", picked)
	case !strings.HasPrefix(picked.Prompt, "Room purpose, set by the user: Ship the release\nRoom notes, shared with every member and kept "+
		"by the user in the room settings:\n  Keep it short.\n  Ask first.\n\n"+opening):
		t.Errorf("the reply the lead gave out: expected the purpose and the notes ahead of the messages, got %q", picked.Prompt)
	}
	assignments := testLogged[room.Assignment](t, store)
	want := room.Assignment{Discussion: picked.Discussion, Thread: "topic", Task: decisions[0].Identity.Task, Lead: "default",
		Members: []string{"helper"}}
	if len(assignments) != 1 || !reflect.DeepEqual(assignments[0], want) {
		t.Errorf("the lead's pick: expected %+v, got %+v", want, assignments)
	}
	for _, reply := range testLogged[room.Reply](t, store) {
		if reply.Member == "default" {
			t.Errorf("the routing task: expected its answer never posted, got the reply %q", reply.Text)
		}
	}
	settled := testLogged[room.Settlement](t, store)
	if len(settled) == 0 || settled[0].Task != decisions[0].Identity.Task || !settled[0].Passed {
		t.Errorf("the routing task: expected it to settle as a pass, got %+v", settled)
	}

	alone := testStore(t, testSettings(t))
	testRoom(t, alone)
	testRoute(t, alone, room.RoutingLead, "default")
	testSay(t, alone, "m1", "What should we do next?")
	decisions = testDrive(t, alone, testLimits, map[string]string{"default": "I will handle this myself."})
	testKinds(t, "a message the lead picks nobody for", decisions, Admit, Admit, Rest, Idle)
	if lead := decisions[1].Work; lead.Member != "default" || lead.Routing || !strings.HasSuffix(lead.Prompt, mayPass) {
		t.Errorf("the lead alone: expected its own reply that it may pass, got %+v", lead)
	}
	fallback := testLogged[room.Assignment](t, alone)
	if len(fallback) != 1 || !fallback[0].Fallback || !slices.Equal(fallback[0].Members, []string{"default"}) {
		t.Errorf("the lead's pick of nobody: expected the lead alone as a fallback, got %+v", fallback)
	}

	addressed := testStore(t, testSettings(t))
	testRoom(t, addressed)
	testRoute(t, addressed, room.RoutingLead, "default")
	testSay(t, addressed, "m1", "@helpy what should we do next?")
	decisions = testDrive(t, addressed, testLimits, map[string]string{"helper": "This."})
	testSteps(t, "a message that addresses a member under lead routing", decisions, "helper r0 p0 must answer",
		"rest settled silent_round", "idle")
}

// TestPlanAutomaticRouting pins automatic routing (upstream hosted_room_router.py): a message that opens its thread and names nobody
// waits for the router call, which Route asks for, and the pick written as room.routed decides the first round. Members picked answer
// told that the room picked them. A failed call, or a pick of every member, gives the message to every member
func TestPlanAutomaticRouting(t *testing.T) {
	store := testStore(t, testSettings(t))
	testRoom(t, store)
	testRoute(t, store, room.RoutingAuto, "")
	testSay(t, store, "m1", "What should we do next?")
	decisions := testDrive(t, store, testLimits, map[string]string{testRouter: `{"members": ["@HELPY"]}`, "helper": "This."})
	testKinds(t, "a message the router routes", decisions, Route, Admit, Rest, Idle)
	asked, _ := decisions[0].Draft.Payload.(room.Routed)
	if decisions[0].Draft.ID != "droute:"+asked.Discussion || !decisions[0].Draft.Fenced {
		t.Errorf("the route decision: expected the fenced room.routed event of the discussion, got %+v", decisions[0].Draft)
	}
	if picked := decisions[1].Work; picked.Member != "helper" || !strings.HasSuffix(picked.Prompt, routedAsk) {
		t.Errorf("the reply the router picked: expected the helper told the room picked it, got %+v", picked)
	}
	routed := testLogged[room.Routed](t, store)
	if len(routed) != 1 || routed[0].Everyone || routed[0].Fallback || !slices.Equal(routed[0].Members, []string{"helper"}) {
		t.Errorf("the router's pick: expected the helper alone, got %+v", routed)
	}

	failed := testStore(t, testSettings(t))
	testRoom(t, failed)
	testRoute(t, failed, room.RoutingAuto, "")
	testSay(t, failed, "m1", "What should we do next?")
	decisions = testDrive(t, failed, testLimits, map[string]string{testRouter: "The helper, I think."})
	testSteps(t, "a message the router could not route", decisions, "route", "default r0 p0 may pass", "helper r0 p1 may pass",
		"rest settled silent_round", "idle")
	if routed := testLogged[room.Routed](t, failed); len(routed) != 1 || !routed[0].Everyone || !routed[0].Fallback {
		t.Errorf("the router's failed pick: expected every member as a fallback, got %+v", routed)
	}
}

// TestPicked pins the strict answer of the router call (upstream parse_router_answer)
func TestPicked(t *testing.T) {
	members := testRoster()
	for _, check := range []struct {
		answer   string
		picked   []string
		answered bool
	}{
		{`{"members": ["helpy"]}`, []string{"helper"}, true},
		{"```json\n{\"members\": \"everyone\"}\n```", nil, true},
		{` {"members": ["@HELPY", "hermes"]} `, []string{"helper", "default"}, true},
		{`{"members": ["helpy", "@Helpy"]}`, nil, false},
		{`{"members": ["nobody"]}`, nil, false},
		{`{"members": []}`, nil, false},
		{`{"members": "all"}`, nil, false},
		{`{"members": ["helpy", 3]}`, nil, false},
		{`{"members": ["helpy"], "why": "the helper"}`, nil, false},
		{`{"members": null}`, nil, false},
		{`The helper.`, nil, false},
	} {
		picked, answered := Picked(check.answer, members)
		if answered != check.answered || !slices.Equal(picked, check.picked) {
			t.Errorf("the answer %q: expected %v and %v, got %v and %v", check.answer, check.picked, check.answered, picked, answered)
		}
	}
	found := room.Room{ID: "team", Members: members}
	asked := room.Draft{ID: "droute:user:x", Payload: room.Routed{Discussion: "user:x", Thread: "topic", Members: []string{},
		Everyone: true, Fallback: true}}
	for _, check := range []struct {
		what     string
		picked   []string
		answered bool
		want     room.Routed
	}{
		{"a failed call", nil, false, room.Routed{Members: []string{}, Everyone: true, Fallback: true}},
		{"a pick of every member", nil, true, room.Routed{Members: []string{}, Everyone: true}},
		{"a pick of members", []string{"helper", "default"}, true, room.Routed{Members: []string{"default", "helper"}}},
		{"a pick of nobody seated", []string{"gone"}, true, room.Routed{Members: []string{}, Everyone: true, Fallback: true}},
	} {
		check.want.Discussion, check.want.Thread = "user:x", "topic"
		if got, _ := Routing(found, asked, check.picked, check.answered).Payload.(room.Routed); !reflect.DeepEqual(got, check.want) {
			t.Errorf("routing %s: expected %+v, got %+v", check.what, check.want, got)
		}
	}
}

// TestAssignment pins how the lead's answer is read (upstream parse_assignment and _first_assign_object)
func TestAssignment(t *testing.T) {
	members := testRoster()
	for _, check := range []struct {
		answer string
		want   []string
	}{
		{`{"assign": ["helpy"]}`, []string{"helper"}},
		{`See {notes} and {"assign": ["@HELPY", "hermes"]}.`, []string{"default", "helper"}},
		{`{"other": 1} {"assign": ["helpy"]}`, []string{"helper"}},
		{`{"assign": "helpy"} {"assign": ["helpy"]}`, nil},
		{`{"assign": ["ghost"]}`, nil},
		{`{"assign": [3, " @hermes "]}`, []string{"default"}},
		{`No object here.`, nil},
	} {
		if got := assignment(check.answer, members); !slices.Equal(got, check.want) {
			t.Errorf("the answer %q: expected %v, got %v", check.answer, check.want, got)
		}
	}
}
