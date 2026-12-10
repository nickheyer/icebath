package sessions

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractSent returns the text sent to the model of each row the replay reads, in order
func messagesContractSent(t *testing.T, st *store, id string) []string {
	t.Helper()
	replay, err := st.Conversation(t.Context(), id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(replay))
	for i, m := range replay {
		out[i] = m.GetSent()
	}
	return out
}

// The stamp of one row replays as given, and an empty sent text takes it off again (upstream
// test_set_message_api_content_is_a_guarded_row_addressed_stamp, the stamp replayed verbatim and None clearing it)
func TestSetSentReplaysAsGivenAndClears(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	if changed, err := st.SetSent(ctx, id, list[2].GetId(), "u2", "u2 [exact api bytes]"); err != nil || !changed {
		t.Fatalf("the stamp answered %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, []string{"", "", "u2 [exact api bytes]", "", "", ""}) {
		t.Errorf("the replay sends %q", got)
	}
	if changed, err := st.SetSent(ctx, id, list[2].GetId(), "u2", ""); err != nil || !changed {
		t.Fatalf("the stamp that clears answered %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, make([]string, 6)) {
		t.Errorf("after the clearing the replay sends %q", got)
	}
}

// The stamp of the newest user row lands only on the newest active one with the text: an older row's text stamps nothing, a rewind makes
// an older row the newest, a repeated turn takes the stamp meant for its older twin, and a session the store does not have stamps
// nothing (upstream test_set_latest_user_api_content_addresses_only_the_newest_active_user_row)
func TestSetLatestSentFollowsTheNewestActiveUserRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	if changed, err := st.SetLatestSent(ctx, id, "u2", "x"); err != nil || changed {
		t.Errorf("a stamp of an older row's text answered %v, %v", changed, err)
	}
	if changed, err := st.SetLatestSent(ctx, id, "u3", "u3 [api]"); err != nil || !changed {
		t.Fatalf("the stamp of the newest row answered %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, []string{"", "", "", "", "u3 [api]", ""}) {
		t.Errorf("the replay sends %q", got)
	}
	messagesContractRewindFrom(t, st, id, list[4].GetId())
	if changed, err := st.SetLatestSent(ctx, id, "u2", "u2 [api]"); err != nil || !changed {
		t.Fatalf("after the rewind the stamp of u2 answered %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, []string{"", "", "u2 [api]", ""}) {
		t.Errorf("after the rewind the replay sends %q", got)
	}
	if changed, err := st.SetLatestSent(ctx, "nobody", "u2", "x"); err != nil || changed {
		t.Errorf("a stamp in a session the store does not have answered %v, %v", changed, err)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "u2")); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.SetLatestSent(ctx, id, "u2", "meant for the older u2"); err != nil || !changed {
		t.Fatalf("the stamp of a repeated turn answered %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, []string{"", "", "u2 [api]", "", "meant for the older u2"}) {
		t.Errorf("after the repeated turn the replay sends %q", got)
	}
}
