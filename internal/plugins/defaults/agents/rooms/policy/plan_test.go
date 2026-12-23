package policy

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// testLimits allows three rounds and six replies per discussion.
var testLimits = Limits{Rounds: 3, Messages: 6}

// testRoster returns the initial two-member roster before edits.
func testRoster() []room.Member {
	return []room.Member{{ID: "default", Profile: "default", Handle: "maple"},
		{ID: "helper", Profile: "helper", Handle: "helpy", Name: "Helper"}}
}

// testReviewer returns the member replacing helper in roster edit tests.
func testReviewer() room.Member {
	return room.Member{ID: "reviewer", Profile: "reviewer", Handle: "reviewer"}
}

// testOK fails the test if err is non-nil.
func testOK(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// testWords asserts that err matches the expected error message.
func testWords(t *testing.T, what string, err error, words string) {
	t.Helper()
	if err == nil || err.Error() != words {
		t.Errorf("%s: expected error %q, got %v", what, words, err)
	}
}

// testStore opens a room.Store under cfg and closes it on cleanup.
func testStore(t *testing.T, cfg *config.Config) *room.Store {
	t.Helper()
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	return store
}

// testSettings creates an isolated config.Config in a temporary directory.
func testSettings(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// testRoom creates the "team" room with the initial seated roster.
func testRoom(t *testing.T, store *room.Store) {
	t.Helper()
	seated, err := Seat(testRoster(), nil)
	testOK(t, "seating members", err)
	_, fresh, err := store.Create(t.Context(), room.Spec{ID: "team", Name: "Release", Members: seated})
	testOK(t, "creating room", err)
	if !fresh {
		t.Fatalf("creating room: expected a new room")
	}
}

// testSay posts a user message with client ID on the "topic" thread.
func testSay(t *testing.T, store *room.Store, client, text string) {
	t.Helper()
	found, err := store.Room(t.Context(), "team", false)
	testOK(t, "reading room before message "+client, err)
	draft, err := Say(found, client, room.Actor{Name: "Nick", Profile: "default"}, "topic", text, nil)
	testOK(t, "drafting message "+client, err)
	_, _, err = store.Append(t.Context(), draft)
	testOK(t, "posting message "+client, err)
}

// testEdit replaces the room roster with members at the current revision and sequence.
func testEdit(t *testing.T, store *room.Store, members []room.Member) {
	t.Helper()
	found, err := store.Room(t.Context(), "team", false)
	testOK(t, "reading room before roster edit", err)
	_, _, err = store.ReplaceMembers(t.Context(), found.Binding(), "roster", members, found.Revision, found.Latest, true)
	testOK(t, "editing roster", err)
}

// testLog returns all events in the room log in chronological order.
func testLog(t *testing.T, store *room.Store) []room.Event {
	t.Helper()
	page, err := store.Events(t.Context(), "team", 0, room.PageLimit, false)
	testOK(t, "reading room log", err)
	return page.Events
}

// testPublish publishes the first unpublished ended task for found and reports whether it wrote any drafts.
func testPublish(t *testing.T, store *room.Store, found room.Room, shot room.Snapshot) bool {
	t.Helper()
	ctx := t.Context()
	owed, err := store.Unpublished(ctx, found.ID)
	testOK(t, "reading unpublished replies", err)
	if len(owed) == 0 {
		return false
	}
	events, err := store.TaskEvents(ctx, owed[0])
	testOK(t, "reading task events", err)
	rosters, err := store.Rosters(ctx, found.ID, events)
	testOK(t, "reading task event rosters", err)
	drafts, err := Publish(found, owed[0], events, rosters)
	testOK(t, "publishing reply from "+owed[0].Work.Member, err)
	latest := shot.Through
	for _, draft := range drafts {
		draft.After, draft.Fenced = latest, true
		written, _, err := store.Append(ctx, draft)
		testOK(t, "writing outcome for reply from "+owed[0].Work.Member, err)
		latest = written.Seq
	}
	return true
}

// testAnswer executes a queued task and settles it with answer (or "(pass)" if empty).
func testAnswer(t *testing.T, store *room.Store, found room.Room, task room.Task, answer string) {
	t.Helper()
	ctx := t.Context()
	lease, err := store.Acquire(ctx, found.Binding(), "test", room.LeaseTTL)
	testOK(t, "acquiring room lease", err)
	attempt, err := store.Start(ctx, task.Identity, lease, task.Cancels)
	testOK(t, "starting reply from "+task.Work.Member, err)
	if answer == "" {
		answer = "(pass)"
	}
	_, err = store.Settle(ctx, attempt, task.Task, room.Settled, room.Result{Text: answer})
	testOK(t, "settling reply from "+task.Work.Member, err)
}

// testRouter keys the mock automatic router response in testDrive answers.
const testRouter = "(router)"

// testContext returns the room settings active before the latest message in shot, or default settings if none.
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
	testOK(t, "reading room settings", err)
	if !ok {
		return room.Settings{Routing: room.RoutingEveryone}
	}
	return payload.(room.Settings)
}

// testDrive drives the room loop until Plan returns Idle and returns all decisions in order.
func testDrive(t *testing.T, store *room.Store, limits Limits, answers map[string]string) []Decision {
	t.Helper()
	ctx := t.Context()
	var decisions []Decision
	for range 64 {
		found, err := store.Room(ctx, "team", false)
		testOK(t, "reading room", err)
		shot, err := store.Snapshot(ctx, "team")
		testOK(t, "reading room snapshot", err)
		if testPublish(t, store, found, shot) {
			continue
		}
		queued, err := store.Tasks(ctx, "team", room.Queued)
		testOK(t, "reading queued replies", err)
		if len(queued) > 0 {
			testAnswer(t, store, found, queued[0], answers[queued[0].Work.Member])
			continue
		}
		rosters, err := store.Rosters(ctx, "team", shot.Events)
		testOK(t, "reading snapshot rosters", err)
		decision, err := Plan(found, shot, limits, rosters, testContext(t, store, shot))
		testOK(t, "planning room", err)
		decisions = append(decisions, decision)
		switch decision.Kind {
		case Idle:
			return decisions
		case Route:
			picked, answered := Picked(answers[testRouter], found.Members)
			_, _, err := store.Append(ctx, Routing(found, decision.Draft, picked, answered))
			testOK(t, "writing router pick", err)
		case Admit:
			_, err := store.Admit(ctx, decision.Identity, decision.Work, shot.Through)
			testOK(t, "queueing reply from "+decision.Work.Member, err)
		case Rest:
			_, _, err := store.Append(ctx, decision.Draft)
			testOK(t, "writing discussion activity", err)
		}
	}
	t.Fatalf("room did not reach idle after 64 steps")
	return nil
}

// testKinds asserts that decisions have the expected Kind values in order.
func testKinds(t *testing.T, what string, decisions []Decision, kinds ...string) {
	t.Helper()
	got := make([]string, len(decisions))
	for i, decision := range decisions {
		got[i] = decision.Kind
	}
	if !slices.Equal(got, kinds) {
		t.Errorf("%s: expected decisions %v, got %v", what, kinds, got)
	}
}

// testAdmitted returns the member IDs for all Admit decisions in order.
func testAdmitted(decisions []Decision) []string {
	var out []string
	for _, decision := range decisions {
		if decision.Kind == Admit {
			out = append(out, decision.Work.Member)
		}
	}
	return out
}

// testSteps asserts that decisions match the expected step summaries (e.g., "default r0 p1 may pass", "rest settled silent_round", "idle").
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
		t.Errorf("%s: expected steps %q, got %q", what, steps, got)
	}
}

