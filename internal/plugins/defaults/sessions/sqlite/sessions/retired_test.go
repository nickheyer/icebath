package sessions

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// beyondHorizon returns a retirement timestamp past the retry horizon (eight days ago).
func beyondHorizon() float64 {
	return now() - 8*24*3600
}

// retiredMarker inserts a retirement marker for id at the given timestamp.
func retiredMarker(t *testing.T, st *store, id string, at float64, expires bool) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, ?)`, id, at, boolInt(expires))
}

// firstGeneration calls FirstGeneration and fails the test on error.
func firstGeneration(t *testing.T, st *store, chain authority.GenerationChain, pinned *authority.PinnedIdentity, start int) authority.GenerationPick {
	t.Helper()
	pick, err := st.FirstGeneration(t.Context(), chain, pinned, start)
	if err != nil {
		t.Fatalf("FirstGeneration(%v, %v, %d): %v", chain, pinned, start, err)
	}
	return pick
}

// retiredAs asserts that both retiredIn and RetiredSession return want for id.
func retiredAs(t *testing.T, st *store, id string, want bool) {
	t.Helper()
	if got, err := retiredIn(t.Context(), readDB(t, st), id); err != nil || got != want {
		t.Fatalf("retiredIn(%q) = %v, %v, want %v", id, got, err, want)
	}
	if got, err := st.RetiredSession(t.Context(), id); err != nil || got != want {
		t.Fatalf("RetiredSession(%q) = %v, %v, want %v", id, got, err, want)
	}
}

// expiringAre asserts that ExpiringRetirements returns exactly want for ids.
func expiringAre(t *testing.T, st *store, ids []string, want ...string) {
	t.Helper()
	got, err := st.ExpiringRetirements(t.Context(), ids)
	if err != nil || got == nil || !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
		t.Fatalf("ExpiringRetirements(%v) = %v, %v, want %v", ids, got, err, want)
	}
}

// User deletes permanently fence session IDs past the retry horizon, blocking
// recreation and advancing chain walks to the next generation.
func TestDeletedIDIsNeverRecreatedAfterTheHorizon(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	live := authoritySession(t, st)
	var conflict *fault.Conflict
	if err := createConflict(ctx, readDB(t, st), live); !errors.As(err, &conflict) || conflict.Entity != "session" || conflict.ID != live ||
		!errors.Is(err, fault.ErrConflict) {
		t.Fatalf("createConflict(%q) for live session = %v", live, err)
	}
	if err := createConflict(ctx, readDB(t, st), "fresh"); err != nil {
		t.Fatalf("createConflict(fresh) = %v", err)
	}
	retiredMarker(t, st, "gone", beyondHorizon(), false)
	retiredAs(t, st, "gone", true)
	err := createConflict(ctx, readDB(t, st), "gone")
	var retired *fault.Retired
	if !errors.As(err, &retired) || retired.Session != "gone" || !errors.Is(err, fault.ErrRetired) {
		t.Fatalf("createConflict(gone) = %v", err)
	}
	refusedWith(t, err, fault.ReasonSessionDeleted, "create deleted ID")
	expiringAre(t, st, []string{"gone", "fresh"})
	expiringAre(t, st, nil)
	chain := authority.APIChain{Session: "gone"}
	next := authority.APIGeneration("gone", 1)
	if pick := firstGeneration(t, st, chain, nil, 0); pick.Number != 1 || pick.Session != next || pick.Row != nil {
		t.Fatalf("FirstGeneration past deleted ID = %+v", pick)
	}
	if _, err := st.Create(ctx, &sessionsv1.Session{Id: next, Profile: "default", Source: authority.APISource, Title: "Chat"}); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, next)
	for _, start := range []int{0, 1} {
		pick := firstGeneration(t, st, chain, nil, start)
		if pick.Number != 1 || pick.Session != next || pick.Row == nil || pick.Row.Title != "Chat" || pick.Row.Source != authority.APISource ||
			!pick.Row.Archived {
			t.Fatalf("FirstGeneration(start=%d) = %+v (row %+v)", start, pick, pick.Row)
		}
	}
	_, err = st.FirstGeneration(ctx, nil, nil, 0)
	refusedWith(t, err, fault.ReasonInvalidParams, "missing chain")
	_, err = st.FirstGeneration(ctx, chain, nil, -1)
	refusedWith(t, err, fault.ReasonInvalidParams, "negative start")
}

// Sweep markers expire past the retry horizon unless promoted to permanent when binding a successor generation.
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
		t.Fatalf("createConflict(swept) = %v", err)
	}
	if err := createConflict(ctx, readDB(t, st), "old"); err != nil {
		t.Fatalf("createConflict(old) = %v", err)
	}
	if pick := firstGeneration(t, st, authority.APIChain{Session: "old"}, nil, 0); pick.Number != 0 || pick.Session != "old" {
		t.Fatalf("FirstGeneration(old) = %+v", pick)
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
		t.Fatalf("FirstGeneration past two swept generations = %+v", pick)
	}
	if !keep(walked, walked.ID(2)) {
		t.Fatal("keepPassedFences failed to lock skipped fences")
	}
	fencedExec(t, st, `UPDATE retired_sessions SET retired_at = ? WHERE session_id IN (?, ?)`, beyondHorizon(), walked.ID(0), walked.ID(1))
	for n := range 2 {
		retiredAs(t, st, walked.ID(n), true)
	}
	expiringAre(t, st, []string{walked.ID(0), walked.ID(1)})
	if !keep(walked, walked.ID(0)) {
		t.Fatal("keepPassedFences(0) unexpectedly returned false")
	}

	moved := authority.APIChain{Session: "moved"}
	retiredMarker(t, st, moved.ID(0), beyondHorizon(), true)
	if keep(moved, moved.ID(1)) {
		t.Fatal("keepPassedFences succeeded on expired sweep marker")
	}
	if expires := fencedText(t, st, `SELECT expires FROM retired_sessions WHERE session_id = ?`, moved.ID(0)); expires != "1" {
		t.Fatalf("rejected bind modified expired sweep marker: expires=%s", expires)
	}
	gap := authority.APIChain{Session: "gap"}
	retiredMarker(t, st, gap.ID(0), now(), true)
	if keep(gap, gap.ID(2)) {
		t.Fatal("keepPassedFences succeeded with an unfenced intermediate generation")
	}
}

// Exact retries for a deleted session stay on the admitted generation while its
// tombstone exists, while new requests advance to the next generation.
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
		t.Fatalf("FirstGeneration for exact retry = %+v", pick)
	}
	replayed, err := st.retryRetired(ctx, in)
	if err != nil || replayed == nil || replayed.ID != "kept" || replayed.Outcome != authority.OutcomeCompleted ||
		replayed.Status != authority.AdmissionTerminal || replayed.Session != pick.Session {
		t.Fatalf("retryRetired = %+v, %v", replayed, err)
	}
	for _, other := range []*authority.PinnedIdentity{nil, {Principal: "api:key", Request: "req-2"}, {Principal: "api:other", Request: "req-1"}} {
		if pick := firstGeneration(t, st, chain, other, 0); pick.Number != 1 || pick.Session != chain.ID(1) {
			t.Fatalf("FirstGeneration(pinned=%+v) = %+v", other, pick)
		}
	}
	refusedWith(t, createConflict(ctx, readDB(t, st), chain.ID(0)), fault.ReasonSessionDeleted, "create deleted ID")
}

// HasMutationReceipt looks up receipts by principal, session, and request ID,
// rejecting invalid identity inputs with invalid_params.
func TestHasMutationReceiptFindsTheIdentity(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	session := authoritySession(t, st)
	if found, err := st.HasMutationReceipt(ctx, "local:p", session, "r1"); err != nil || found {
		t.Fatalf("HasMutationReceipt for absent receipt = %v, %v", found, err)
	}
	key, err := authority.ReceiptKey("local:p", session, "r1")
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES (?, ?, '{"digest":"d","result":{}}', 1)`,
		key, session)
	if found, err := st.HasMutationReceipt(ctx, "local:p", session, "r1"); err != nil || !found {
		t.Fatalf("HasMutationReceipt for stored receipt = %v, %v", found, err)
	}
	for _, other := range [][2]string{{"local:p", "r2"}, {"local:q", "r1"}} {
		if found, err := st.HasMutationReceipt(ctx, authority.Principal(other[0]), session, other[1]); err != nil || found {
			t.Fatalf("HasMutationReceipt(%v) = %v, %v", other, found, err)
		}
	}
	_, err = st.HasMutationReceipt(ctx, "", session, "r1")
	refusedWith(t, err, fault.ReasonInvalidParams, "empty principal")
	_, err = st.HasMutationReceipt(ctx, "local:p", session, "")
	refusedWith(t, err, fault.ReasonInvalidParams, "empty request ID")
	_, err = st.HasMutationReceipt(ctx, "local:p", "", "r1")
	refusedWith(t, err, fault.ReasonInvalidParams, "empty session ID")
	_, err = st.HasMutationReceipt(ctx, "local:p", session, strings.Repeat("r", authority.IdentityMax+1))
	refusedWith(t, err, fault.ReasonInvalidParams, "oversized request ID")
}

