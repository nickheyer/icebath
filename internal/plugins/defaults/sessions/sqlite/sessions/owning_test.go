package sessions

import "testing"

// owningIs fails the test unless the owner column of the session reads want, where an empty want means no owner
func owningIs(t *testing.T, st *store, session, want, what string) {
	t.Helper()
	if owner := fencedText(t, st, `SELECT owner FROM sessions WHERE id = ?`, session); owner != want {
		t.Fatalf("%s is owned by %q, want %q", what, owner, want)
	}
}

// Own of a session whose owner ended releases what that owner left, inside the same write: the input its turn had started becomes
// unknown, its queued input waits in the ledger for whoever runs the session next, its other sessions are released with its epoch, a late
// write with that epoch is stale_epoch, and the session belongs to the process that took it
func TestOwnSettlesWhatADeadOwnerLeft(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	first, firstSelf := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	dead := begunEpoch(t, first, "first")
	taken, other := authoritySession(t, first), authoritySession(t, first)
	for _, id := range []string{taken, other} {
		if err := first.Own(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	ledgerInsert(t, first, "started", taken, "[]", "started", "", int64(dead), 1)
	ledgerInsert(t, first, "queued", taken, "[]", "queued", "", nil, nil)
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Own(ctx, taken); err != nil {
		t.Fatalf("Own() after the owner ended: %v", err)
	}
	for id, want := range map[string]string{"started": "unknown", "queued": "queued"} {
		if status := fencedText(t, second, `SELECT status FROM admissions WHERE admission_id = ?`, id); status != want {
			t.Fatalf("the %s input of the owner that ended is %s after Own, want %s", id, status, want)
		}
	}
	owningIs(t, second, taken, second.self(), "the session taken")
	owningIs(t, second, other, "", "the other session of the owner that ended")
	staleEpoch(t, fenceIn(t, first, dead), "the late write of the owner that ended")
}

// A dead owner that never began an epoch left no turn to settle, so Own releases only the session it takes, and each other session of that
// owner keeps its key until a write to it meets the dead owner
func TestOwnReleasesOnlyTheSessionOfAnOwnerWithoutAnEpoch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	first, firstSelf := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	taken, other := authoritySession(t, first), authoritySession(t, first)
	for _, id := range []string{taken, other} {
		if err := first.Own(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	gone := first.self()
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Own(ctx, taken); err != nil {
		t.Fatalf("Own() after the owner ended: %v", err)
	}
	owningIs(t, second, taken, second.self(), "the session taken")
	owningIs(t, second, other, gone, "the other session of the owner without an epoch")
	if err := second.Own(ctx, other); err != nil {
		t.Fatalf("Own() of the other session: %v", err)
	}
	owningIs(t, second, other, second.self(), "the other session once taken")
}
