package sessions

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// reactionTexts formats reactions as "author:emoji" in list order.
func reactionTexts(list []*sessionsv1.Reaction) []string {
	out := []string{}
	for _, r := range list {
		out = append(out, r.GetAuthor()+":"+r.GetEmoji())
	}
	return out
}

// markOf formats a session's ConversationMark fields into a comparable string.
func markOf(t *testing.T, st *store, id string, lineage bool) string {
	t.Helper()
	mark, err := st.ConversationMark(t.Context(), id, lineage)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(mark.Lineage, mark.Active, mark.Last, mark.Revision)
}

// Verify tapback semantics: one reaction per author per row (updating moves to end, repeating or clearing removes it),
// monotonic ConversationMark fingerprints, and no changes to message versions, counts, or transcript_revision.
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
			t.Fatalf("React(%q by %q) = %v, %v", emoji, author, ok, err)
		}
		if got := reactionTexts(list); !slices.Equal(got, append([]string{}, want...)) {
			t.Fatalf("reactions after (%q by %q) = %v, want %v", emoji, author, got, want)
		}
		mark := markOf(t, st, id, false)
		if seen[mark] {
			t.Fatalf("duplicate ConversationMark %s after (%q by %q)", mark, emoji, author)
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
	// Removing a non-existent reaction is a no-op that still returns the message's current reactions.
	before := markOf(t, st, id, false)
	list, ok, err := st.React(ctx, id, reply.GetId(), " ", "user")
	if err != nil || !ok || !slices.Equal(reactionTexts(list), []string{":👀", "agent:🎉"}) {
		t.Fatalf("no-op clear returned %v, %v, %v", reactionTexts(list), ok, err)
	}
	if after := markOf(t, st, id, false); after != before {
		t.Errorf("no-op reaction changed fingerprint from %s to %s", before, after)
	}
	if got := revisionOf(t, st, id); got != revision {
		t.Errorf("reactions changed transcript_revision from %d to %d", revision, got)
	}
	again, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	for i := range stored {
		if again[i].GetVersion() != stored[i].GetVersion() || again[i].GetText() != stored[i].GetText() {
			t.Errorf("reaction modified row %d: (%q, %s) -> (%q, %s)", stored[i].GetId(), stored[i].GetText(), stored[i].GetVersion(),
				again[i].GetText(), again[i].GetVersion())
		}
	}
	read, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if read.GetMessages() != 2 {
		t.Errorf("reactions changed message count to %d, want 2", read.GetMessages())
	}
}