// testPaused edits the room roster while a discussion is paused, verifying that Continue fails and appending a continuation directly.
func testPaused(t *testing.T, store *room.Store, client string) {
	t.Helper()
	ctx := t.Context()
	pause, err := store.Pause(ctx, "team", "")
	testOK(t, "reading pause state before roster edit", err)
	if !pause.Paused {
		t.Fatalf("pause state before roster edit: expected paused, got %+v", pause)
	}
	testEdit(t, store, []room.Member{testRoster()[0], testReviewer()})
	found, err := store.Room(ctx, "team", false)
	testOK(t, "reading room after roster edit", err)
	pause, err = store.Pause(ctx, "team", "")
	testOK(t, "reading pause state after roster edit", err)
	_, err = Continue(found, pause)
	testWords(t, "continuing discussion after roster edit", err, "This discussion is not paused, so there is nothing to continue.")
	discussion, err := room.UserEventID(client)
	testOK(t, "computing discussion ID", err)
	_, _, err = store.Append(ctx, room.Draft{Binding: found.Binding(), ID: continueID(discussion, 1), After: found.Latest, Fenced: true,
		Payload: room.Continuation{Discussion: discussion, Thread: "topic", Grant: 1}})
	testOK(t, "writing continuation", err)
}

// TestPlanAcrossRosterEdit verifies that roster edits preserve historical reply labels across restarts and plan subsequent discussions under the updated roster.
func TestPlanAcrossRosterEdit(t *testing.T) {
	cfg := testSettings(t)
	ctx := t.Context()
	store := testStore(t, cfg)
	testRoom(t, store)
	testSay(t, store, "first", "@helpy inspect the release")
	first := testDrive(t, store, testLimits, map[string]string{"helper": "Inspected."})
	testKinds(t, "first discussion", first, Admit, Rest, Idle)
	before := testLog(t, store)
	testEdit(t, store, []room.Member{testRoster()[0], testReviewer()})
	testOK(t, "closing store", store.Close())
	again := testStore(t, cfg)
	testSay(t, again, "second", "@reviewer follow up")
	found, err := again.Room(ctx, "team", false)
	testOK(t, "reading room after reopen", err)
	if !reflect.DeepEqual(found.Members, []room.Member{testRoster()[0], testReviewer()}) {
		t.Errorf("reopened room roster: expected maple and reviewer, got %+v", found.Members)
	}
	shot, err := again.Snapshot(ctx, "team")
	testOK(t, "reading snapshot for second discussion", err)
	// Plan requires one roster per snapshot event and rejects nil or mismatched roster slices.
	counted := strs.Count(len(shot.Events), "event")
	_, err = Plan(found, shot, testLimits, nil, room.Settings{Routing: room.RoutingEveryone})
	testWords(t, "planning without rosters", err, "The log has no rosters for "+counted+".")
	seated, err := again.Rosters(ctx, "team", shot.Events)
	testOK(t, "reading snapshot rosters", err)
	_, err = Plan(found, shot, testLimits, seated[1:], room.Settings{Routing: room.RoutingEveryone})
	testWords(t, "planning with missing roster", err, "The log has "+strs.Count(len(seated)-1, "roster")+" for "+counted+".")
	second := testDrive(t, again, testLimits, map[string]string{"reviewer": "Following up."})
	testKinds(t, "second discussion", second, Admit, Rest, Idle)
	if admitted := testAdmitted(second); !slices.Equal(admitted, []string{"reviewer"}) {
		t.Errorf("second discussion queued replies: expected reviewer, got %v", admitted)
	}
	if work := second[0].Work; work.Round != 0 || !strings.Contains(work.Prompt, "\n  @helpy (Helper): Inspected.\n") {
		t.Errorf("reviewer reply prompt: expected round 0 with helper reply under old handle and name, got round %d and prompt %q",
			work.Round, work.Prompt)
	}
	after := testLog(t, again)
	if len(after) < len(before) || !reflect.DeepEqual(after[:len(before)], before) {
		t.Errorf("log after roster edit: expected pre-edit events unchanged")
	}
	var repliers []string
	for _, event := range after {
		if event.Kind() == room.KindReply {
			repliers = append(repliers, event.Actor.ID)
		}
	}
	if !slices.Equal(repliers, []string{"helper", "reviewer"}) {
		t.Errorf("replying members: expected helper and reviewer, got %v", repliers)
	}
	// Republishing the reviewer reply with rosters replays existing log events.
	settled, err := again.Tasks(ctx, "team", room.Settled)
	testOK(t, "reading settled replies", err)
	byMember := map[string]room.Task{}
	for _, task := range settled {
		byMember[task.Work.Member] = task
	}
	reviewed, ok := byMember["reviewer"]
	if !ok {
		t.Fatalf("settled replies: expected one from reviewer, got %d replies", len(settled))
	}
	events, err := again.TaskEvents(ctx, reviewed)
	testOK(t, "reading events for reviewer reply", err)
	_, err = Publish(found, reviewed, events, nil)
	testWords(t, "publishing reviewer reply without rosters", err, "The log has no rosters for "+
		strs.Count(len(events), "event")+".")
	rosters, err := again.Rosters(ctx, "team", events)
	testOK(t, "reading rosters for reviewer reply", err)
	drafts, err := Publish(found, reviewed, events, rosters)
	testOK(t, "publishing reviewer reply with rosters", err)
	for _, draft := range drafts {
		written, replayed, err := again.Append(ctx, draft)
		testOK(t, "re-appending draft "+draft.ID, err)
		if !replayed || written.ID != draft.ID {
			t.Errorf("re-appending draft %s: expected existing log event to replay", draft.ID)
		}
	}
	// Helper departed, so its earlier reply cannot be published under the current roster.
	helped, ok := byMember["helper"]
	if !ok {
		t.Fatalf("settled replies: expected one from helper, got %d replies", len(settled))
	}
	events, err = again.TaskEvents(ctx, helped)
	testOK(t, "reading events for helper reply", err)
	rosters, err = again.Rosters(ctx, "team", events)
	testOK(t, "reading rosters for helper reply", err)
	_, err = Publish(found, helped, events, rosters)
	testWords(t, "publishing departed helper reply", err, "Task "+helped.Task+" belongs to helper, who is not a member of the room.")
	// Mentioning the departed helper handle matches nobody, so all current members are prompted.
	testSay(t, again, "third", "@helpy are you there?")
	third := testDrive(t, again, testLimits, nil)
	testKinds(t, "third discussion", third, Admit, Admit, Rest, Idle)
	if admitted := testAdmitted(third); !slices.Equal(admitted, []string{"default", "reviewer"}) {
		t.Errorf("third discussion queued replies: expected default and reviewer, got %v", admitted)
	}
}