// Deleting with pin protection rejects the operation with session_pinned if any reachable session is pinned.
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
		t.Fatalf("deleteTargets(parent) = %v, %v", targets, err)
	}
	footprint, err := st.DeleteFootprint(ctx, parent, nil)
	if err != nil || !slices.Equal(footprint.Targets, targets) || !slices.Equal(footprint.Children, []string{child.GetId()}) {
		t.Fatalf("DeleteFootprint(parent) = %+v, %v", footprint, err)
	}
	if missing, err := st.DeleteFootprint(ctx, "missing", nil); err != nil || !slices.Equal(missing.Targets, []string{"missing"}) ||
		len(missing.Children) != 0 {
		t.Fatalf("DeleteFootprint(missing) = %+v, %v", missing, err)
	}
	if err := requireUnpinned(ctx, readDB(t, st), targets); err != nil {
		t.Fatalf("requireUnpinned(unpinned) = %v", err)
	}
	fencedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id = ?`, child.GetId())
	err = requireUnpinned(ctx, readDB(t, st), targets)
	refusedWith(t, err, fault.ReasonSessionPinned, "pinned delegated child")
	if refusal, _ := fault.Refused(err); refusal.Field != "session_id" {
		t.Fatalf("pin refusal field = %q, want session_id", refusal.Field)
	}
	if err := requireUnpinned(ctx, readDB(t, st), []string{parent}); err != nil {
		t.Fatalf("requireUnpinned excluding child = %v", err)
	}
}

// Deleting with pin protection rejects with session_pinned when an earlier compression segment is pinned.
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
		t.Fatalf("deleteTargets(k-tip) = %v, %v", targets, err)
	}
	err = requireUnpinned(ctx, readDB(t, st), targets)
	refusedWith(t, err, fault.ReasonSessionPinned, "pinned earlier segment")
	if refusal, _ := fault.Refused(err); refusal.Detail != "cannot delete a pinned session" {
		t.Fatalf("pin refusal detail = %q", refusal.Detail)
	}
	plain, err := deleteTargets(ctx, readDB(t, st), "k-plain", nil)
	if err != nil || !slices.Equal(plain, []string{"k-plain"}) {
		t.Fatalf("deleteTargets(k-plain) = %v, %v", plain, err)
	}
	if err := requireUnpinned(ctx, readDB(t, st), plain); err != nil {
		t.Fatalf("requireUnpinned(k-plain) = %v", err)
	}
}
