package sessions

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// beyondHorizon is a retirement time past the retry horizon: eight days before the test runs
func beyondHorizon() float64 {
	return now() - 8*24*3600
}

// retiredMarker stores the retirement marker of the id at the time, a sweep's when expires is set and a user's delete otherwise
func retiredMarker(t *testing.T, st *store, id string, at float64, expires bool) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, ?)`, id, at, boolInt(expires))
}

// firstGeneration walks the chain and fails the test when the walk fails
func firstGeneration(t *testing.T, st *store, chain authority.GenerationChain, pinned *authority.PinnedIdentity, start int) authority.GenerationPick {
	t.Helper()
	pick, err := st.FirstGeneration(t.Context(), chain, pinned, start)
	if err != nil {
		t.Fatalf("FirstGeneration(%v, %v, %d): %v", chain, pinned, start, err)
	}
	return pick
}

// retiredAs fails the test unless retiredIn and RetiredSession both answer want for the id
func retiredAs(t *testing.T, st *store, id string, want bool) {
	t.Helper()
	if got, err := retiredIn(t.Context(), readDB(t, st), id); err != nil || got != want {
		t.Fatalf("retiredIn(%q) = %v, %v, want %v", id, got, err, want)
	}
	if got, err := st.RetiredSession(t.Context(), id); err != nil || got != want {
		t.Fatalf("RetiredSession(%q) = %v, %v, want %v", id, got, err, want)
	}
}

// expiringAre fails the test unless ExpiringRetirements of the ids answers exactly want
func expiringAre(t *testing.T, st *store, ids []string, want ...string) {
	t.Helper()
	got, err := st.ExpiringRetirements(t.Context(), ids)
	if err != nil || got == nil || !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
		t.Fatalf("ExpiringRetirements(%v) = %v, %v, want %v", ids, got, err, want)
	}
}

// A user's delete fences its id for good: past the retry horizon the id is still retired, a create of it is refused as session_deleted,
// it is no sweep's marker, and a walk of a chain that starts at it moves on to the next generation, which a create may then use. A live id
// is refused as an existing session, a free id passes, and a walk without a chain or from below zero is refused
func TestDeletedIDIsNeverRecreatedAfterTheHorizon(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	live := authoritySession(t, st)
	var conflict *fault.Conflict
	if err := createConflict(ctx, readDB(t, st), live); !errors.As(err, &conflict) || conflict.Entity != "session" || conflict.ID != live ||
		!errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a create of a live id answered %v", err)
	}
	if err := createConflict(ctx, readDB(t, st), "fresh"); err != nil {
		t.Fatalf("a create of a free id answered %v", err)
	}
	retiredMarker(t, st, "gone", beyondHorizon(), false)
	retiredAs(t, st, "gone", true)
	err := createConflict(ctx, readDB(t, st), "gone")
	var retired *fault.Retired
	if !errors.As(err, &retired) || retired.Session != "gone" || !errors.Is(err, fault.ErrRetired) {
		t.Fatalf("a create of a deleted id answered %v", err)
	}
	refusedWith(t, err, fault.ReasonSessionDeleted, "a create of a deleted id")
	expiringAre(t, st, []string{"gone", "fresh"})
	expiringAre(t, st, nil)
	chain := authority.APIChain{Session: "gone"}
	next := authority.APIGeneration("gone", 1)
	if pick := firstGeneration(t, st, chain, nil, 0); pick.Number != 1 || pick.Session != next || pick.Row != nil {
		t.Fatalf("the walk past a deleted id picked %+v", pick)
	}
	if _, err := st.Create(ctx, &sessionsv1.Session{Id: next, Profile: "default", Source: authority.APISource, Title: "Chat"}); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, next)
	for _, start := range []int{0, 1} {
		pick := firstGeneration(t, st, chain, nil, start)
		if pick.Number != 1 || pick.Session != next || pick.Row == nil || pick.Row.Title != "Chat" || pick.Row.Source != authority.APISource ||
			!pick.Row.Archived {
			t.Fatalf("the walk from %d picked %+v with row %+v", start, pick, pick.Row)
		}
	}
	_, err = st.FirstGeneration(ctx, nil, nil, 0)
	refusedWith(t, err, fault.ReasonInvalidParams, "a walk without a chain")
	_, err = st.FirstGeneration(ctx, chain, nil, -1)
	refusedWith(t, err, fault.ReasonInvalidParams, "a walk from below zero")
}

// A sweep's marker fences its id within the retry horizon and ages out past it, before any reaper runs: the id is free again for a
// create and for a walk, and it is no longer an expiring retirement. A walk that binds its successor makes the markers it passed
// permanent, so they never age out, and refuses to bind when a passed generation lost its marker since the walk
func TestSweptFenceAgesOut(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	retiredMarker(t, st, "swept", now(), true)
	retiredMarker(t, st, "old", beyondHorizon(), true)
	retiredMarker(t, st, "deleted", beyondHorizon(), false)
	retiredAs(t, st, "swept", true)
	retiredAs(t, st, "old", false)
	expiringAre(t, st, []string{"swept", "old", "deleted", "none"}, "swept")
	var retired *fault.Retired
	if err := createConflict(ctx, readDB(t, st), "swept"); !errors.As(err, &retired) {
		t.Fatalf("a create of a freshly swept id answered %v", err)
	}
	if err := createConflict(ctx, readDB(t, st), "old"); err != nil {
		t.Fatalf("a create of an id whose sweep aged out answered %v", err)
	}
	if pick := firstGeneration(t, st, authority.APIChain{Session: "old"}, nil, 0); pick.Number != 0 || pick.Session != "old" {
		t.Fatalf("the walk over an aged out sweep picked %+v", pick)
	}

	keep := func(chain authority.GenerationChain, id string) bool {
		t.Helper()
		var kept bool
		if err := authorityWrite(t, st, func(tx *sql.Tx) error {
			var err error
			kept, err = keepPassedFences(ctx, tx, chain, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return kept
	}
	walked := authority.APIChain{Session: "walked"}
	retiredMarker(t, st, walked.ID(0), now(), true)
	retiredMarker(t, st, walked.ID(1), now(), true)
	if pick := firstGeneration(t, st, walked, nil, 0); pick.Number != 2 {
		t.Fatalf("the walk over two swept generations picked %+v", pick)
	}
	if !keep(walked, walked.ID(2)) {
		t.Fatal("the walk could not keep the fences it passed")
	}
	fencedExec(t, st, `UPDATE retired_sessions SET retired_at = ? WHERE session_id IN (?, ?)`, beyondHorizon(), walked.ID(0), walked.ID(1))
	for n := range 2 {
		retiredAs(t, st, walked.ID(n), true)
	}
	expiringAre(t, st, []string{walked.ID(0), walked.ID(1)})
	if !keep(walked, walked.ID(0)) {
		t.Fatal("binding the first generation passed a fence")
	}

	moved := authority.APIChain{Session: "moved"}
	retiredMarker(t, st, moved.ID(0), beyondHorizon(), true)
	if keep(moved, moved.ID(1)) {
		t.Fatal("a walk kept a generation whose sweep aged out")
	}
	if expires := fencedText(t, st, `SELECT expires FROM retired_sessions WHERE session_id = ?`, moved.ID(0)); expires != "1" {
		t.Fatalf("a refused bind made the aged out sweep permanent: expires %s", expires)
	}
	gap := authority.APIChain{Session: "gap"}
	retiredMarker(t, st, gap.ID(0), now(), true)
	if keep(gap, gap.ID(2)) {
		t.Fatal("a walk kept a chain with an unfenced generation before its successor")
	}
}

// An exact retry of an input to a deleted session stays on the generation it was admitted to while that generation holds its tombstone,
// and the retired copy answers it, while a new request and another request id move on to the next generation. The deleted id is never
// made again
func TestReplayFromATombstone(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "replay")
	chain := authority.APIChain{Session: "paid"}
	in := authority.Input{Epoch: epoch, Principal: "api:key", Session: chain.ID(0), Request: "req-1",
		Payload: map[string]any{"text": "charge card"}}
	_, digest, err := in.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	retiredMarker(t, st, chain.ID(0), beyondHorizon(), false)
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) VALUES ('kept', 3, 'req-1', 'api:key', ?, ?, 'queue', 'completed', ?, 1,
		'{"result":{"final_response":"done"}}', ?)`, chain.ID(0), digest, int64(epoch), beyondHorizon())
	pinned := &authority.PinnedIdentity{Principal: "api:key", Request: "req-1"}
	pick := firstGeneration(t, st, chain, pinned, 0)
	if pick.Number != 0 || pick.Session != chain.ID(0) || pick.Row != nil {
		t.Fatalf("the exact retry walked to %+v", pick)
	}
	replayed, err := st.retryRetired(ctx, in)
	if err != nil || replayed == nil || replayed.ID != "kept" || replayed.Outcome != authority.OutcomeCompleted ||
		replayed.Status != authority.AdmissionTerminal || replayed.Session != pick.Session {
		t.Fatalf("the retry on the picked generation answered %+v, %v", replayed, err)
	}
	for _, other := range []*authority.PinnedIdentity{nil, {Principal: "api:key", Request: "req-2"}, {Principal: "api:other", Request: "req-1"}} {
		if pick := firstGeneration(t, st, chain, other, 0); pick.Number != 1 || pick.Session != chain.ID(1) {
			t.Fatalf("a walk pinned to %+v picked %+v", other, pick)
		}
	}
	refusedWith(t, createConflict(ctx, readDB(t, st), chain.ID(0)), fault.ReasonSessionDeleted, "a create of the deleted id")
}