// TestPlanContinuedAcrossRosterEdit verifies how continued discussions resolve mentions and format historical replies across a roster edit.
func TestPlanContinuedAcrossRosterEdit(t *testing.T) {
	// A message to a departed member addresses no current member, so round 0 prompts all current members with mayPass.
	t.Run("message to departed member", func(t *testing.T) {
		store := testStore(t, testSettings(t))
		testRoom(t, store)
		testSay(t, store, "first", "@helpy inspect the release")
		limits := Limits{Rounds: 2, Messages: 1}
		testSteps(t, "discussion before pause", testDrive(t, store, limits, map[string]string{"helper": "Inspected."}),
			"helper r0 p0 must answer", "rest bounded max_messages", "idle")
		testPaused(t, store, "first")
		after := testDrive(t, store, limits, nil)
		testSteps(t, "continued discussion", after,
			"default r0 p0 may pass", "reviewer r0 p1 may pass", "rest settled silent_round", "idle")
		if prompt := after[0].Work.Prompt; !strings.Contains(prompt, "\n  @helpy (Helper): Inspected.\n") {
			t.Errorf("default reply prompt: expected helper reply under old handle and name, got %q", prompt)
		}
	})
	// A message to @all addresses every current member, including a newly joined member, who must answer in round 0.
	t.Run("message to everyone before member joined", func(t *testing.T) {
		store := testStore(t, testSettings(t))
		testRoom(t, store)
		testSay(t, store, "first", "@all check the release")
		limits := Limits{Rounds: 1, Messages: 1}
		testSteps(t, "discussion before pause", testDrive(t, store, limits, map[string]string{"default": "Checked."}),
			"default r0 p0 must answer", "rest bounded max_messages", "idle")
		testPaused(t, store, "first")
		testSteps(t, "continued discussion", testDrive(t, store, limits, map[string]string{"reviewer": "Reviewed."}),
			"reviewer r0 p1 must answer", "rest bounded max_messages", "idle")
	})
	// A message mentioning a handle claimed only later becomes a direct address after the join, so passing fails.
	t.Run("message to member who joined later", func(t *testing.T) {
		store := testStore(t, testSettings(t))
		testRoom(t, store)
		testSay(t, store, "first", "@reviewer are you there?")
		limits := Limits{Rounds: 1, Messages: 1}
		testSteps(t, "discussion before pause", testDrive(t, store, limits, map[string]string{"default": "Here."}),
			"default r0 p0 may pass", "rest bounded max_messages", "idle")
		testPaused(t, store, "first")
		testSteps(t, "continued discussion", testDrive(t, store, limits, nil),
			"reviewer r0 p0 must answer", "rest settled silent_round", "idle")
		var failed []string
		for _, event := range testLog(t, store) {
			if said, ok := event.Payload.(room.Failure); ok {
				failed = append(failed, said.Member+": "+said.Error)
			}
		}
		if want := []string{"reviewer: @reviewer was addressed directly and passed instead of answering."}; !slices.Equal(failed, want) {
			t.Errorf("failed replies in log: expected %q, got %q", want, failed)
		}
	})
	// A reply mentioning a departed member and a newly joined member pulls the new member into the next round.
	t.Run("reply mentioning departed and newly joined members", func(t *testing.T) {
		store := testStore(t, testSettings(t))
		testRoom(t, store)
		testSay(t, store, "first", "@maple start the release")
		limits := Limits{Rounds: 2, Messages: 3}
		testSteps(t, "discussion before pause", testDrive(t, store, limits, map[string]string{
			"default": "@helpy and @reviewer, take a look.", "helper": "Done."}),
			"default r0 p0 must answer", "helper r1 p0 may pass", "rest bounded max_rounds", "idle")
		testPaused(t, store, "first")
		after := testDrive(t, store, limits, map[string]string{"reviewer": "Reviewed."})
		testSteps(t, "continued discussion", after,
			"reviewer r1 p0 may pass", "default r2 p0 may pass", "rest settled silent_round", "idle")
		if prompt := after[0].Work.Prompt; !strings.Contains(prompt, "\n  @helpy (Helper): Done.\n") {
			t.Errorf("reviewer reply prompt: expected helper reply under old handle and name, got %q", prompt)
		}
	})
}

