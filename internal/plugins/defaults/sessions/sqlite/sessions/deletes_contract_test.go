package sessions

import (
	"errors"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A delete takes the session with its subagent sessions at every depth and returns each removed id, the session first, while a branch made
// from it stays as a session without a parent; a delete of an id the store does not have is not found and its targets are empty (upstream
// test_delete_cascades_delegate_children_only, test_delete_cascades_recursive_delegate_chain,
// test_delete_missing_removes_nothing_and_targets_empty)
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
			t.Fatalf("%s reads %v after the delete, want it gone", id, err)
		}
	}
	got, err := st.Get(ctx, branch)
	if err != nil || got.GetParentId() != "" {
		t.Fatalf("the branch reads %v, %v after the delete, want it kept without a parent", got, err)
	}
	if removed, err := st.Delete(ctx, "sessions-del-missing"); !errors.Is(err, sessions.ErrNotFound) || len(removed) != 0 {
		t.Fatalf("a delete of an id the store does not have removed %v, %v, want not found", removed, err)
	}
	if targets, err := st.Targets(ctx, "sessions-del-missing"); err != nil || len(targets) != 0 {
		t.Fatalf("the targets of an id the store does not have are %v, %v", targets, err)
	}
}

// A delete of listed sessions by id takes each one through the user's delete: an unknown id is passed over, a session with live work and a
// session whose subagent session has live work are reported as skipped and kept whole, and the others go with their subagent sessions, each
// id retired for good. Upstream refuses the whole batch at one busy target; Icebath deletes what is free and names what it left
// (upstream test_delete_many_skips_unknown_ids, test_delete_many_refuses_batch_on_busy_delegate_descendant,
// test_delete_many_cascades_and_retires_delegate_descendants, test_delete_many_refuses_whole_batch_on_one_busy_target)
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
		t.Fatalf("the delete by id answered %v with %d deleted, want %s and %s with 3 deleted", answered, out.GetDeleted(), free, innocent)
	}
	if skipped := out.GetSkipped(); !slices.Equal(skipped, []string{busy, held}) {
		t.Fatalf("the delete by id skipped %v, want %s and %s", skipped, busy, held)
	}
	for _, id := range []string{innocent, free, freeSub} {
		if _, err := st.Get(ctx, id); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("%s reads %v after the delete, want it gone", id, err)
		}
		if got := retiredExpires(t, st, id); got != "0" {
			t.Fatalf("%s carries the marker %q, want a user's delete", id, got)
		}
	}
	stillThere(t, st, "the busy sessions of a delete by id", busy, held, heldSub)
}