// Verify reactions succeed only on active or compacted rows in the target session's resume lineage
// and ignore rewound, unknown, cross-session, or future-segment rows.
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
			t.Fatalf("React(%q, %d) = %v, want %v", session, message, ok, want)
		}
		if !ok && (list != nil || readCount(t, st, `SELECT COUNT(*) FROM message_reactions`) != written) {
			t.Fatalf("rejected React(%q, %d) returned %v or modified message_reactions", session, message, list)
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
	// Continuation segments can react to ancestor rows, but ancestor sessions cannot reach child rows.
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
	// Reactions on ancestor rows are stored under the ancestor session ID and advance the child's lineage fingerprint.
	if list, ok, err := st.React(ctx, child.GetId(), folded.GetId(), "🎉", "user"); err != nil || !ok || !slices.Equal(reactionTexts(list),
		[]string{"user:🎉"}) {
		t.Fatalf("React on ancestor folded row = %v, %v, %v", reactionTexts(list), ok, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM message_reactions WHERE message_id = ? AND session_id = ? AND emoji = '🎉'`, folded.GetId(),
		id); n != 1 {
		t.Errorf("ancestor reaction row count = %d, want 1", n)
	}
	before := markOf(t, st, child.GetId(), true)
	if _, ok, err := st.React(ctx, child.GetId(), ask.GetId(), "🎉", "user"); err != nil || !ok {
		t.Fatalf("React on ancestor active row = %v, %v", ok, err)
	}
	if after := markOf(t, st, child.GetId(), true); after == before {
		t.Errorf("ancestor reaction did not advance lineage ConversationMark from %s", after)
	}
}

// Verify UnseenReactions surfaces reactions once per author in row order with seen timestamps preserved in Display view.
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
			t.Fatalf("React(%q on row %d) returned %v, %v", r.emoji, r.message, ok, err)
		}
	}
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, gone.GetId())
	// Display view returns all reactions before any are marked seen.
	display, err := st.Messages(ctx, id, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	shownReply := messageWithUID(display, reply.GetUid())
	if got := reactionTexts(shownReply.GetReactions()); !slices.Equal(got, []string{"user:👍", "agent:🎉"}) {
		t.Fatalf("display reply reactions = %v", got)
	}
	for _, r := range shownReply.GetReactions() {
		if r.GetSeen() || r.GetAt() == nil || r.GetAt().AsTime().Before(start.Add(-time.Second)) || r.GetAt().AsTime().After(time.Now().Add(time.Second)) {
			t.Errorf("display reaction = %v, want unseen with current timestamp", r)
		}
	}
	told, err := st.UnseenReactions(ctx, id, "user")
	if err != nil {
		t.Fatal(err)
	}
	want := []*sessionsv1.Reacted{{Message: ask.GetId(), Role: sessionsv1.Role_ROLE_USER, Emoji: "🔥", Text: "ask"},
		{Message: reply.GetId(), Role: sessionsv1.Role_ROLE_ASSISTANT, Emoji: "👍", Text: "reply"}}
	if len(told) != len(want) {
		t.Fatalf("UnseenReactions = %v, want %v", told, want)
	}
	for i := range want {
		if !proto.Equal(told[i], want[i]) {
			t.Errorf("reaction %d = %v, want %v", i, told[i], want[i])
		}
	}
	if again, err := st.UnseenReactions(ctx, id, "user"); err != nil || len(again) != 0 {
		t.Errorf("second UnseenReactions = %v (%v), want empty", again, err)
	}
	// Check reply reactions' Seen flags against the expected predicate.
	toldOn := func(when string, marked func(author string) bool) {
		t.Helper()
		shown, err := st.Messages(ctx, id, sessions.Display)
		if err != nil {
			t.Fatal(err)
		}
		reactions := messageWithUID(shown, reply.GetUid()).GetReactions()
		if len(reactions) != 2 {
			t.Fatalf("%s: display reply reactions = %v", when, reactions)
		}
		for _, r := range reactions {
			if r.GetSeen() != marked(r.GetAuthor()) {
				t.Errorf("%s: unexpected Seen state on %v", when, r)
			}
		}
	}
	toldOn("after user UnseenReactions", func(author string) bool { return author == "user" })
	if agent, err := st.UnseenReactions(ctx, id, "agent"); err != nil || len(agent) != 1 || agent[0].GetEmoji() != "🎉" {
		t.Errorf("agent UnseenReactions = %v (%v), want single unseen reaction", agent, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM message_reactions WHERE message_id = ? AND seen = 0`, gone.GetId()); n != 1 {
		t.Errorf("rewound row reaction was unexpectedly marked seen")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM message_reactions WHERE session_id = ? AND seen = 0`, other); n != 1 {
		t.Errorf("other session reaction was unexpectedly marked seen")
	}
	if none, err := st.UnseenReactions(ctx, "", "user"); err != nil || none != nil {
		t.Errorf("empty session UnseenReactions = %v (%v), want nil", none, err)
	}
	toldOn("after agent UnseenReactions", func(string) bool { return true })
	// Replacing a seen reaction creates a new unseen reaction.
	if _, ok, err := st.React(ctx, id, reply.GetId(), "🔥", "user"); err != nil || !ok {
		t.Fatalf("replacement React returned %v, %v", ok, err)
	}
	if told, err := st.UnseenReactions(ctx, id, "user"); err != nil || len(told) != 1 || told[0].GetEmoji() != "🔥" {
		t.Errorf("UnseenReactions after replacement = %v (%v)", told, err)
	}
}

// Verify reacted omits cleared markers and skips nil/unsaved messages safely.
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
			t.Fatalf("React(%q) returned %v, %v", emoji, ok, err)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM message_reactions WHERE message_id = ? AND emoji = ''`, reply.GetId()); n != 1 {
		t.Fatalf("cleared marker count = %d, want 1", n)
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
		t.Errorf("cleared reaction appeared in list: %v", listed[0].GetReactions())
	}
	if len(unstored.GetReactions()) != 1 {
		t.Errorf("unsaved message reactions modified: %v", unstored.GetReactions())
	}
	if err := reacted(ctx, db, nil); err != nil {
		t.Errorf("reacted(nil) returned %v", err)
	}
}