// TestAddressingReadsTheRosterSeatedNow verifies that unaddressed and direct evaluate mentions against the provided roster.
func TestAddressingReadsTheRosterSeatedNow(t *testing.T) {
	old, now := testRoster(), []room.Member{testRoster()[0], testReviewer()}
	mention := room.Event{Seq: 4, Payload: room.Reply{Coordinates: room.Coordinates{Member: "default"},
		Text: "@reviewer and @helpy, take a look."}}
	answered := room.Event{Seq: 6, Payload: room.Reply{Coordinates: room.Coordinates{Member: "reviewer"}, Text: "Looked."}}
	itself := room.Event{Seq: 7, Payload: room.Reply{Coordinates: room.Coordinates{Member: "default"}, Text: "@maple follows up."}}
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
		{"reply with helper seated", []room.Event{mention}, old, []string{"helper"}},
		{"same reply after reviewer replaced helper", []room.Event{mention}, now, []string{"reviewer"}},
		{"reply already answered by addressed member", []room.Event{mention, answered}, now, []string{}},
		{"reply with self-mention", []room.Event{itself}, now, []string{}},
	} {
		if got := ids(unaddressed(check.replies, check.members)); !slices.Equal(got, check.want) {
			t.Errorf("%s: expected next-round members %v, got %v", check.what, check.want, got)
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
			t.Errorf("direct(%q, round=%d): expected %v, got %v", check.text, check.round, check.want, got)
		}
	}
	if direct(old, room.Message{Text: "@reviewer look"}, testReviewer(), 0) {
		t.Errorf("direct against pre-edit roster: expected false, got true")
	}
}

