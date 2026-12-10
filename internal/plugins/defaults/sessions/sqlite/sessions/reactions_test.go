package sessions

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// reactionTexts writes each reaction as author:emoji, in the order of the list
func reactionTexts(list []*sessionsv1.Reaction) []string {
	out := []string{}
	for _, r := range list {
		out = append(out, r.GetAuthor()+":"+r.GetEmoji())
	}
	return out
}

// markOf reads the fingerprint of a replay of the session as one comparable text
func markOf(t *testing.T, st *store, id string, lineage bool) string {
	t.Helper()
	mark, err := st.ConversationMark(t.Context(), id, lineage)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(mark.Lineage, mark.Active, mark.Last, mark.Revision)
}

// A reaction follows the tapback rules: one reaction for each author on a row, a different emoji replaces it and goes last, the same emoji
// again or an empty one takes it back, and an empty author is an author like any other. A reaction never changes the row, its version, the
// transcript revision or the counts, and each write moves the fingerprint of a replay to a value it never had (upstream
// test_messages_contract reactions and test_conversation_revision_moves_on_every_transcript_change_and_only_then)
func TestReactionsFollowTapback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	ask, reply := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	if err := st.Append(ctx, id, ask, reply); err != nil {
		t.Fatal(err)
	}
	revision := revisionOf(t, st, id)
	stored, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{markOf(t, st, id, false): true}
	react := func(emoji, author string, want ...string) {
		t.Helper()
		list, ok, err := st.React(ctx, id, reply.GetId(), emoji, author)
		if err != nil || !ok {
			t.Fatalf("a reaction %q by %q gives %v, %v", emoji, author, ok, err)
		}
		if got := reactionTexts(list); !slices.Equal(got, append([]string{}, want...)) {
			t.Fatalf("after a reaction %q by %q the row has %v, want %v", emoji, author, got, want)
		}
		mark := markOf(t, st, id, false)
		if seen[mark] {
			t.Fatalf("after a reaction %q by %q the fingerprint %s came back", emoji, author, mark)
		}
		seen[mark] = true
	}
	react("👍", "user", "user:👍")
	react("🎉", "agent", "user:👍", "agent:🎉")
	react("🔥", "user", "agent:🎉", "user:🔥")
	react("🔥", "user", "agent:🎉")
	react("", "agent")
	react("👀", "", ":👀")
	react("🎉", "agent", ":👀", "agent:🎉")
	// Taking back a reaction the author does not have writes nothing and still returns the row's reactions
	before := markOf(t, st, id, false)
	list, ok, err := st.React(ctx, id, reply.GetId(), " ", "user")
	if err != nil || !ok || !slices.Equal(reactionTexts(list), []string{":👀", "agent:🎉"}) {
		t.Fatalf("an empty reaction of an author without one gives %v, %v, %v", reactionTexts(list), ok, err)
	}
	if after := markOf(t, st, id, false); after != before {
		t.Errorf("a reaction that changed nothing moved the fingerprint from %s to %s", before, after)
	}
	if got := revisionOf(t, st, id); got != revision {
		t.Errorf("the reactions moved the transcript revision from %d to %d", revision, got)
	}
	again, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	for i := range stored {
		if again[i].GetVersion() != stored[i].GetVersion() || again[i].GetText() != stored[i].GetText() {
			t.Errorf("the reactions changed the row %d from %q (%s) to %q (%s)", stored[i].GetId(), stored[i].GetText(), stored[i].GetVersion(),
				again[i].GetText(), again[i].GetVersion())
		}
	}
	read, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if read.GetMessages() != 2 {
		t.Errorf("the reactions changed the message count to %d", read.GetMessages())
	}
}