// A mutation receipt is found by its sender, session and request id alone, whatever change it answered, and an identity that is not an
// identity text is refused as invalid_params before the store is read
func TestHasMutationReceiptFindsTheIdentity(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	session := authoritySession(t, st)
	if found, err := st.HasMutationReceipt(ctx, "local:p", session, "r1"); err != nil || found {
		t.Fatalf("a receipt nobody wrote answered %v, %v", found, err)
	}
	key, err := authority.ReceiptKey("local:p", session, "r1")
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES (?, ?, '{"digest":"d","result":{}}', 1)`,
		key, session)
	if found, err := st.HasMutationReceipt(ctx, "local:p", session, "r1"); err != nil || !found {
		t.Fatalf("the stored receipt answered %v, %v", found, err)
	}
	for _, other := range [][2]string{{"local:p", "r2"}, {"local:q", "r1"}} {
		if found, err := st.HasMutationReceipt(ctx, authority.Principal(other[0]), session, other[1]); err != nil || found {
			t.Fatalf("the identity %v answered %v, %v", other, found, err)
		}
	}
	_, err = st.HasMutationReceipt(ctx, "", session, "r1")
	refusedWith(t, err, fault.ReasonInvalidParams, "an empty sender")
	_, err = st.HasMutationReceipt(ctx, "local:p", session, "")
	refusedWith(t, err, fault.ReasonInvalidParams, "an empty request id")
	_, err = st.HasMutationReceipt(ctx, "local:p", "", "r1")
	refusedWith(t, err, fault.ReasonInvalidParams, "an empty session id")
	_, err = st.HasMutationReceipt(ctx, "local:p", session, strings.Repeat("r", authority.IdentityMax+1))
	refusedWith(t, err, fault.ReasonInvalidParams, "a request id longer than an identity text")
}

// A delete that keeps pins is refused as session_pinned when any session its walk reaches is pinned, also a delegated session the named
// one does not show, and passes once no target is pinned. The footprint of the delete names the same targets, the named session first
func TestKeptPinsRefuseTheWholeWalk(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	parent := authoritySession(t, st)
	child, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Relation: sessions.RelationSubagent, ParentId: parent})
	if err != nil {
		t.Fatal(err)
	}
	targets, err := deleteTargets(ctx, readDB(t, st), parent, nil)
	if err != nil || !slices.Equal(targets, []string{parent, child.GetId()}) {
		t.Fatalf("the walk from the parent reached %v, %v", targets, err)
	}
	footprint, err := st.DeleteFootprint(ctx, parent, nil)
	if err != nil || !slices.Equal(footprint.Targets, targets) || !slices.Equal(footprint.Children, []string{child.GetId()}) {
		t.Fatalf("the footprint is %+v, %v", footprint, err)
	}
	if missing, err := st.DeleteFootprint(ctx, "missing", nil); err != nil || !slices.Equal(missing.Targets, []string{"missing"}) ||
		len(missing.Children) != 0 {
		t.Fatalf("the footprint of a missing session is %+v, %v", missing, err)
	}
	if err := requireUnpinned(ctx, readDB(t, st), targets); err != nil {
		t.Fatalf("a walk without a pin answered %v", err)
	}
	fencedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id = ?`, child.GetId())
	err = requireUnpinned(ctx, readDB(t, st), targets)
	refusedWith(t, err, fault.ReasonSessionPinned, "a pin on a delegated session of the walk")
	if refusal, _ := fault.Refused(err); refusal.Field != "session_id" {
		t.Fatalf("the pin refusal names field %q", refusal.Field)
	}
	if err := requireUnpinned(ctx, readDB(t, st), []string{parent}); err != nil {
		t.Fatalf("a walk that leaves the pinned session out answered %v", err)
	}
}