// TestFollowNeedsOneRosterPerEvent verifies that follow rejects nil/mismatched roster lists and invalid event rosters.
func TestFollowNeedsOneRosterPerEvent(t *testing.T) {
	found := room.Room{ID: "team", Members: testRoster(), Epoch: 1}
	one := []room.Event{{Room: "team", Seq: 1}}
	for _, check := range []struct {
		what    string
		rosters [][]room.Member
		words   string
	}{
		{"no rosters", nil, "The log has no rosters for 1 event."},
		{"empty roster list", [][]room.Member{}, "The log has 0 rosters for 1 event."},
		{"extra roster", [][]room.Member{testRoster(), testRoster()}, "The log has 2 rosters for 1 event."},
	} {
		_, err := follow(found, one, check.rosters)
		testWords(t, "following one event with "+check.what, err, check.words)
	}
	_, err := follow(found, nil, nil)
	testWords(t, "following empty log with nil rosters", err, "The log has no rosters for 0 events.")
	seated, err := follow(found, nil, [][]room.Member{})
	testOK(t, "following empty log with empty roster list", err)
	if len(seated) != 0 {
		t.Errorf("empty log rosters: expected 0 entries, got %d", len(seated))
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
		{"one member", testRoster()[:1], "Roster for event 1 has 1 member, and a discussion requires 2 to 6 members."},
		{"handle starting with dash", changed(func(helper *room.Member) { helper.Handle = "-helpy" }),
			"Roster for event 1 has member helper with an invalid handle."},
		{"reserved handle", changed(func(helper *room.Member) { helper.Handle = "All" }),
			"Roster for event 1 assigns member helper the reserved handle @All."},
		{"duplicate handle", changed(func(helper *room.Member) { helper.Handle = "MAPLE" }),
			"Roster for event 1 assigns two members the handle @MAPLE."},
		{"duplicate ID", changed(func(helper *room.Member) { helper.ID = "DEFAULT" }),
			"Roster for event 1 assigns two members the ID DEFAULT."},
		{"duplicate profile", changed(func(helper *room.Member) { helper.Profile = "DEFAULT" }),
			"Roster for event 1 assigns profile DEFAULT twice."},
	} {
		_, err := follow(found, []room.Event{message}, [][]room.Member{check.roster})
		testWords(t, "following message under roster with "+check.what, err, check.words)
	}
	seated, err = follow(found, []room.Event{message}, [][]room.Member{testRoster()})
	testOK(t, "following message under pre-edit roster", err)
	if got := seated[1]; !reflect.DeepEqual(got, testRoster()) {
		t.Errorf("message roster: expected pre-edit roster, got %+v", got)
	}
}

