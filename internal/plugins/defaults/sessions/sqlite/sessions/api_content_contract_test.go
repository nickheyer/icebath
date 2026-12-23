package sessions

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractSent returns the Sent text for each replayed row in order.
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

// SetSent replays the stamped text verbatim and clears it when passed an empty string (upstream
// test_set_message_api_content_is_a_guarded_row_addressed_stamp).
func TestSetSentReplaysAsGivenAndClears(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	if changed, err := st.SetSent(ctx, id, list[2].GetId(), "u2", "u2 [exact api bytes]"); err != nil || !changed {
		t.Fatalf("SetSent returned %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, []string{"", "", "u2 [exact api bytes]", "", "", ""}) {
		t.Errorf("replay returned %q", got)
	}
	if changed, err := st.SetSent(ctx, id, list[2].GetId(), "u2", ""); err != nil || !changed {
		t.Fatalf("clearing SetSent returned %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, make([]string, 6)) {
		t.Errorf("replay after clearing returned %q", got)
	}
}

// SetLatestSent targets only the newest active user row matching text: older rows are ignored, rewind promotes the previous user row,
// repeated turns target the newest copy, and unknown sessions do nothing (upstream
// test_set_latest_user_api_content_addresses_only_the_newest_active_user_row).
func TestSetLatestSentFollowsTheNewestActiveUserRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	if changed, err := st.SetLatestSent(ctx, id, "u2", "x"); err != nil || changed {
		t.Errorf("SetLatestSent on older row returned %v, %v", changed, err)
	}
	if changed, err := st.SetLatestSent(ctx, id, "u3", "u3 [api]"); err != nil || !changed {
		t.Fatalf("SetLatestSent on newest row returned %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, []string{"", "", "", "", "u3 [api]", ""}) {
		t.Errorf("replay returned %q", got)
	}
	messagesContractRewindFrom(t, st, id, list[4].GetId())
	if changed, err := st.SetLatestSent(ctx, id, "u2", "u2 [api]"); err != nil || !changed {
		t.Fatalf("SetLatestSent on u2 after rewind returned %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, []string{"", "", "u2 [api]", ""}) {
		t.Errorf("replay after rewind returned %q", got)
	}
	if changed, err := st.SetLatestSent(ctx, "nobody", "u2", "x"); err != nil || changed {
		t.Errorf("SetLatestSent on unknown session returned %v, %v", changed, err)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "u2")); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.SetLatestSent(ctx, id, "u2", "meant for the older u2"); err != nil || !changed {
		t.Fatalf("SetLatestSent on repeated turn returned %v, %v", changed, err)
	}
	if got := messagesContractSent(t, st, id); !slices.Equal(got, []string{"", "", "u2 [api]", "", "meant for the older u2"}) {
		t.Errorf("replay after repeated turn returned %q", got)
	}
}
