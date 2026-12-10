package sessions

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The recent browse walks a compression chain within its lineage bound in each direction: a chain of a first session and two
// continuations fits a bound of three, so its tip is listed, and a bound of two cuts the walk before the first session, so the chain is left
// out rather than listed from where the walk stopped (upstream test_list_recent_sessions_lineage_ceiling_counts_seeds_per_direction)
func TestSessionsContractRecentLeavesOutAChainPastItsBound(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	walkSession(t, st, "sessions-rc-r", "", "", sessions.EndCompression)
	walkSession(t, st, "sessions-rc-c", "sessions-rc-r", sessions.RelationContinuation, sessions.EndCompression)
	walkSession(t, st, "sessions-rc-t", "sessions-rc-c", sessions.RelationContinuation, "")
	fits, err := st.Recent(ctx, sessions.RecentAsk{Limit: 1, Candidates: 1, Lineage: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(fits) != 1 || fits[0].GetId() != "sessions-rc-t" {
		t.Fatalf("a bound of three lists %v, want the tip", fits)
	}
	cut, err := st.Recent(ctx, sessions.RecentAsk{Limit: 1, Candidates: 1, Lineage: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(cut) != 0 {
		t.Fatalf("a bound of two lists %v, want the cut chain left out", cut)
	}
}

// The gateway listing carries each session's usage, with the deltas queued before it written first, and its chat facts: none and zero
// before any, the queued tokens once a call was counted, and the display name and origin a later write filled where the first left them
// unset (upstream test_gateway_entry_carries_usage_and_peer_columns)
func TestSessionsContractRoutedCarriesUsageAndChatFacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	id := storedSession(t, st, &sessionsv1.Session{Id: "sessions-gw", Source: "telegram",
		Peer: &sessionsv1.Peer{SessionKey: "telegram:sessions-gw", ChatId: "c9"}})
	routed := func() *sessionsv1.Session {
		t.Helper()
		list, err := st.Routed(ctx, "default", "", false)
		if err != nil {
			t.Fatal(err)
		}
		for _, session := range list {
			if session.GetId() == id {
				return session
			}
		}
		t.Fatalf("the gateway listing %v leaves out %s", list, id)
		return nil
	}
	if got := routed(); got.GetPeer().GetDisplayName() != "" || got.GetPeer().GetOrigin() != "" || got.GetUsage().GetInput() != 0 ||
		got.GetUsage().GetOutput() != 0 {
		t.Fatalf("a session with no chat facts and no usage is listed as %v", got)
	}
	parkUsage(t, st)
	queue(t, st, id, usageCall(sessions.BillingRoute{}, 5, 7, 1, 0))
	if got := routed(); got.GetUsage().GetInput() != 5 || got.GetUsage().GetOutput() != 7 {
		t.Fatalf("after a counted call the session is listed with %v, want 5 in and 7 out", got.GetUsage())
	}
	origin := `{"platform": "telegram", "chat_id": "c9"}`
	if err := st.Update(ctx, id, sessions.Change{Peer: &sessionsv1.Peer{DisplayName: "Ada", Origin: origin}}); err != nil {
		t.Fatal(err)
	}
	if got := routed().GetPeer(); got.GetDisplayName() != "Ada" || got.GetOrigin() != origin || got.GetChatId() != "c9" {
		t.Fatalf("after the chat facts were filled the session is listed with %v", got)
	}
}
