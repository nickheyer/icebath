package sessions

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify UnseenReactions reports only the plain-text body (empty when media-only).
func TestUnseenReactionsTellTheTextAlone(t *testing.T) {
	t.Parallel()
	picture := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	st, id := pruneOwned(t, picture)
	if _, ok, err := st.React(t.Context(), id, picture.GetId(), "👍", "user"); err != nil || !ok {
		t.Fatalf("React returned %v, %v", ok, err)
	}
	told, err := st.UnseenReactions(t.Context(), id, "user")
	if err != nil || len(told) != 1 || told[0].GetMessage() != picture.GetId() || told[0].GetRole() != sessionsv1.Role_ROLE_USER || told[0].GetText() != "" {
		t.Errorf("UnseenReactions = %v (%v), want empty-text row", told, err)
	}
}

// Verify UnseenReactions marks reactions seen once per author without altering transcript order, text,
// or message versions, and toggling the same emoji removes the reaction rather than surfacing it again.
func TestUnseenReactionsLeaveTheReplayAlone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	for _, r := range []struct {
		row    int64
		emoji  string
		author string
	}{{list[1].GetId(), "👍", "user"}, {list[3].GetId(), "❤️", "user"}, {list[3].GetId(), "👀", "agent"}} {
		if _, ok, err := st.React(ctx, id, r.row, r.emoji, r.author); err != nil || !ok {
			t.Fatalf("React(%q on row %d) returned %v, %v", r.emoji, r.row, ok, err)
		}
	}
	before, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	told, err := st.UnseenReactions(ctx, id, "user")
	if err != nil || len(told) != 2 || told[0].GetMessage() != list[1].GetId() || told[1].GetEmoji() != "❤️" {
		t.Fatalf("UnseenReactions = %v (%v)", told, err)
	}
	for _, c := range []struct{ session, author string }{{"nobody", "user"}, {id, ""}, {id, "user"}} {
		if again, err := st.UnseenReactions(ctx, c.session, c.author); err != nil || len(again) != 0 {
			t.Errorf("UnseenReactions(%q, %q) = %v (%v), want empty", c.author, c.session, again, err)
		}
	}
	after, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rowIDList(after), rowIDList(before)) || !slices.Equal(rowsTexts(after), rowsTexts(before)) {
		t.Errorf("UnseenReactions changed conversation replay from %v to %v", rowIDList(before), rowIDList(after))
	}
	for i := range before {
		if after[i].GetVersion() != before[i].GetVersion() || after[i].GetRole() != before[i].GetRole() {
			t.Errorf("UnseenReactions modified row %d", before[i].GetId())
		}
	}
	if _, ok, err := st.React(ctx, id, list[1].GetId(), "🔥", "user"); err != nil || !ok {
		t.Fatalf("replacement React returned %v, %v", ok, err)
	}
	if left, ok, err := st.React(ctx, id, list[3].GetId(), "❤️", "user"); err != nil || !ok || !slices.Equal(reactionTexts(left), []string{"agent:👀"}) {
		t.Fatalf("toggle React returned %v, %v, %v", reactionTexts(left), ok, err)
	}
	if told, err := st.UnseenReactions(ctx, id, "user"); err != nil || len(told) != 1 || told[0].GetEmoji() != "🔥" ||
		told[0].GetMessage() != list[1].GetId() || told[0].GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
		t.Errorf("UnseenReactions after add/remove = %v (%v)", told, err)
	}
}