// testRoute saves room settings with routing mode and lead.
func testRoute(t *testing.T, store *room.Store, routing, lead string) {
	t.Helper()
	found, err := store.Room(t.Context(), "team", false)
	testOK(t, "reading room before saving settings", err)
	_, _, _, err = store.SaveSettings(t.Context(), found.Binding(), "settings:"+routing, "Ship the release", "Keep it short.\nAsk first.",
		&routing, &lead, []string{"default", "helper"})
	testOK(t, "saving "+routing+" routing", err)
}

// testLogged returns all payloads of type T from the room log in chronological order.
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

// TestPlanLeadRouting verifies lead routing: unaddressed thread-opening messages go to the lead in a silent routing task, then dispatch to assigned members.
func TestPlanLeadRouting(t *testing.T) {
	store := testStore(t, testSettings(t))
	testRoom(t, store)
	testRoute(t, store, room.RoutingLead, "default")
	testSay(t, store, "m1", "What should we do next?")
	decisions := testDrive(t, store, testLimits, map[string]string{
		"default": `Picking now, see {notes}: {"note": "the helper knows"} then {"assign": ["@HELPY"]}`, "helper": "I will take it."})
	testKinds(t, "lead-routed message", decisions, Admit, Admit, Rest, Idle)
	routing, picked := decisions[0].Work, decisions[1].Work
	switch {
	case routing.Member != "default" || !routing.Routing || routing.Round != 0 || routing.Index != 0 || routing.Seen != routing.Source-1:
		t.Errorf("routing task: expected lead at r0 p0 with seen=source-1, got %+v", routing)
	case !strings.Contains(routing.Prompt, "- @helpy (Helper)") || !strings.HasSuffix(routing.Prompt, routingAnswer) ||
		!strings.Contains(routing.Prompt, "  What should we do next?"):
		t.Errorf("routing prompt: expected members, message, and answer instructions, got %q", routing.Prompt)
	case picked.Member != "helper" || !strings.HasSuffix(picked.Prompt, fmt.Sprintf(assignedAsk, "maple")):
		t.Errorf("assigned reply: expected helper prompted with lead assignment, got %+v", picked)
	case !strings.HasPrefix(picked.Prompt, "Room purpose, set by the user: Ship the release\nRoom notes, shared with every member and stored "+
		"by the user in room settings:\n  Keep it short.\n  Ask first.\n\n"+opening):
		t.Errorf("assigned reply prompt: expected purpose and notes before messages, got %q", picked.Prompt)
	}
	assignments := testLogged[room.Assignment](t, store)
	want := room.Assignment{Discussion: picked.Discussion, Thread: "topic", Task: decisions[0].Identity.Task, Lead: "default",
		Members: []string{"helper"}}
	if len(assignments) != 1 || !reflect.DeepEqual(assignments[0], want) {
		t.Errorf("lead assignment: expected %+v, got %+v", want, assignments)
	}
	for _, reply := range testLogged[room.Reply](t, store) {
		if reply.Member == "default" {
			t.Errorf("routing task: expected no reply posted for lead, got %q", reply.Text)
		}
	}
	settled := testLogged[room.Settlement](t, store)
	if len(settled) == 0 || settled[0].Task != decisions[0].Identity.Task || !settled[0].Passed {
		t.Errorf("routing task settlement: expected pass for routing task, got %+v", settled)
	}

	alone := testStore(t, testSettings(t))
	testRoom(t, alone)
	testRoute(t, alone, room.RoutingLead, "default")
	testSay(t, alone, "m1", "What should we do next?")
	decisions = testDrive(t, alone, testLimits, map[string]string{"default": "I will handle this myself."})
	testKinds(t, "lead routing fallback", decisions, Admit, Admit, Rest, Idle)
	if lead := decisions[1].Work; lead.Member != "default" || lead.Routing || !strings.HasSuffix(lead.Prompt, mayPass) {
		t.Errorf("lead fallback reply: expected non-routing reply with mayPass, got %+v", lead)
	}
	fallback := testLogged[room.Assignment](t, alone)
	if len(fallback) != 1 || !fallback[0].Fallback || !slices.Equal(fallback[0].Members, []string{"default"}) {
		t.Errorf("lead fallback assignment: expected lead fallback, got %+v", fallback)
	}

	addressed := testStore(t, testSettings(t))
	testRoom(t, addressed)
	testRoute(t, addressed, room.RoutingLead, "default")
	testSay(t, addressed, "m1", "@helpy what should we do next?")
	decisions = testDrive(t, addressed, testLimits, map[string]string{"helper": "This."})
	testSteps(t, "directly addressed message under lead routing", decisions, "helper r0 p0 must answer",
		"rest settled silent_round", "idle")
}

