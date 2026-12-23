package sessions

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestSpendLedgersAreKeptOutOfAutoArchivePruneAndUnscopedSearch(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()

	makeHidden := func(source, reason, text string) string {
		t.Helper()
		var msgs []*sessionsv1.Message
		if text != "" {
			msgs = append(msgs, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text})
		}
		made, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: source, Hidden: true}, msgs...)
		if err != nil {
			t.Fatal(err)
		}
		if reason != "" {
			if err := st.End(ctx, made.GetId(), reason); err != nil {
				t.Fatal(err)
			}
		}
		return made.GetId()
	}

	curatorID := makeHidden("curator", sessions.LedgerCurator, "uniqueledgerneedle curator")
	reviewID := makeHidden("memory", sessions.LedgerReview, "")
	plainHiddenID := makeHidden("curator", sessions.EndNewSession, "uniqueledgerneedle plain")

	oldStamp := float64(time.Now().Add(-60 * 24 * time.Hour).Unix())
	for _, id := range []string{curatorID, reviewID, plainHiddenID} {
		fencedExec(t, st, `UPDATE sessions SET started_at = ?, ended_at = ? WHERE id = ?`, oldStamp, oldStamp, id)
		fencedExec(t, st, `UPDATE messages SET timestamp = ? WHERE session_id = ?`, oldStamp, id)
	}

	// Auto-archive skips curator and review ledgers while archiving ordinary hidden sessions.
	if err := st.autoArchive(ctx, 24*time.Hour, 0); err != nil {
		t.Fatalf("autoArchive: %v", err)
	}
	for id, wantArchived := range map[string]bool{
		curatorID:     false,
		reviewID:      false,
		plainHiddenID: true,
	} {
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if got.GetArchived() != wantArchived {
			t.Errorf("after autoArchive, session %s archived=%v, want %v", id, got.GetArchived(), wantArchived)
		}
	}

	// Unscoped search excludes hidden sessions; scoped search targeting a hidden session finds it.
	unscoped, err := st.Search(ctx, &sessionsv1.SearchRequest{Query: "uniqueledgerneedle", Profile: "default"})
	if err != nil {
		t.Fatalf("unscoped Search: %v", err)
	}
	if len(unscoped) != 0 {
		t.Fatalf("unscoped Search returned %d hits in hidden sessions, want 0", len(unscoped))
	}
	scoped, err := st.Search(ctx, &sessionsv1.SearchRequest{
		Query:    "uniqueledgerneedle",
		Profile:  "default",
		Sessions: &sessionsv1.SessionScope{Ids: []string{curatorID}},
	})
	if err != nil {
		t.Fatalf("scoped Search: %v", err)
	}
	if len(scoped) != 1 || scoped[0].GetSessionId() != curatorID {
		t.Fatalf("scoped Search = %v, want 1 hit for %s", scoped, curatorID)
	}

	// Bare with EndReason, StartedAfter, and IncludeEmpty returns today's ledger and skips old ones.
	todayNow := time.Now().Local()
	midnight := time.Date(todayNow.Year(), todayNow.Month(), todayNow.Day(), 0, 0, 0, 0, todayNow.Location())
	todayLedger, err := sessions.Ledger(ctx, st, "default", "curator", "Curator spend", sessions.LedgerCurator, todayNow)
	if err != nil {
		t.Fatalf("sessions.Ledger: %v", err)
	}
	listed, _, err := st.Bare(ctx, &sessionsv1.Filter{
		Profile:       "default",
		Source:        "curator",
		EndReason:     sessions.LedgerCurator,
		IncludeHidden: true,
		IncludeEmpty:  true,
		StartedAfter:  timestamppb.New(midnight.Add(-time.Nanosecond)),
	})
	if err != nil {
		t.Fatalf("Bare: %v", err)
	}
	if len(listed) != 1 || listed[0].GetId() != todayLedger {
		t.Fatalf("Bare for today's ledger = %v, want [%s]", listed, todayLedger)
	}

	// Age-filtered Prune deletes the ordinary hidden session and leaves both ledgers intact.
	cutoff := timestamppb.New(time.Now().Add(-30 * 24 * time.Hour))
	pruned, err := st.Prune(ctx, &sessionsv1.PruneRequest{
		Filter: &sessionsv1.Filter{
			Profile:         "default",
			IncludeHidden:   true,
			IncludeEmpty:    true,
			IncludeArchived: true,
			ActiveBefore:    cutoff,
		},
	})
	if err != nil {
		t.Fatalf("age-filtered Prune: %v", err)
	}
	if !slices.Contains(pruned.GetDeletedIds(), plainHiddenID) {
		t.Fatalf("age-filtered Prune deleted %v, want %s included", pruned.GetDeletedIds(), plainHiddenID)
	}
	for _, keptID := range []string{curatorID, reviewID} {
		if _, err := st.Get(ctx, keptID); err != nil {
			t.Fatalf("age-filtered Prune unexpectedly deleted ledger %s: %v", keptID, err)
		}
	}

	// Prune deletes ledgers when explicitly named by ID or by EndReason.
	byID, err := st.Prune(ctx, &sessionsv1.PruneRequest{
		Filter: &sessionsv1.Filter{
			Profile:       "default",
			Ids:           []string{curatorID},
			IncludeHidden: true,
			IncludeEmpty:  true,
		},
	})
	if err != nil || !slices.Contains(byID.GetDeletedIds(), curatorID) {
		t.Fatalf("Prune by ID = (%v, %v), want %s deleted", byID, err, curatorID)
	}
	byReason, err := st.Prune(ctx, &sessionsv1.PruneRequest{
		Filter: &sessionsv1.Filter{
			Profile:       "default",
			EndReason:     sessions.LedgerReview,
			IncludeHidden: true,
			IncludeEmpty:  true,
		},
	})
	if err != nil || !slices.Contains(byReason.GetDeletedIds(), reviewID) {
		t.Fatalf("Prune by EndReason = (%v, %v), want %s deleted", byReason, err, reviewID)
	}
}
