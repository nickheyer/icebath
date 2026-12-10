package sessions

import "testing"

// owningIs fails unless session owner matches want (empty means unowned).
func owningIs(t *testing.T, st *store, session, want, what string) {
	t.Helper()
	if owner := fencedText(t, st, `SELECT owner FROM sessions WHERE id = ?`, session); owner != want {
		t.Fatalf("%s is owned by %q, want %q", what, owner, want)
	}
}

// Reclaiming a dead owner's session atomically marks started inputs unknown, preserves queued inputs, releases other sessions
// on the dead epoch, rejects late writes with stale_epoch, and assigns ownership to this process.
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
			t.Fatalf("the %s input status = %s after Own, want %s", id, status, want)
		}
	}
	owningIs(t, second, taken, second.self(), "the session taken")
	owningIs(t, second, other, "", "the ended owner's other session")
	staleEpoch(t, fenceIn(t, first, dead), "the ended owner's late write")
}

// A dead owner that never started an epoch releases only the reclaimed session. Sibling sessions retain their owner until written.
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
	owningIs(t, second, other, gone, "the other session for the owner without an epoch")
	if err := second.Own(ctx, other); err != nil {
		t.Fatalf("Own() on sibling session: %v", err)
	}
	owningIs(t, second, other, second.self(), "the other session once taken")
}