// TestPlanAutomaticRouting verifies automatic routing: unaddressed thread-opening messages emit Route and fall back to all members on router failure.
func TestPlanAutomaticRouting(t *testing.T) {
	store := testStore(t, testSettings(t))
	testRoom(t, store)
	testRoute(t, store, room.RoutingAuto, "")
	testSay(t, store, "m1", "What should we do next?")
	decisions := testDrive(t, store, testLimits, map[string]string{testRouter: `{"members": ["@HELPY"]}`, "helper": "This."})
	testKinds(t, "router-routed message", decisions, Route, Admit, Rest, Idle)
	asked, _ := decisions[0].Draft.Payload.(room.Routed)
	if decisions[0].Draft.ID != "droute:"+asked.Discussion || !decisions[0].Draft.Fenced {
		t.Errorf("route decision: expected fenced room.routed draft, got %+v", decisions[0].Draft)
	}
	if picked := decisions[1].Work; picked.Member != "helper" || !strings.HasSuffix(picked.Prompt, routedAsk) {
		t.Errorf("routed reply: expected helper prompted with routedAsk, got %+v", picked)
	}
	routed := testLogged[room.Routed](t, store)
	if len(routed) != 1 || routed[0].Everyone || routed[0].Fallback || !slices.Equal(routed[0].Members, []string{"helper"}) {
		t.Errorf("router pick: expected helper only, got %+v", routed)
	}

	failed := testStore(t, testSettings(t))
	testRoom(t, failed)
	testRoute(t, failed, room.RoutingAuto, "")
	testSay(t, failed, "m1", "What should we do next?")
	decisions = testDrive(t, failed, testLimits, map[string]string{testRouter: "The helper, I think."})
	testSteps(t, "automatic routing fallback", decisions, "route", "default r0 p0 may pass", "helper r0 p1 may pass",
		"rest settled silent_round", "idle")
	if routed := testLogged[room.Routed](t, failed); len(routed) != 1 || !routed[0].Everyone || !routed[0].Fallback {
		t.Errorf("failed router pick: expected everyone fallback, got %+v", routed)
	}
}