// A delete that keeps pins is refused as session_pinned, with its detail, when an earlier compression segment of the named session is
// pinned though the named session is not, because the walk from the tip reaches the segment; a walk with no pin passes (upstream
// test_keep_pinned_delete_refuses_when_any_walked_row_is_pinned)
func TestKeptPinsReachAnEarlierSegment(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	walkSession(t, st, "k-root", "", "", sessions.EndCompression)
	walkSession(t, st, "k-tip", "k-root", sessions.RelationContinuation, "")
	walkSession(t, st, "k-plain", "", "", "")
	fencedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id = 'k-root'`)
	targets, err := deleteTargets(ctx, readDB(t, st), "k-tip", nil)
	if err != nil || !slices.Equal(targets, []string{"k-tip", "k-root"}) {
		t.Fatalf("the walk from the tip reached %v, %v", targets, err)
	}
	err = requireUnpinned(ctx, readDB(t, st), targets)
	refusedWith(t, err, fault.ReasonSessionPinned, "a pin on an earlier segment of the walk")
	if refusal, _ := fault.Refused(err); refusal.Detail != "the delete would remove a pinned chat" {
		t.Fatalf("the pin refusal says %q", refusal.Detail)
	}
	plain, err := deleteTargets(ctx, readDB(t, st), "k-plain", nil)
	if err != nil || !slices.Equal(plain, []string{"k-plain"}) {
		t.Fatalf("the walk from a lone session reached %v, %v", plain, err)
	}
	if err := requireUnpinned(ctx, readDB(t, st), plain); err != nil {
		t.Fatalf("a walk without a pin answered %v", err)
	}
}
