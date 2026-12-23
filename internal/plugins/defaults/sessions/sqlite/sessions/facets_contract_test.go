package sessions

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Recent enforces directional lineage depth bounds, omitting chains exceeding the limit instead of truncating at intermediate nodes.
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
		t.Fatalf("bound 3 Recent = %v, want tip", fits)
	}
	cut, err := st.Recent(ctx, sessions.RecentAsk{Limit: 1, Candidates: 1, Lineage: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(cut) != 0 {
		t.Fatalf("bound 2 Recent = %v, want truncated chain omitted", cut)
	}
}

// Routed includes flushed token usage deltas and peer metadata (display_name, origin, chat_id) once populated.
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
		t.Fatalf("Routed %v missing %s", list, id)
		return nil
	}
	if got := routed(); got.GetPeer().GetDisplayName() != "" || got.GetPeer().GetOrigin() != "" || got.GetUsage().GetInput() != 0 ||
		got.GetUsage().GetOutput() != 0 {
		t.Fatalf("initial Routed entry = %v, want empty peer fields and zero usage", got)
	}
	parkUsage(t, st)
	queue(t, st, id, usageCall(sessions.BillingRoute{}, 5, 7, 1, 0))
	if got := routed(); got.GetUsage().GetInput() != 5 || got.GetUsage().GetOutput() != 7 {
		t.Fatalf("Routed usage after flush = %v, want 5 input and 7 output", got.GetUsage())
	}
	origin := `{"platform": "telegram", "chat_id": "c9"}`
	if err := st.Update(ctx, id, sessions.Change{Peer: &sessionsv1.Peer{DisplayName: "Ada", Origin: origin}}); err != nil {
		t.Fatal(err)
	}
	if got := routed().GetPeer(); got.GetDisplayName() != "Ada" || got.GetOrigin() != origin || got.GetChatId() != "c9" {
		t.Fatalf("Routed peer after update = %v", got)
	}
}