// TestPicked verifies strict parsing of automatic router JSON responses and Routing fallback behavior.
func TestPicked(t *testing.T) {
	members := testRoster()
	for _, check := range []struct {
		answer   string
		picked   []string
		answered bool
	}{
		{`{"members": ["helpy"]}`, []string{"helper"}, true},
		{"```json\n{\"members\": \"everyone\"}\n```", nil, true},
		{` {"members": ["@HELPY", "maple"]} `, []string{"helper", "default"}, true},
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
			t.Errorf("Picked(%q): expected (%v, %v), got (%v, %v)", check.answer, check.picked, check.answered, picked, answered)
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
		{"failed call", nil, false, room.Routed{Members: []string{}, Everyone: true, Fallback: true}},
		{"everyone pick", nil, true, room.Routed{Members: []string{}, Everyone: true}},
		{"subset pick", []string{"helper", "default"}, true, room.Routed{Members: []string{"default", "helper"}}},
		{"unseated pick", []string{"gone"}, true, room.Routed{Members: []string{}, Everyone: true, Fallback: true}},
	} {
		check.want.Discussion, check.want.Thread = "user:x", "topic"
		if got, _ := Routing(found, asked, check.picked, check.answered).Payload.(room.Routed); !reflect.DeepEqual(got, check.want) {
			t.Errorf("Routing(%s): expected %+v, got %+v", check.what, check.want, got)
		}
	}
}

// TestAssignment verifies parsing of lead assignment JSON objects in text.
func TestAssignment(t *testing.T) {
	members := testRoster()
	for _, check := range []struct {
		answer string
		want   []string
	}{
		{`{"assign": ["helpy"]}`, []string{"helper"}},
		{`See {notes} and {"assign": ["@HELPY", "maple"]}.`, []string{"default", "helper"}},
		{`{"other": 1} {"assign": ["helpy"]}`, []string{"helper"}},
		{`{"assign": "helpy"} {"assign": ["helpy"]}`, nil},
		{`{"assign": ["ghost"]}`, nil},
		{`{"assign": [3, " @maple "]}`, []string{"default"}},
		{`No object here.`, nil},
	} {
		if got := assignment(check.answer, members); !slices.Equal(got, check.want) {
			t.Errorf("assignment(%q): expected %v, got %v", check.answer, check.want, got)
		}
	}
}

// TestReasonPassedAndUnframedReadTheText verifies that Reason keeps a known cause and otherwise infers one from the error text, that
// Passed reads a pass token, and that unframed quotes notice prefixes in a member reply.
func TestReasonPassedAndUnframedReadTheText(t *testing.T) {
	for _, check := range []struct{ cause, text, want string }{
		{"rate_limit", "The request failed.", "rate_limit"},
		{"unknown", "HTTP 429 Too Many Requests", "rate_limit"},
		{"", "The provider said: invalid API key.", "auth"},
		{"", "dial tcp: lookup example.com: no such host", "network"},
		{"", "Something odd happened.", unknown},
	} {
		if got := Reason(check.cause, check.text); got != check.want {
			t.Errorf("Reason(%q, %q): expected %q, got %q", check.cause, check.text, check.want, got)
		}
	}
	for text, want := range map[string]bool{" (Pass). ": true, "": true, "I pass on this one.": false} {
		if got := Passed(text); got != want {
			t.Errorf("Passed(%q): expected %v, got %v", text, want, got)
		}
	}
	text := "[System note: hi] and [SYSTEM] stay [plain]"
	if got, want := unframed(text), "[member-quoted System note: hi] and [member-quoted SYSTEM] stay [plain]"; got != want {
		t.Errorf("unframed(%q): expected %q, got %q", text, want, got)
	}
}
