package sessions

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A reaction on a message that carries media and no text is told with an empty text, the text of the row alone and never its media
// (upstream test_take_unseen_reactions_text_is_the_plain_string_content_only)
func TestUnseenReactionsTellTheTextAlone(t *testing.T) {
	t.Parallel()
	picture := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	st, id := pruneOwned(t, picture)
	if _, ok, err := st.React(t.Context(), id, picture.GetId(), "👍", "user"); err != nil || !ok {
		t.Fatalf("the reaction gives %v, %v", ok, err)
	}
	told, err := st.UnseenReactions(t.Context(), id, "user")
	if err != nil || len(told) != 1 || told[0].GetMessage() != picture.GetId() || told[0].GetRole() != sessionsv1.Role_ROLE_USER || told[0].GetText() != "" {
		t.Errorf("the reaction is told as %v (%v), want the row with no text", told, err)
	}
}

// Telling the reactions marks them told and changes nothing the model reads. A session the store does not have and an author without a
// reaction tell nothing, and the same emoji set again after it was told takes the reaction back instead of telling it again (upstream
// test_take_unseen_reactions_surfaces_each_reaction_exactly_once)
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
			t.Fatalf("the reaction %q on row %d gives %v, %v", r.emoji, r.row, ok, err)
		}
	}
	before, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	told, err := st.UnseenReactions(ctx, id, "user")
	if err != nil || len(told) != 2 || told[0].GetMessage() != list[1].GetId() || told[1].GetEmoji() != "❤️" {
		t.Fatalf("the reactions told are %v (%v)", told, err)
	}
	for _, c := range []struct{ session, author string }{{"nobody", "user"}, {id, ""}, {id, "user"}} {
		if again, err := st.UnseenReactions(ctx, c.session, c.author); err != nil || len(again) != 0 {
			t.Errorf("the reactions of %q in %q tell %v (%v)", c.author, c.session, again, err)
		}
	}
	after, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rowIDList(after), rowIDList(before)) || !slices.Equal(rowsTexts(after), rowsTexts(before)) {
		t.Errorf("telling the reactions changed the replay from %v to %v", rowIDList(before), rowIDList(after))
	}
	for i := range before {
		if after[i].GetVersion() != before[i].GetVersion() || after[i].GetRole() != before[i].GetRole() {
			t.Errorf("telling the reactions changed row %d", before[i].GetId())
		}
	}
	if _, ok, err := st.React(ctx, id, list[1].GetId(), "🔥", "user"); err != nil || !ok {
		t.Fatalf("a new reaction gives %v, %v", ok, err)
	}
	if left, ok, err := st.React(ctx, id, list[3].GetId(), "❤️", "user"); err != nil || !ok || !slices.Equal(reactionTexts(left), []string{"agent:👀"}) {
		t.Fatalf("the same emoji set again gives %v, %v, %v", reactionTexts(left), ok, err)
	}
	if told, err := st.UnseenReactions(ctx, id, "user"); err != nil || len(told) != 1 || told[0].GetEmoji() != "🔥" ||
		told[0].GetMessage() != list[1].GetId() || told[0].GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
		t.Errorf("after a new reaction and a reaction taken back the reactions told are %v (%v)", told, err)
	}
}