// A reaction lands only on a row that a resume of the session shows: an active or folded row of a session of its resume lineage. A
// rewound row, a row of another session, a row of a later segment, an unknown row and an unknown session read as no row, and nothing is
// written for them
func TestReactionsLandOnRowsAResumeShows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	exec := storeExec(t, st)
	id := ownedTestSession(t, st)
	ask, folded, rewound := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "folded"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "rewound")
	if err := st.Append(ctx, id, ask, folded, rewound); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, folded.GetId())
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, rewound.GetId())
	other := ownedTestSession(t, st)
	foreign := plainMessage(sessionsv1.Role_ROLE_USER, "elsewhere")
	if err := st.Append(ctx, other, foreign); err != nil {
		t.Fatal(err)
	}
	lands := func(session string, message int64, want bool) {
		t.Helper()
		written := readCount(t, st, `SELECT COUNT(*) FROM message_reactions`)
		list, ok, err := st.React(ctx, session, message, "👍", "user")
		if err != nil {
			t.Fatal(err)
		}
		if ok != want {
			t.Fatalf("a reaction on row %d of %q lands %v, want %v", message, session, ok, want)
		}
		if !ok && (list != nil || readCount(t, st, `SELECT COUNT(*) FROM message_reactions`) != written) {
			t.Fatalf("a reaction on row %d of %q that did not land returned %v or wrote a row", message, session, list)
		}
	}
	lands(id, ask.GetId(), true)
	lands(id, folded.GetId(), true)
	lands(id, rewound.GetId(), false)
	lands(id, foreign.GetId(), false)
	lands(id, 0, false)
	lands(id, 999999, false)
	lands("", ask.GetId(), false)
	lands("20260101_000000_nobody", ask.GetId(), false)
	// Across a continuation the later segment reaches the rows of the earlier one, and the earlier one never reaches the later one
	carried := proto.Clone(ask).(*sessionsv1.Message)
	carried.Id, carried.Time = 0, nil
	child, err := st.Continue(ctx, id, revisionOf(t, st, id), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("so far"), carried})
	if err != nil {
		t.Fatal(err)
	}
	later := plainMessage(sessionsv1.Role_ROLE_USER, "later")
	if err := st.Append(ctx, child.GetId(), later); err != nil {
		t.Fatal(err)
	}
	lands(id, later.GetId(), false)
	// The reaction on a row of the earlier segment is kept with that segment, and moves the fingerprint of the lineage of the later one
	if list, ok, err := st.React(ctx, child.GetId(), folded.GetId(), "🎉", "user"); err != nil || !ok || !slices.Equal(reactionTexts(list),
		[]string{"user:🎉"}) {
		t.Fatalf("a reaction on the earlier segment's folded row gives %v, %v, %v", reactionTexts(list), ok, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM message_reactions WHERE message_id = ? AND session_id = ? AND emoji = '🎉'`, folded.GetId(),
		id); n != 1 {
		t.Errorf("the reaction on the earlier segment's row is kept %d times with that segment", n)
	}
	before := markOf(t, st, child.GetId(), true)
	if _, ok, err := st.React(ctx, child.GetId(), ask.GetId(), "🎉", "user"); err != nil || !ok {
		t.Fatalf("a reaction on the first row through the later segment gives %v, %v", ok, err)
	}
	if after := markOf(t, st, child.GetId(), true); after == before {
		t.Errorf("a reaction on an earlier segment left the fingerprint of the lineage at %s", after)
	}
}

// The reactions not told yet are told once each, in the order of their rows, with the row's role and text, and only the author's: a later
// read tells nothing, another author's stay to be told until that author reads them, a rewound row's stay untold, and another session's
// are never told. The display reads carry every reaction with its emoji, author, time and whether it was told
func TestUnseenReactionsAreToldOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	exec := storeExec(t, st)
	id := ownedTestSession(t, st)
	ask, reply, gone := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "gone")
	if err := st.Append(ctx, id, ask, reply, gone); err != nil {
		t.Fatal(err)
	}
	other := ownedTestSession(t, st)
	elsewhere := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "elsewhere")
	if err := st.Append(ctx, other, elsewhere); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for _, r := range []struct {
		session string
		message int64
		emoji   string
		author  string
	}{{id, reply.GetId(), "👍", "user"}, {id, ask.GetId(), "🔥", "user"}, {id, reply.GetId(), "🎉", "agent"}, {id, gone.GetId(), "👀", "user"},
		{other, elsewhere.GetId(), "👍", "user"}} {
		if _, ok, err := st.React(ctx, r.session, r.message, r.emoji, r.author); err != nil || !ok {
			t.Fatalf("the reaction %q on row %d gives %v, %v", r.emoji, r.message, ok, err)
		}
	}
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, gone.GetId())
	// The display read carries each reaction, none told yet
	display, err := st.Messages(ctx, id, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	shownReply := messageWithUID(display, reply.GetUid())
	if got := reactionTexts(shownReply.GetReactions()); !slices.Equal(got, []string{"user:👍", "agent:🎉"}) {
		t.Fatalf("the display shows the reactions %v on the reply", got)
	}
	for _, r := range shownReply.GetReactions() {
		if r.GetSeen() || r.GetAt() == nil || r.GetAt().AsTime().Before(start.Add(-time.Second)) || r.GetAt().AsTime().After(time.Now().Add(time.Second)) {
			t.Errorf("the display shows the reaction %v, want it untold at the time it was set", r)
		}
	}
	told, err := st.UnseenReactions(ctx, id, "user")
	if err != nil {
		t.Fatal(err)
	}
	want := []*sessionsv1.Reacted{{Message: ask.GetId(), Role: sessionsv1.Role_ROLE_USER, Emoji: "🔥", Text: "ask"},
		{Message: reply.GetId(), Role: sessionsv1.Role_ROLE_ASSISTANT, Emoji: "👍", Text: "reply"}}
	if len(told) != len(want) {
		t.Fatalf("the reactions told are %v, want %v", told, want)
	}
	for i := range want {
		if !proto.Equal(told[i], want[i]) {
			t.Errorf("reaction %d is told as %v, want %v", i, told[i], want[i])
		}
	}
	if again, err := st.UnseenReactions(ctx, id, "user"); err != nil || len(again) != 0 {
		t.Errorf("a second read tells %v (%v), want nothing", again, err)
	}
	// toldOn reads the reactions the display shows on the reply and wants each one told when marked says so for its author
	toldOn := func(when string, marked func(author string) bool) {
		t.Helper()
		shown, err := st.Messages(ctx, id, sessions.Display)
		if err != nil {
			t.Fatal(err)
		}
		reactions := messageWithUID(shown, reply.GetUid()).GetReactions()
		if len(reactions) != 2 {
			t.Fatalf("%s the display shows the reactions %v on the reply", when, reactions)
		}
		for _, r := range reactions {
			if r.GetSeen() != marked(r.GetAuthor()) {
				t.Errorf("%s the display shows %v", when, r)
			}
		}
	}
	toldOn("after the user's reactions were told", func(author string) bool { return author == "user" })
	if agent, err := st.UnseenReactions(ctx, id, "agent"); err != nil || len(agent) != 1 || agent[0].GetEmoji() != "🎉" {
		t.Errorf("the other author's reactions read as %v (%v), want the one untold", agent, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM message_reactions WHERE message_id = ? AND seen = 0`, gone.GetId()); n != 1 {
		t.Errorf("the reaction on the rewound row was marked told")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM message_reactions WHERE session_id = ? AND seen = 0`, other); n != 1 {
		t.Errorf("another session's reaction was marked told")
	}
	if none, err := st.UnseenReactions(ctx, "", "user"); err != nil || none != nil {
		t.Errorf("an empty session tells %v (%v)", none, err)
	}
	toldOn("after the agent's reaction was told too", func(string) bool { return true })
	// Replacing a told reaction makes a new one that is told again
	if _, ok, err := st.React(ctx, id, reply.GetId(), "🔥", "user"); err != nil || !ok {
		t.Fatalf("a replacing reaction gives %v, %v", ok, err)
	}
	if told, err := st.UnseenReactions(ctx, id, "user"); err != nil || len(told) != 1 || told[0].GetEmoji() != "🔥" {
		t.Errorf("after a replacing reaction the reactions told are %v (%v)", told, err)
	}
}

// The display reads leave a cleared reaction out, and a message without a stored id, an empty list and a list of rows without reactions
// get no reactions and run no failing query
func TestReactedFillsOnlyLiveReactions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	reply := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	if err := st.Append(ctx, id, reply); err != nil {
		t.Fatal(err)
	}
	for _, emoji := range []string{"👍", "👍"} {
		if _, ok, err := st.React(ctx, id, reply.GetId(), emoji, "user"); err != nil || !ok {
			t.Fatalf("the reaction %q gives %v, %v", emoji, ok, err)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM message_reactions WHERE message_id = ? AND emoji = ''`, reply.GetId()); n != 1 {
		t.Fatalf("taking a reaction back left %d cleared marks, want one", n)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	unstored := &sessionsv1.Message{Reactions: []*sessionsv1.Reaction{{Emoji: "x"}}}
	listed := []*sessionsv1.Message{proto.Clone(reply).(*sessionsv1.Message), unstored}
	if err := reacted(ctx, db, listed); err != nil {
		t.Fatal(err)
	}
	if len(listed[0].GetReactions()) != 0 {
		t.Errorf("a cleared reaction reads as %v", listed[0].GetReactions())
	}
	if len(unstored.GetReactions()) != 1 {
		t.Errorf("a message without a stored id had its reactions changed to %v", unstored.GetReactions())
	}
	if err := reacted(ctx, db, nil); err != nil {
		t.Errorf("an empty list gives %v", err)
	}
}
