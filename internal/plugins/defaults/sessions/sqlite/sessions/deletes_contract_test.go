package sessions

import (
	"errors"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify Delete cascades to descendant subagents and leaves branches unparented, while missing IDs return ErrNotFound.
func TestSessionsContractDeleteTakesSubagentsAndLeavesBranches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent := storedSession(t, st, &sessionsv1.Session{Id: "sessions-del-par"})
	sub := storedSession(t, st, &sessionsv1.Session{Id: "sessions-del-sub", ParentId: parent, Relation: sessions.RelationSubagent,
		Source: sessions.SourceSubagent})
	deeper := storedSession(t, st, &sessionsv1.Session{Id: "sessions-del-sub2", ParentId: sub, Relation: sessions.RelationSubagent,
		Source: sessions.SourceSubagent})
	branch := storedSession(t, st, &sessionsv1.Session{Id: "sessions-del-branch", ParentId: parent, Relation: sessions.RelationBranch})
	want := []string{parent, sub, deeper}
	if got, err := st.Targets(ctx, parent); err != nil || !slices.Equal(got, want) {
		t.Fatalf("Targets = %v, %v, want %v", got, err, want)
	}
	if removed, err := st.Delete(ctx, parent); err != nil || !slices.Equal(removed, want) {
		t.Fatalf("Delete removed %v, %v, want %v", removed, err, want)
	}
	for _, id := range want {
		if _, err := st.Get(ctx, id); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("%s Get = %v after Delete, want ErrNotFound", id, err)
		}
	}
	got, err := st.Get(ctx, branch)
	if err != nil || got.GetParentId() != "" {
		t.Fatalf("branch = %v, %v after Delete, want unparented", got, err)
	}
	if removed, err := st.Delete(ctx, "sessions-del-missing"); !errors.Is(err, sessions.ErrNotFound) || len(removed) != 0 {
		t.Fatalf("Delete(missing) = %v, %v, want ErrNotFound", removed, err)
	}
	if targets, err := st.Targets(ctx, "sessions-del-missing"); err != nil || len(targets) != 0 {
		t.Fatalf("Targets(missing) = %v, %v", targets, err)
	}
}

// Verify Prune by IDs deletes idle targets and their subagents while skipping busy sessions and unknown IDs.
func TestSessionsContractDeletesByIDSkipWhatIsBusy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	made := func(id, parent string) string {
		t.Helper()
		record := &sessionsv1.Session{Id: id, Title: id}
		if parent != "" {
			record.ParentId, record.Relation, record.Source = parent, sessions.RelationSubagent, sessions.SourceSubagent
		}
		return storedSession(t, st, record)
	}
	innocent := made("sessions-batch-ok", "")
	busy := made("sessions-batch-busy", "")
	held := made("sessions-batch-held", "")
	heldSub := made("sessions-batch-held-sub", held)
	free := made("sessions-batch-free", "")
	freeSub := made("sessions-batch-free-sub", free)
	ledgerInsert(t, st, "sessions-batch-input", busy, "[]", "queued", "", 1, nil)
	ledgerInsert(t, st, "sessions-batch-sub-input", heldSub, "[]", "queued", "", 1, nil)
	out, err := st.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Ids: []string{innocent, busy, held, free,
		"sessions-batch-missing"}}})
	if err != nil {
		t.Fatal(err)
	}
	if answered := slices.Sorted(slices.Values(answeredIDs(out))); !slices.Equal(answered, []string{free, innocent}) || out.GetDeleted() != 3 {
		t.Fatalf("Prune answered %v (%d deleted), want [%s %s] (3 deleted)", answered, out.GetDeleted(), free, innocent)
	}
	if skipped := out.GetSkipped(); !slices.Equal(skipped, []string{busy, held}) {
		t.Fatalf("Prune skipped %v, want [%s %s]", skipped, busy, held)
	}
	for _, id := range []string{innocent, free, freeSub} {
		if _, err := st.Get(ctx, id); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("%s Get = %v after Prune, want ErrNotFound", id, err)
		}
		if got := retiredExpires(t, st, id); got != "0" {
			t.Fatalf("%s retirement expires = %q, want 0", id, got)
		}
	}
	stillThere(t, st, "busy sessions after Prune", busy, held, heldSub)
}
