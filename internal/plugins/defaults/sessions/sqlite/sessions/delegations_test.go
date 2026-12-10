package sessions

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// delegProfile is the profile the ledger cases write to, the one openTestStore makes
const delegProfile = "default"

// delegUnit returns the dispatch of a unit with the id, dispatched an hour ago, with the route keys and the task every case reads back
func delegUnit(id, owner string) authority.DelegationDispatch {
	return authority.DelegationDispatch{ID: id, SessionKey: "route-1", UISession: "ui-1", Parent: "parent-1", OriginSession: "origin-1",
		Dispatched: time.Now().Add(-time.Hour), Owner: owner, Task: map[string]any{"goal": "g"}}
}

// delegDispatch records the dispatch in the profile and fails the test when it fails
func delegDispatch(t *testing.T, st *store, profile string, dispatch authority.DelegationDispatch) {
	t.Helper()
	if err := (coordination{st}).DispatchDelegation(t.Context(), profile, dispatch); err != nil {
		t.Fatalf("DispatchDelegation(%s): %v", dispatch.ID, err)
	}
}

// delegComplete records the completion of the unit with the state at the time given, with the event and the result of a worker, and fails
// the test when it fails
func delegComplete(t *testing.T, st *store, profile, id string, state authority.DelegationState, at time.Time) {
	t.Helper()
	err := (coordination{st}).CompleteDelegation(t.Context(), profile, authority.DelegationCompletion{ID: id, State: state, Completed: at,
		Event: map[string]any{"delegation_id": id, "status": string(state)}, Result: map[string]any{"status": string(state)}})
	if err != nil {
		t.Fatalf("CompleteDelegation(%s): %v", id, err)
	}
}

// delegRow returns the row of the unit in the profile, nil when the profile has none, and fails the test when the read fails
func delegRow(t *testing.T, st *store, profile, id string) *authority.Delegation {
	t.Helper()
	row, err := (coordination{st}).Delegation(t.Context(), profile, id)
	if err != nil {
		t.Fatalf("Delegation(%s): %v", id, err)
	}
	return row
}

// delegIDs returns the ids of the completions in their order
func delegIDs(completions []authority.PendingCompletion) []string {
	out := []string{}
	for _, completion := range completions {
		out = append(out, completion.ID)
	}
	return out
}

// delegRowIDs returns the ids of the rows in their order
func delegRowIDs(rows []authority.Delegation) []string {
	out := []string{}
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

// delegRecent reports whether the stored time is the time of a write this test just made: set, within the last minute and not ahead of
// the clock
func delegRecent(at time.Time) bool {
	return !at.IsZero() && time.Since(at) < time.Minute && !at.After(time.Now().Add(time.Millisecond))
}

// delegRefused fails the test unless err is the invalid_params refusal for field
func delegRefused(t *testing.T, err error, field, what string) {
	t.Helper()
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != field {
		t.Fatalf("%s: got %v, want invalid_params for %s", what, err, field)
	}
}

// delegJSON fails the test unless the value equals the JSON text want, compared the way Python compares two decoded values
func delegJSON(t *testing.T, got any, want, what string) {
	t.Helper()
	expected, err := jsonx.DecodeLoose([]byte(want))
	if err != nil {
		t.Fatalf("%s: the expected value %s is not JSON: %v", what, want, err)
	}
	if !jsonx.Equal(got, expected) {
		encoded, _ := jsonx.Encode(got)
		t.Fatalf("%s: got %s, want %s", what, encoded, want)
	}
}

// A dispatch records a running row with every route key, its owner, its task and an empty record, stamped now; a reused id replaces the
// row and starts over with a moved updated time; a zero dispatch time is the clock of the store; a delete takes the row whatever its
// state; and every refusal comes before the write
func TestDelegationDispatchRecordsARunningRowAndReplacesAReusedID(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	self := st.self()
	before := time.Now()
	delegDispatch(t, st, delegProfile, delegUnit("d-1", self))
	row := delegRow(t, st, delegProfile, "d-1")
	if row == nil || row.State != authority.DelegationRunning || row.Delivery != authority.DeliveryPending || row.Attempts != 0 ||
		row.SessionKey != "route-1" || row.UISession != "ui-1" || row.Parent != "parent-1" || row.OriginSession != "origin-1" ||
		row.Owner != self || row.Execution != "" || row.Claim != "" || !row.Completed.IsZero() || !row.Delivered.IsZero() ||
		!row.Claimed.IsZero() || row.Event != nil || row.Result != nil || row.Record.Len() != 0 || row.Profile != delegProfile {
		t.Fatalf("the dispatched row is %+v", row)
	}
	delegJSON(t, row.Task, `{"goal": "g"}`, "the dispatched task")
	if row.Updated.Before(before.Add(-time.Millisecond)) || row.Updated.After(time.Now().Add(time.Millisecond)) {
		t.Fatalf("the dispatch stamped %s, not the time of the write", row.Updated)
	}
	inflight, err := coord.InflightDelegations(ctx, delegProfile)
	if err != nil || !slices.Equal(delegRowIDs(inflight), []string{"d-1"}) || !inflight[0].Updated.Equal(row.Updated) {
		t.Fatalf("InflightDelegations = %v, %v", delegRowIDs(inflight), err)
	}
	delegComplete(t, st, delegProfile, "d-1", authority.DelegationCompleted, time.Now())
	again := delegUnit("d-1", "")
	again.Task, again.Record = map[string]any{"goal": "again"}, jsonx.NewObject("title", "second")
	delegDispatch(t, st, delegProfile, again)
	replaced := delegRow(t, st, delegProfile, "d-1")
	if replaced.State != authority.DelegationRunning || !replaced.Completed.IsZero() || replaced.Event != nil || replaced.Result != nil ||
		replaced.Owner != "" || !replaced.Updated.After(row.Updated) {
		t.Fatalf("the reused id left %+v", replaced)
	}
	delegJSON(t, replaced.Task, `{"goal": "again"}`, "the replaced task")
	delegJSON(t, replaced.Record, `{"title": "second"}`, "the replaced record")
	stamped := delegUnit("d-2", self)
	stamped.Dispatched = time.Time{}
	delegDispatch(t, st, delegProfile, stamped)
	if at := delegRow(t, st, delegProfile, "d-2").Dispatched; !delegRecent(at) || at.Before(before.Add(-time.Millisecond)) {
		t.Fatalf("a zero dispatch time stored %s", at)
	}
	if delegRow(t, st, delegProfile, "missing") != nil {
		t.Fatal("a unit that was never dispatched has a row")
	}
	if err := coord.DeleteDelegation(ctx, delegProfile, "d-2"); err != nil || delegRow(t, st, delegProfile, "d-2") != nil {
		t.Fatalf("DeleteDelegation left the row: %v", err)
	}
	if err := coord.DeleteDelegation(ctx, delegProfile, "d-2"); err != nil {
		t.Fatalf("a second delete failed: %v", err)
	}
	delegRefused(t, coord.DispatchDelegation(ctx, "", delegUnit("d-3", self)), "profile", "a dispatch without a profile")
	delegRefused(t, coord.DispatchDelegation(ctx, delegProfile, delegUnit("", self)), "delegation_id", "a dispatch without an id")
	delegRefused(t, coord.DispatchDelegation(ctx, delegProfile, delegUnit(strings.Repeat("x", authority.IdentityMax+1), self)),
		"delegation_id", "a dispatch with an id past the identity limit")
	nan := delegUnit("d-3", self)
	nan.Task = map[string]any{"goal": math.NaN()}
	delegRefused(t, coord.DispatchDelegation(ctx, delegProfile, nan), "task", "a dispatch with a task that has no JSON form")
	nan = delegUnit("d-3", self)
	nan.Record = jsonx.NewObject("cost", math.Inf(1))
	delegRefused(t, coord.DispatchDelegation(ctx, delegProfile, nan), "record", "a dispatch with a record that has no JSON form")
	if delegRow(t, st, delegProfile, "d-3") != nil {
		t.Fatal("a refused dispatch wrote its row")
	}
}

// A delegation id names one row across every profile: a dispatch of an id another profile holds is admission_conflict with nothing
// written, and every verb of a profile sees only its own rows, as if each profile had a store of its own. A rename moves the rows of the
// profile, and the clear of a removed profile deletes them and no other
func TestDelegationIDsAreOneRowAcrossProfiles(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-shared", st.self()))
	err := coord.DispatchDelegation(ctx, "other", delegUnit("d-shared", st.self()))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "delegation_id" {
		t.Fatalf("a dispatch of another profile's id = %v, want admission_conflict for delegation_id", err)
	}
	if rows, err := coord.Delegations(ctx, "other"); err != nil || len(rows) != 0 || delegRow(t, st, "other", "d-shared") != nil {
		t.Fatalf("the other profile reads %v, %v", delegRowIDs(rows), err)
	}
	delegComplete(t, st, delegProfile, "d-shared", authority.DelegationCompleted, time.Now())
	if claimed, err := coord.ClaimDelivery(ctx, "other", "d-shared", "b"); err != nil || !claimed {
		t.Fatalf("a claim in a profile without the row = %v, %v, want true", claimed, err)
	}
	if row := delegRow(t, st, delegProfile, "d-shared"); row.Attempts != 0 || row.Claim != "" {
		t.Fatalf("a claim in another profile touched the row: %+v", row)
	}
	if delivered, err := coord.CompleteDelivery(ctx, "other", "d-shared", "b"); err != nil || delivered {
		t.Fatalf("a delivery in another profile = %v, %v", delivered, err)
	}
	if err := coord.DeleteDelegation(ctx, "other", "d-shared"); err != nil || delegRow(t, st, delegProfile, "d-shared") == nil {
		t.Fatalf("a delete in another profile removed the row: %v", err)
	}
	if profiles, err := coord.DelegationProfiles(ctx); err != nil || !slices.Equal(profiles, []string{delegProfile}) {
		t.Fatalf("DelegationProfiles = %v, %v", profiles, err)
	}
	if moved, err := coord.MoveDelegations(ctx, delegProfile, delegProfile); err != nil || moved != 0 {
		t.Fatalf("a move to the same profile moved %d: %v", moved, err)
	}
	before := delegRow(t, st, delegProfile, "d-shared")
	if moved, err := coord.MoveDelegations(ctx, delegProfile, "renamed"); err != nil || moved != 1 {
		t.Fatalf("MoveDelegations moved %d: %v", moved, err)
	}
	after := delegRow(t, st, "renamed", "d-shared")
	if delegRow(t, st, delegProfile, "d-shared") != nil || after == nil || !after.Updated.After(before.Updated) {
		t.Fatalf("the moved row reads %+v", after)
	}
	if profiles, err := coord.DelegationProfiles(ctx); err != nil || !slices.Equal(profiles, []string{"renamed"}) {
		t.Fatalf("DelegationProfiles after the move = %v, %v", profiles, err)
	}
	_, err = coord.MoveDelegations(ctx, "renamed", "")
	delegRefused(t, err, "profile", "a move to an empty profile")
	delegDispatch(t, st, delegProfile, delegUnit("d-kept", st.self()))
	if err := st.write(ctx, func(tx *sql.Tx) error { return clearDelegations(ctx, tx, "renamed") }); err != nil {
		t.Fatal(err)
	}
	if profiles, err := coord.DelegationProfiles(ctx); err != nil || !slices.Equal(profiles, []string{delegProfile}) {
		t.Fatalf("the clear of a removed profile left the profiles %v, %v", profiles, err)
	}
}

// A completion stores the state, the completion time, the event, the result and the delivery; a missing row writes nothing; a delivered
// completion is never offered; and the refusals of the completion come before the write
func TestDelegationCompletionStoresTheOutcome(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-2", st.self()))
	at := time.Now().Add(-time.Minute)
	delegComplete(t, st, delegProfile, "d-2", authority.DelegationError, at)
	row := delegRow(t, st, delegProfile, "d-2")
	if row.State != authority.DelegationError || !sameMoment(row.Completed, at) || row.Delivery != authority.DeliveryPending {
		t.Fatalf("the completed row is %+v", row)
	}
	delegJSON(t, row.Result, `{"status": "error"}`, "the stored result")
	delegJSON(t, row.Event, `{"delegation_id": "d-2", "status": "error"}`, "the stored event")
	if inflight, err := coord.InflightDelegations(ctx, delegProfile); err != nil || len(inflight) != 0 {
		t.Fatalf("a finished unit is still in flight: %v, %v", delegRowIDs(inflight), err)
	}
	delegComplete(t, st, delegProfile, "ghost", authority.DelegationCompleted, time.Now())
	if delegRow(t, st, delegProfile, "ghost") != nil {
		t.Fatal("a completion without a dispatch wrote a row")
	}
	delegDispatch(t, st, delegProfile, delegUnit("d-promised", st.self()))
	err := coord.CompleteDelegation(ctx, delegProfile, authority.DelegationCompletion{ID: "d-promised", State: authority.DelegationCompleted,
		Event: map[string]any{"delegation_id": "d-promised"}, Delivery: authority.DeliveryDelivered})
	if err != nil {
		t.Fatal(err)
	}
	if row := delegRow(t, st, delegProfile, "d-promised"); row.Delivery != authority.DeliveryDelivered || !delegRecent(row.Completed) {
		t.Fatalf("a delivered completion with a zero time reads %+v", row)
	}
	if offered, err := coord.TakeReplayable(ctx, delegProfile); err != nil || !slices.Equal(delegIDs(offered), []string{"d-2"}) {
		t.Fatalf("TakeReplayable offered %v, %v, want only the pending completion", delegIDs(offered), err)
	}
	bad := authority.DelegationCompletion{ID: "d-2", State: "bogus"}
	delegRefused(t, coord.CompleteDelegation(ctx, delegProfile, bad), "state", "a completion with an unknown state")
	bad = authority.DelegationCompletion{ID: "d-2", State: authority.DelegationCompleted, Delivery: authority.DeliveryDropped}
	delegRefused(t, coord.CompleteDelegation(ctx, delegProfile, bad), "delivery", "a completion recorded as dropped")
	bad = authority.DelegationCompletion{ID: "d-2", State: authority.DelegationCompleted, Result: []any{math.NaN()}}
	delegRefused(t, coord.CompleteDelegation(ctx, delegProfile, bad), "result", "a completion with a result that has no JSON form")
	if row := delegRow(t, st, delegProfile, "d-2"); row.State != authority.DelegationError {
		t.Fatalf("a refused completion wrote %s", row.State)
	}
}

// The entry for a finished child replaces the stored entries with its task_index and keeps the rest, only while the unit runs; a stored
// result that is not an object starts a fresh partial; a missing row writes nothing; and a nil entry is refused for field entry
func TestDelegationUnitChildMergesByTaskIndexWhileRunning(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-unit", st.self()))
	for _, entry := range []*jsonx.Object{jsonx.NewObject("task_index", 0, "status", "error"), jsonx.NewObject("task_index", 1, "status",
		"completed"), jsonx.NewObject("task_index", 0, "status", "completed")} {
		if err := coord.RecordUnitChild(ctx, delegProfile, "d-unit", entry); err != nil {
			t.Fatal(err)
		}
	}
	running := delegRow(t, st, delegProfile, "d-unit")
	delegJSON(t, running.Result, `{"results": [{"task_index": 1, "status": "completed"}, {"task_index": 0, "status": "completed"}],
		"partial": true}`, "the merged partial")
	if err := coord.RecordUnitChild(ctx, delegProfile, "d-unit", jsonx.NewObject("task_index", 1.0, "status", "error")); err != nil {
		t.Fatal(err)
	}
	delegJSON(t, delegRow(t, st, delegProfile, "d-unit").Result, `{"results": [{"task_index": 0, "status": "completed"},
		{"task_index": 1.0, "status": "error"}], "partial": true}`, "an index equal to a stored one as Python compares it")
	delegComplete(t, st, delegProfile, "d-unit", authority.DelegationCompleted, time.Now())
	if err := coord.RecordUnitChild(ctx, delegProfile, "d-unit", jsonx.NewObject("task_index", 2)); err != nil {
		t.Fatal(err)
	}
	delegJSON(t, delegRow(t, st, delegProfile, "d-unit").Result, `{"status": "completed"}`, "a merge into a finished unit")
	delegDispatch(t, st, delegProfile, delegUnit("d-list", st.self()))
	fencedExec(t, st, `UPDATE async_delegations SET result_json = '[1]' WHERE delegation_id = 'd-list'`)
	if err := coord.RecordUnitChild(ctx, delegProfile, "d-list", jsonx.NewObject("task_index", 3)); err != nil {
		t.Fatal(err)
	}
	delegJSON(t, delegRow(t, st, delegProfile, "d-list").Result, `{"results": [{"task_index": 3}], "partial": true}`,
		"a merge into a stored result that is not an object")
	if err := coord.RecordUnitChild(ctx, delegProfile, "ghost", jsonx.NewObject("task_index", 0)); err != nil ||
		delegRow(t, st, delegProfile, "ghost") != nil {
		t.Fatalf("a merge without a row wrote one: %v", err)
	}
	delegRefused(t, coord.RecordUnitChild(ctx, delegProfile, "d-list", nil), "entry", "a merge without an entry")
}

// The boot recovery writes, after the subagent recoveries and in the same write, each delegation recovery whose row still has the state
// and the updated time the caller read: the row becomes unknown with its event, result, completion time and delivery. A row that moved
// since the read, or that left the expected state, is skipped, and a refusal comes before the write
func TestDelegationRecoveryWritesOnlyUnchangedRows(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	for _, id := range []string{"d-kept", "d-moved", "d-promised"} {
		delegDispatch(t, st, delegProfile, delegUnit(id, "gone-owner"))
	}
	inflight, err := coord.InflightDelegations(ctx, delegProfile)
	if err != nil || len(inflight) != 3 {
		t.Fatalf("InflightDelegations = %v, %v", delegRowIDs(inflight), err)
	}
	read := map[string]authority.Delegation{}
	for _, row := range inflight {
		read[row.ID] = row
	}
	if err := coord.RecordUnitChild(ctx, delegProfile, "d-moved", jsonx.NewObject("task_index", 0)); err != nil {
		t.Fatal(err)
	}
	recovery := func(id string, delivery authority.DeliveryState) authority.DelegationRecovery {
		return authority.DelegationRecovery{ID: id, ExpectedState: read[id].State, ExpectedUpdated: read[id].Updated,
			Completed: time.Now().Add(-time.Second), Event: map[string]any{"delegation_id": id, "status": "unknown"},
			Result: map[string]any{"status": "unknown"}, Delivery: delivery}
	}
	fencedExec(t, st, `INSERT INTO resumable_subagents (subagent_id, profile, state, owner, record_json, created_at, updated_at)
		VALUES ('sub-1', ?, 'running', 'gone-owner', '{}', ?, ?)`, delegProfile, now(), now())
	subagents := []authority.SubagentRecovery{{ID: "sub-1", Owner: "gone-owner", Write: authority.SubagentWrite{State: authority.SubagentResumable,
		Owner: "gone-owner", Document: jsonx.NewObject("unit_id", "d-kept")}}}
	recovered, err := coord.RecoverDelegations(ctx, delegProfile, []authority.DelegationRecovery{recovery("d-kept", ""),
		recovery("d-moved", ""), recovery("d-promised", authority.DeliveryDelivered)}, subagents, nil)
	if err != nil || recovered != 2 {
		t.Fatalf("RecoverDelegations wrote %d rows: %v, want 2", recovered, err)
	}
	kept := delegRow(t, st, delegProfile, "d-kept")
	if kept.State != authority.DelegationUnknown || kept.Delivery != authority.DeliveryPending || !delegRecent(kept.Completed) ||
		!kept.Updated.After(read["d-kept"].Updated) {
		t.Fatalf("the recovered row is %+v", kept)
	}
	delegJSON(t, kept.Result, `{"status": "unknown"}`, "the recovered result")
	if state := delegRow(t, st, delegProfile, "d-moved").State; state != authority.DelegationRunning {
		t.Fatalf("a row that moved since the read became %s", state)
	}
	if delivery := delegRow(t, st, delegProfile, "d-promised").Delivery; delivery != authority.DeliveryDelivered {
		t.Fatalf("a delivered recovery stored the delivery %s", delivery)
	}
	if state := fencedText(t, st, `SELECT state FROM resumable_subagents WHERE subagent_id = 'sub-1'`); state != string(authority.SubagentResumable) {
		t.Fatalf("the subagent recovery in the same write left the record %s", state)
	}
	if recovered, err := coord.RecoverDelegations(ctx, delegProfile, []authority.DelegationRecovery{recovery("d-kept", "")}, nil, nil); err != nil ||
		recovered != 0 {
		t.Fatalf("a recovery of a row that left the expected state wrote %d: %v", recovered, err)
	}
	_, err = coord.RecoverDelegations(ctx, delegProfile, []authority.DelegationRecovery{recovery("d-moved", authority.DeliveryDropped)}, nil, nil)
	delegRefused(t, err, "delivery", "a recovery recorded as dropped")
	_, err = coord.RecoverDelegations(ctx, delegProfile, []authority.DelegationRecovery{{ID: ""}}, nil, nil)
	delegRefused(t, err, "delegation_id", "a recovery without an id")
}

// The replay after a start takes the finished rows with a pending delivery and an event, by completion time and then id, leaves them
// pending, and drops a completion older than the replay limit with its claim cleared; HasReplayable answers whether it has a row to take
func TestDelegationReplayTakesFinishedPendingRowsAndDropsOldOnes(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	if has, err := coord.HasReplayable(ctx, delegProfile); err != nil || has {
		t.Fatalf("an empty ledger has a replay: %v, %v", has, err)
	}
	for _, id := range []string{"d-old", "d-b", "d-a", "d-running"} {
		delegDispatch(t, st, delegProfile, delegUnit(id, st.self()))
	}
	if has, err := coord.HasReplayable(ctx, delegProfile); err != nil || has {
		t.Fatalf("a running unit counts as a replay: %v, %v", has, err)
	}
	recent := time.Now().Add(-10 * time.Second)
	delegComplete(t, st, delegProfile, "d-old", authority.DelegationCompleted, time.Now().Add(-49*time.Hour))
	delegComplete(t, st, delegProfile, "d-b", authority.DelegationCompleted, recent)
	delegComplete(t, st, delegProfile, "d-a", authority.DelegationCompleted, recent)
	fencedExec(t, st, `UPDATE async_delegations SET delivery_claim = 'held', delivery_claimed_at = ? WHERE delegation_id = 'd-old'`, now())
	if has, err := coord.HasReplayable(ctx, delegProfile); err != nil || !has {
		t.Fatalf("HasReplayable = %v, %v, want true", has, err)
	}
	offered, err := coord.TakeReplayable(ctx, delegProfile)
	if err != nil || !slices.Equal(delegIDs(offered), []string{"d-a", "d-b"}) {
		t.Fatalf("TakeReplayable = %v, %v, want d-a then d-b", delegIDs(offered), err)
	}
	if !sameMoment(offered[0].Completed, recent) || !delegRecent(offered[0].Dispatched.Add(time.Hour)) {
		t.Fatalf("the offered completion carries %+v", offered[0])
	}
	delegJSON(t, offered[0].Event, `{"delegation_id": "d-a", "status": "completed"}`, "the offered event")
	if old := delegRow(t, st, delegProfile, "d-old"); old.Delivery != authority.DeliveryDropped || old.Claim != "" || !old.Claimed.IsZero() {
		t.Fatalf("the completion past the replay limit reads %+v", old)
	}
	if delivery := delegRow(t, st, delegProfile, "d-a").Delivery; delivery != authority.DeliveryPending {
		t.Fatalf("an offered completion became %s", delivery)
	}
	for _, id := range []string{"d-a", "d-b"} {
		if marked, err := coord.MarkDelivered(ctx, delegProfile, id); err != nil || !marked {
			t.Fatalf("MarkDelivered(%s) = %v, %v", id, marked, err)
		}
	}
	if has, err := coord.HasReplayable(ctx, delegProfile); err != nil || has {
		t.Fatalf("HasReplayable after every delivery = %v, %v", has, err)
	}
}

// The orphan sweep reads the finished rows with a pending delivery and an event that sat idle past the orphan limit and hold no fresh
// claim. It takes a lost unit whatever its owner, and otherwise a unit outside the exclusions whose owner is gone, an empty owner
// included. It drops a unit that spent its attempts and one past the replay limit, and the offers read the same answer without the drops
func TestDelegationOrphanSweepTakesIdleRowsOfGoneOwners(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	const gone = "gone-owner"
	self := st.self()
	finished := time.Now().Add(-10 * time.Minute)
	for id, owner := range map[string]string{"o-ready": gone, "o-fresh": gone, "o-excluded": gone, "o-claimed": gone, "o-stale": gone,
		"o-live": self, "o-unowned": "", "o-spent": gone, "o-old": gone} {
		delegDispatch(t, st, delegProfile, delegUnit(id, owner))
		at := finished
		if id == "o-old" {
			at = time.Now().Add(-49 * time.Hour)
		}
		delegComplete(t, st, delegProfile, id, authority.DelegationCompleted, at)
	}
	fencedExec(t, st, `UPDATE async_delegations SET delivery_claim = 'c', delivery_claimed_at = ? WHERE delegation_id = 'o-claimed'`, now()-60)
	fencedExec(t, st, `UPDATE async_delegations SET delivery_claim = 'c', delivery_claimed_at = ? WHERE delegation_id = 'o-stale'`, now()-400)
	fencedExec(t, st, `UPDATE async_delegations SET delivery_attempts = ? WHERE delegation_id = 'o-spent'`, authority.DelegationMaxDeliveries)
	fencedExec(t, st, `UPDATE async_delegations SET updated_at = ? WHERE delegation_id <> 'o-fresh'`, now()-120)
	at := time.Now()
	candidates, err := coord.Orphans(ctx, delegProfile, at)
	var names []string
	for _, candidate := range candidates {
		names = append(names, candidate.ID)
	}
	if err != nil || !slices.Equal(names, []string{"o-old", "o-excluded", "o-live", "o-ready", "o-spent", "o-stale", "o-unowned"}) {
		t.Fatalf("Orphans = %v, %v", names, err)
	}
	if candidates[2].Owner != self || candidates[6].Owner != "" || !candidates[3].Updated.Before(at.Add(-time.Minute)) {
		t.Fatalf("the candidates read %+v", candidates)
	}
	owners, err := coord.OrphanOwners(ctx, delegProfile, at)
	want := []string{"", gone, self}
	slices.Sort(want)
	if err != nil || !slices.Equal(owners, want) {
		t.Fatalf("OrphanOwners = %q, %v, want %q", owners, err, want)
	}
	sweep := authority.OrphanSweep{Now: at, Exclude: []string{"o-excluded"}, Dead: []string{gone, ""}, Lost: []string{"o-live", "o-fresh"}}
	offers, err := coord.OrphanOffers(ctx, delegProfile, sweep)
	if err != nil || !slices.Equal(delegIDs(offers), []string{"o-live", "o-ready", "o-stale", "o-unowned"}) {
		t.Fatalf("OrphanOffers = %v, %v", delegIDs(offers), err)
	}
	for _, id := range []string{"o-spent", "o-old"} {
		if delivery := delegRow(t, st, delegProfile, id).Delivery; delivery != authority.DeliveryPending {
			t.Fatalf("the offers wrote %s to %s", delivery, id)
		}
	}
	if lost, err := coord.OrphanOffers(ctx, delegProfile, authority.OrphanSweep{Now: at, Exclude: []string{"o-excluded"},
		Lost: []string{"o-excluded"}}); err != nil || !slices.Equal(delegIDs(lost), []string{"o-excluded"}) {
		t.Fatalf("a lost unit that the caller excludes is offered %v, %v", delegIDs(lost), err)
	}
	if none, err := coord.SweepOrphans(ctx, delegProfile, authority.OrphanSweep{Now: at}); err != nil || len(none) != 0 {
		t.Fatalf("a sweep with no gone owner and no lost unit took %v, %v", delegIDs(none), err)
	}
	swept, err := coord.SweepOrphans(ctx, delegProfile, sweep)
	if err != nil || !slices.Equal(delegIDs(swept), delegIDs(offers)) {
		t.Fatalf("SweepOrphans = %v, %v, want what the offers read", delegIDs(swept), err)
	}
	delegJSON(t, swept[1].Event, `{"delegation_id": "o-ready", "status": "completed"}`, "the swept event")
	for id, want := range map[string]authority.DeliveryState{"o-spent": authority.DeliveryDropped, "o-old": authority.DeliveryDropped,
		"o-ready": authority.DeliveryPending, "o-excluded": authority.DeliveryPending, "o-claimed": authority.DeliveryPending} {
		if delivery := delegRow(t, st, delegProfile, id).Delivery; delivery != want {
			t.Fatalf("after the sweep %s is %s, want %s", id, delivery, want)
		}
	}
	clocked, err := coord.SweepOrphans(ctx, delegProfile, authority.OrphanSweep{Exclude: sweep.Exclude, Dead: sweep.Dead, Lost: sweep.Lost})
	if err != nil || !slices.Equal(delegIDs(clocked), delegIDs(offers)) {
		t.Fatalf("a sweep at the clock of the store took %v, %v", delegIDs(clocked), err)
	}
}

// A delivery claim takes a pending completion with no claim or a stale one and spends an attempt, a fresh claim keeps the others out, and
// every settlement needs the claim: defer refunds the attempt, release clears the claim or drops a delivery that spent its attempts,
// drop and complete end it. A row the profile does not have is claimed once with no write, and of several claims at once one wins
func TestDelegationDeliveryClaimsSettleUnderTheirClaim(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	for _, id := range []string{"d-claim", "d-stale", "d-drop", "d-cap", "d-race", "d-mark"} {
		delegDispatch(t, st, delegProfile, delegUnit(id, st.self()))
		delegComplete(t, st, delegProfile, id, authority.DelegationCompleted, time.Now())
	}
	claim := func(id, token string) bool {
		t.Helper()
		claimed, err := coord.ClaimDelivery(ctx, delegProfile, id, token)
		if err != nil {
			t.Fatalf("ClaimDelivery(%s, %s): %v", id, token, err)
		}
		return claimed
	}
	// done returns whether a settlement changed the row, and fails the test when it failed
	done := func(changed bool, err error) bool {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	if !claim("d-claim", "c1") || claim("d-claim", "c2") {
		t.Fatal("a fresh claim did not keep the second claimant out")
	}
	if !claim("ghost", "c") || delegRow(t, st, delegProfile, "ghost") != nil {
		t.Fatal("a completion without a row was not claimed once without a write")
	}
	for name, settle := range map[string]func() (bool, error){
		"release": func() (bool, error) { return coord.ReleaseDelivery(ctx, delegProfile, "d-claim", "wrong") },
		"defer":   func() (bool, error) { return coord.DeferDelivery(ctx, delegProfile, "d-claim", "wrong") },
		"drop":    func() (bool, error) { return coord.DropDelivery(ctx, delegProfile, "d-claim", "wrong") },
		"deliver": func() (bool, error) { return coord.CompleteDelivery(ctx, delegProfile, "d-claim", "wrong") },
	} {
		if done(settle()) {
			t.Fatalf("%s under another claim settled the delivery", name)
		}
	}
	if !done(coord.DeferDelivery(ctx, delegProfile, "d-claim", "c1")) {
		t.Fatal("DeferDelivery under the claim did nothing")
	}
	if row := delegRow(t, st, delegProfile, "d-claim"); row.Attempts != 0 || row.Claim != "" || !row.Claimed.IsZero() {
		t.Fatalf("a deferred claim left %+v", row)
	}
	if !claim("d-claim", "c2") || !done(coord.ReleaseDelivery(ctx, delegProfile, "d-claim", "c2")) {
		t.Fatal("a released claim was not given back")
	}
	if row := delegRow(t, st, delegProfile, "d-claim"); row.Attempts != 1 || row.Claim != "" || row.Delivery != authority.DeliveryPending {
		t.Fatalf("a released claim left %+v", row)
	}
	if !claim("d-claim", "c3") || !done(coord.CompleteDelivery(ctx, delegProfile, "d-claim", "c3")) {
		t.Fatal("CompleteDelivery under the claim did nothing")
	}
	if row := delegRow(t, st, delegProfile, "d-claim"); row.Delivery != authority.DeliveryDelivered || row.Attempts != 2 || row.Claim != "" ||
		!delegRecent(row.Delivered) {
		t.Fatalf("a delivered completion reads %+v", row)
	}
	if claim("d-claim", "c4") {
		t.Fatal("a delivered completion was claimed again")
	}
	if !claim("d-stale", "s1") {
		t.Fatal("the first claim failed")
	}
	fencedExec(t, st, `UPDATE async_delegations SET delivery_claimed_at = ? WHERE delegation_id = 'd-stale'`, now()-400)
	if !claim("d-stale", "s2") {
		t.Fatal("a stale claim was not taken over")
	}
	if row := delegRow(t, st, delegProfile, "d-stale"); row.Claim != "s2" || row.Attempts != 2 || !delegRecent(row.Claimed) {
		t.Fatalf("the claim taken over reads %+v", row)
	}
	if !claim("d-drop", "c") || !done(coord.DropDelivery(ctx, delegProfile, "d-drop", "c")) {
		t.Fatal("DropDelivery under the claim did nothing")
	}
	if row := delegRow(t, st, delegProfile, "d-drop"); row.Delivery != authority.DeliveryDropped || row.Claim != "" {
		t.Fatalf("a dropped delivery reads %+v", row)
	}
	fencedExec(t, st, `UPDATE async_delegations SET delivery_attempts = ? WHERE delegation_id = 'd-cap'`, authority.DelegationMaxDeliveries-1)
	if !claim("d-cap", "last") || !done(coord.ReleaseDelivery(ctx, delegProfile, "d-cap", "last")) {
		t.Fatal("the release of the last attempt did nothing")
	}
	if row := delegRow(t, st, delegProfile, "d-cap"); row.Delivery != authority.DeliveryDropped || row.Claim != "" ||
		row.Attempts != authority.DelegationMaxDeliveries {
		t.Fatalf("a release after the last attempt reads %+v", row)
	}
	if !claim("d-mark", "held") {
		t.Fatal("the claim before the mark failed")
	}
	if marked, err := coord.MarkDelivered(ctx, delegProfile, "d-mark"); err != nil || !marked {
		t.Fatalf("MarkDelivered = %v, %v", marked, err)
	}
	if row := delegRow(t, st, delegProfile, "d-mark"); row.Delivery != authority.DeliveryDelivered || row.Claim != "held" ||
		!delegRecent(row.Delivered) {
		t.Fatalf("a marked delivery reads %+v", row)
	}
	if marked, err := coord.MarkDelivered(ctx, delegProfile, "d-mark"); err != nil || marked {
		t.Fatalf("a second MarkDelivered = %v, %v", marked, err)
	}
	_, err := coord.ClaimDelivery(ctx, delegProfile, "d-race", "")
	delegRefused(t, err, "claim_id", "a claim without a claim id")
	const racers = 8
	won := make([]bool, racers)
	var wait sync.WaitGroup
	for i := range racers {
		wait.Go(func() {
			claimed, err := coord.ClaimDelivery(ctx, delegProfile, "d-race", authority.LeaseHolder(st.self(), "racer"+string(rune('a'+i))))
			if err != nil {
				t.Errorf("racer %d: %v", i, err)
			}
			won[i] = claimed
		})
	}
	wait.Wait()
	if winners := len(slices.DeleteFunc(slices.Clone(won), func(claimed bool) bool { return !claimed })); winners != 1 {
		t.Fatalf("%d of %d claims at once won, want one", winners, racers)
	}
}

// The reopen of an admitted completion puts a delivered row with an event back to pending and returns it, drops a delivered row that spent
// its attempts and one past the replay limit, and answers nil for every other row; AdmittedCompletion reads the same answer without the
// write
func TestDelegationReopenReturnsAnAdmittedCompletion(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	deliver := func(id string, completed time.Time, attempts int) {
		t.Helper()
		delegDispatch(t, st, delegProfile, delegUnit(id, st.self()))
		delegComplete(t, st, delegProfile, id, authority.DelegationCompleted, completed)
		if marked, err := coord.MarkDelivered(ctx, delegProfile, id); err != nil || !marked {
			t.Fatalf("MarkDelivered(%s) = %v, %v", id, marked, err)
		}
		fencedExec(t, st, `UPDATE async_delegations SET delivery_attempts = ? WHERE delegation_id = ?`, attempts, id)
	}
	delegDispatch(t, st, delegProfile, delegUnit("d-pending", st.self()))
	delegComplete(t, st, delegProfile, "d-pending", authority.DelegationCompleted, time.Now())
	if admitted, err := coord.AdmittedCompletion(ctx, delegProfile, "d-pending"); err != nil || admitted != nil {
		t.Fatalf("a completion that was never delivered is admitted: %+v, %v", admitted, err)
	}
	if reopened, err := coord.ReopenCompletion(ctx, delegProfile, "d-pending"); err != nil || reopened != nil {
		t.Fatalf("a completion that was never delivered is reopened: %+v, %v", reopened, err)
	}
	deliver("d-reopen", time.Now(), 1)
	admitted, err := coord.AdmittedCompletion(ctx, delegProfile, "d-reopen")
	if err != nil || admitted == nil || admitted.ID != "d-reopen" {
		t.Fatalf("AdmittedCompletion = %+v, %v", admitted, err)
	}
	if delivery := delegRow(t, st, delegProfile, "d-reopen").Delivery; delivery != authority.DeliveryDelivered {
		t.Fatalf("the read of an admitted completion wrote %s", delivery)
	}
	reopened, err := coord.ReopenCompletion(ctx, delegProfile, "d-reopen")
	if err != nil || reopened == nil || reopened.ID != admitted.ID || !jsonx.Equal(reopened.Event, admitted.Event) ||
		!reopened.Completed.Equal(admitted.Completed) || !reopened.Dispatched.Equal(admitted.Dispatched) {
		t.Fatalf("ReopenCompletion = %+v, %v, want %+v", reopened, err, admitted)
	}
	if row := delegRow(t, st, delegProfile, "d-reopen"); row.Delivery != authority.DeliveryPending || !row.Delivered.IsZero() {
		t.Fatalf("a reopened completion reads %+v", row)
	}
	deliver("d-spent", time.Now(), authority.DelegationMaxDeliveries)
	deliver("d-old", time.Now().Add(-49*time.Hour), 1)
	for _, id := range []string{"d-spent", "d-old"} {
		if admitted, err := coord.AdmittedCompletion(ctx, delegProfile, id); err != nil || admitted != nil {
			t.Fatalf("AdmittedCompletion(%s) = %+v, %v, want nil", id, admitted, err)
		}
		if delivery := delegRow(t, st, delegProfile, id).Delivery; delivery != authority.DeliveryDelivered {
			t.Fatalf("the read of %s wrote %s", id, delivery)
		}
		if reopened, err := coord.ReopenCompletion(ctx, delegProfile, id); err != nil || reopened != nil {
			t.Fatalf("ReopenCompletion(%s) = %+v, %v, want nil", id, reopened, err)
		}
		if delivery := delegRow(t, st, delegProfile, id).Delivery; delivery != authority.DeliveryDropped {
			t.Fatalf("the reopen of %s left %s, want dropped", id, delivery)
		}
	}
	delegDispatch(t, st, delegProfile, delegUnit("d-silent", st.self()))
	if err := coord.CompleteDelegation(ctx, delegProfile, authority.DelegationCompletion{ID: "d-silent", State: authority.DelegationCompleted,
		Delivery: authority.DeliveryDelivered}); err != nil {
		t.Fatal(err)
	}
	if reopened, err := coord.ReopenCompletion(ctx, delegProfile, "d-silent"); err != nil || reopened != nil ||
		delegRow(t, st, delegProfile, "d-silent").Delivery != authority.DeliveryDelivered {
		t.Fatalf("a delivered completion without an event was reopened: %+v, %v", reopened, err)
	}
	for _, read := range []func() (*authority.PendingCompletion, error){
		func() (*authority.PendingCompletion, error) {
			return coord.AdmittedCompletion(ctx, delegProfile, "ghost")
		},
		func() (*authority.PendingCompletion, error) {
			return coord.ReopenCompletion(ctx, delegProfile, "ghost")
		},
	} {
		if completion, err := read(); err != nil || completion != nil {
			t.Fatalf("a missing row answered %+v, %v", completion, err)
		}
	}
}

// The prune deletes the delivered rows past the retention, then the finished rows past the terminal cap, delivered ones first and then the
// oldest, and keeps every running row
func TestDelegationPruneBoundsFinishedHistory(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-stale", st.self()))
	delegComplete(t, st, delegProfile, "d-stale", authority.DelegationCompleted, time.Now())
	if _, err := coord.MarkDelivered(ctx, delegProfile, "d-stale"); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE async_delegations SET updated_at = ? WHERE delegation_id = 'd-stale'`,
		now()-authority.DelegationRetention.Seconds()-1)
	delegDispatch(t, st, delegProfile, delegUnit("d-live", st.self()))
	fencedExec(t, st, `UPDATE async_delegations SET updated_at = ? WHERE delegation_id = 'd-live'`, now()-30*24*3600)
	base := now() - 3600
	for i := range authority.DelegationMaxTerminal + 2 {
		id := "d-t" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		delegDispatch(t, st, delegProfile, delegUnit(id, st.self()))
		delegComplete(t, st, delegProfile, id, authority.DelegationCompleted, time.Now())
		fencedExec(t, st, `UPDATE async_delegations SET updated_at = ? WHERE delegation_id = ?`, base+float64(i), id)
	}
	newest := "d-t" + string(rune('A'+(authority.DelegationMaxTerminal+1)/26)) + string(rune('a'+(authority.DelegationMaxTerminal+1)%26))
	fencedExec(t, st, `UPDATE async_delegations SET delivery_state = 'delivered' WHERE delegation_id = ?`, newest)
	if err := coord.PruneDelegations(ctx, delegProfile); err != nil {
		t.Fatal(err)
	}
	for id, kept := range map[string]bool{"d-stale": false, "d-live": true, newest: false, "d-tAa": false, "d-tAb": true} {
		if (delegRow(t, st, delegProfile, id) != nil) != kept {
			t.Fatalf("after the prune %s kept is %v, want %v", id, !kept, kept)
		}
	}
	if count := readCount(t, st, `SELECT COUNT(*) FROM async_delegations WHERE profile = ? AND state <> 'running'`, delegProfile); count !=
		authority.DelegationMaxTerminal {
		t.Fatalf("the prune kept %d finished rows, want %d", count, authority.DelegationMaxTerminal)
	}
	delegRefused(t, coord.PruneDelegations(ctx, ""), "profile", "a prune without a profile")
}

// delegOwed adds a subagent record of the profile in the state that names the unit, promised an automatic resume unless gaveUp holds a
// reason, or with no promise when promised is false
func delegOwed(t *testing.T, st *store, id, unit, state string, promised bool, gaveUp string) {
	t.Helper()
	record := jsonx.NewObject("unit_id", unit)
	if promised {
		record.Set(authority.AutoPromisedKey, true)
	}
	if gaveUp != "" {
		record.Set(authority.AutoGaveUpKey, gaveUp)
	}
	text, err := jsonx.Encode(record)
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO resumable_subagents (subagent_id, profile, state, pinned, record_json, created_at, updated_at)
		VALUES (?, ?, ?, 1, ?, ?, ?)`, id, delegProfile, state, string(text), now(), now())
}

// A unit that a child still owed its report names stays out of the retention and out of the terminal cap, while the pending cap counts and
// deletes it like any row
func TestDelegationPruneKeepsUnitsOwedAResume(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delivered := func(id string, updated float64) {
		t.Helper()
		delegDispatch(t, st, delegProfile, delegUnit(id, st.self()))
		delegComplete(t, st, delegProfile, id, authority.DelegationCompleted, time.Now())
		if marked, err := coord.MarkDelivered(ctx, delegProfile, id); err != nil || !marked {
			t.Fatalf("MarkDelivered(%s) = %v, %v", id, marked, err)
		}
		fencedExec(t, st, `UPDATE async_delegations SET updated_at = ? WHERE delegation_id = ?`, updated, id)
	}
	aged := now() - authority.DelegationRetention.Seconds() - 1
	for _, id := range []string{"u-owed", "u-gave-up", "u-free", "u-expired"} {
		delivered(id, aged)
	}
	delegOwed(t, st, "c-owed", "u-owed", "resumable", true, "")
	delegOwed(t, st, "c-gave-up", "u-gave-up", "resumable", true, "r")
	delegOwed(t, st, "c-free", "u-free", "resumable", false, "")
	delegOwed(t, st, "c-expired", "u-expired", "expired", true, "")
	if err := coord.PruneDelegations(ctx, delegProfile); err != nil {
		t.Fatal(err)
	}
	for id, kept := range map[string]bool{"u-owed": true, "u-gave-up": false, "u-free": false, "u-expired": true} {
		if (delegRow(t, st, delegProfile, id) != nil) != kept {
			t.Fatalf("after the retention %s kept is %v, want %v", id, !kept, kept)
		}
	}
	base := now() - 3600
	for i := range authority.DelegationMaxTerminal {
		delivered("u-"+string(rune('A'+i/26))+string(rune('a'+i%26)), base+float64(i))
	}
	if err := coord.PruneDelegations(ctx, delegProfile); err != nil {
		t.Fatal(err)
	}
	count := readCount(t, st, `SELECT COUNT(*) FROM async_delegations WHERE profile = ?`, delegProfile)
	if count != authority.DelegationMaxTerminal+2 {
		t.Fatalf("the terminal cap counted the kept units: %d rows left, want %d", count, authority.DelegationMaxTerminal+2)
	}
	delivered("u-extra", base+float64(authority.DelegationMaxTerminal))
	if err := coord.PruneDelegations(ctx, delegProfile); err != nil {
		t.Fatal(err)
	}
	for id, kept := range map[string]bool{"u-Aa": false, "u-Ab": true, "u-extra": true, "u-owed": true, "u-expired": true} {
		if (delegRow(t, st, delegProfile, id) != nil) != kept {
			t.Fatalf("after the terminal cap %s kept is %v, want %v", id, !kept, kept)
		}
	}
	fencedExec(t, st, `DELETE FROM async_delegations`)
	fencedExec(t, st, `DELETE FROM resumable_subagents`)
	fencedExec(t, st, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO async_delegations (delegation_id, profile, origin_session, state, dispatched_at, completed_at, updated_at, delivery_state)
		SELECT printf('p-%04d', i), ?, 'route-1', 'completed', ?, ?, ? + i * 0.001, 'pending' FROM n`, authority.DelegationMaxPending, delegProfile,
		base, base, base)
	fencedExec(t, st, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO resumable_subagents (subagent_id, profile, state, pinned, record_json, created_at, updated_at)
		SELECT printf('c-%04d', i), ?, 'resumable', 1, json_object('unit_id', printf('p-%04d', i), 'auto_promised', json('true')), ?, ? FROM n`,
		authority.DelegationMaxPending, delegProfile, base, base)
	if err := coord.PruneDelegations(ctx, delegProfile); err != nil {
		t.Fatal(err)
	}
	if delegRow(t, st, delegProfile, "p-0000") != nil || delegRow(t, st, delegProfile, "p-0001") == nil ||
		readCount(t, st, `SELECT COUNT(*) FROM async_delegations`) != authority.DelegationMaxPending {
		t.Fatal("the pending cap did not delete exactly the oldest kept unit")
	}
}

// The finished read takes the rows that match either selector and completed within the failure window before its time, the newest first,
// at most the limit, with the task and the result as objects; a query with no selector reads nothing
func TestDelegationFinishedReadsRecentRowsBySelector(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	unit := func(id, ui, parent string) {
		t.Helper()
		dispatch := delegUnit(id, st.self())
		dispatch.UISession, dispatch.Parent = ui, parent
		delegDispatch(t, st, delegProfile, dispatch)
	}
	unit("d-f1", "ui-x", "")
	unit("d-f2", "other", "parent-x")
	unit("d-f3", "ui-x", "parent-1")
	unit("d-f4", "ui-x", "parent-1")
	delegComplete(t, st, delegProfile, "d-f1", authority.DelegationError, time.Now().Add(-10*time.Second))
	delegComplete(t, st, delegProfile, "d-f2", authority.DelegationCompleted, time.Now().Add(-5*time.Second))
	delegComplete(t, st, delegProfile, "d-f3", authority.DelegationCompleted, time.Now().Add(-25*time.Hour))
	rows, err := coord.FinishedDelegations(ctx, delegProfile, authority.FinishedQuery{UISession: "ui-x", Parent: "parent-x"})
	if err != nil || !slices.Equal(delegRowIDs(rows), []string{"d-f2", "d-f1"}) {
		t.Fatalf("FinishedDelegations = %v, %v", delegRowIDs(rows), err)
	}
	delegJSON(t, rows[0].Task, `{"goal": "g"}`, "the finished task")
	delegJSON(t, rows[1].Result, `{"status": "error"}`, "the finished result")
	if rows[1].State != authority.DelegationError {
		t.Fatalf("the finished row reads %+v", rows[1])
	}
	if limited, err := coord.FinishedDelegations(ctx, delegProfile, authority.FinishedQuery{UISession: "ui-x", Limit: 1}); err != nil ||
		!slices.Equal(delegRowIDs(limited), []string{"d-f1"}) {
		t.Fatalf("a limit of one read %v, %v", delegRowIDs(limited), err)
	}
	if none, err := coord.FinishedDelegations(ctx, delegProfile, authority.FinishedQuery{}); err != nil || none != nil {
		t.Fatalf("a query with no selector read %v, %v", delegRowIDs(none), err)
	}
	if earlier, err := coord.FinishedDelegations(ctx, delegProfile, authority.FinishedQuery{UISession: "ui-x",
		Now: time.Now().Add(-24 * time.Hour)}); err != nil || !slices.Equal(delegRowIDs(earlier), []string{"d-f1", "d-f3"}) {
		t.Fatalf("a read at an earlier time read %v, %v", delegRowIDs(earlier), err)
	}
	fencedExec(t, st, `UPDATE async_delegations SET task_json = NULL, result_json = '"text"' WHERE delegation_id = 'd-f1'`)
	rows, err = coord.FinishedDelegations(ctx, delegProfile, authority.FinishedQuery{UISession: "ui-x"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("FinishedDelegations = %v, %v", delegRowIDs(rows), err)
	}
	delegJSON(t, rows[0].Task, `{}`, "a finished row without a task")
	delegJSON(t, rows[0].Result, `{}`, "a finished row whose result is not an object")
}

// A revision stores the record while the row keeps the updated time the caller read and moves that time, also past a stored time the
// clock has not reached; a forget deletes the row under the same compare; both answer false for a row that moved or is gone
func TestDelegationReviseAndForgetCompareTheUpdatedTime(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-rev", st.self()))
	read := delegRow(t, st, delegProfile, "d-rev")
	if revised, err := coord.ReviseDelegation(ctx, delegProfile, "d-rev", jsonx.NewObject("title", "x"), read.Updated); err != nil || !revised {
		t.Fatalf("ReviseDelegation = %v, %v", revised, err)
	}
	second := delegRow(t, st, delegProfile, "d-rev")
	delegJSON(t, second.Record, `{"title": "x"}`, "the revised record")
	if !second.Updated.After(read.Updated) {
		t.Fatal("a revision kept the updated time")
	}
	if revised, err := coord.ReviseDelegation(ctx, delegProfile, "d-rev", jsonx.NewObject("title", "y"), read.Updated); err != nil || revised {
		t.Fatalf("a revision of a row that moved = %v, %v", revised, err)
	}
	delegJSON(t, delegRow(t, st, delegProfile, "d-rev").Record, `{"title": "x"}`, "the record after a refused revision")
	fencedExec(t, st, `UPDATE async_delegations SET updated_at = ? WHERE delegation_id = 'd-rev'`, now()+3600)
	ahead := delegRow(t, st, delegProfile, "d-rev")
	if revised, err := coord.ReviseDelegation(ctx, delegProfile, "d-rev", nil, ahead.Updated); err != nil || !revised {
		t.Fatalf("a revision of a row stamped ahead of the clock = %v, %v", revised, err)
	}
	cleared := delegRow(t, st, delegProfile, "d-rev")
	if cleared.Record.Len() != 0 || !cleared.Updated.After(ahead.Updated) {
		t.Fatalf("a nil record stored %v, and the time moved from %s to %s", cleared.Record.Keys(), ahead.Updated, cleared.Updated)
	}
	_, err := coord.ReviseDelegation(ctx, delegProfile, "d-rev", jsonx.NewObject("cost", math.NaN()), cleared.Updated)
	delegRefused(t, err, "record", "a record with no JSON form")
	if forgotten, err := coord.ForgetDelegation(ctx, delegProfile, "d-rev", read.Updated); err != nil || forgotten ||
		delegRow(t, st, delegProfile, "d-rev") == nil {
		t.Fatalf("a forget of a row that moved = %v, %v", forgotten, err)
	}
	if forgotten, err := coord.ForgetDelegation(ctx, delegProfile, "d-rev", cleared.Updated); err != nil || !forgotten ||
		delegRow(t, st, delegProfile, "d-rev") != nil {
		t.Fatalf("ForgetDelegation = %v, %v", forgotten, err)
	}
	if revised, err := coord.ReviseDelegation(ctx, delegProfile, "d-rev", nil, cleared.Updated); err != nil || revised {
		t.Fatalf("a revision of a forgotten row = %v, %v", revised, err)
	}
}

// handoffSession creates a session on the default profile with the title and returns it
func handoffSession(t *testing.T, st *store, title string) *sessionsv1.Session {
	t.Helper()
	made, err := st.Create(t.Context(), &sessionsv1.Session{Profile: delegProfile, Source: "app", Title: title})
	if err != nil {
		t.Fatal(err)
	}
	return made
}

// handoffRequest requests a handoff of the session to the chat app and fails the test unless the request answers want
func handoffRequest(t *testing.T, st *store, session, platform string, settled, want bool) {
	t.Helper()
	requested, err := (coordination{st}).RequestHandoff(t.Context(), session, platform, settled)
	if err != nil || requested != want {
		t.Fatalf("RequestHandoff(%s, %s, %v) = %v, %v, want %v", session, platform, settled, requested, err, want)
	}
}

// handoffIs fails the test unless the handoff state of the session is want, nil for none
func handoffIs(t *testing.T, st *store, session string, want *authority.HandoffState) {
	t.Helper()
	got := (coordination{st}).Handoff(t.Context(), session)
	if (got == nil) != (want == nil) || got != nil && *got != *want {
		t.Fatalf("Handoff(%s) = %+v, want %+v", session, got, want)
	}
}

// A handoff waits, runs, fails or completes and waits again: a request is refused while one is in flight, a claim takes a waiting handoff
// once and records this process, a fail scoped to the waiting state leaves a running one to its claimer while no scope always lands, the
// error is cut to its limit, a return puts a claimed handoff back to wait, and a session that does not exist answers false or nil
func TestHandoffVerbsMoveTheStateAndFailOnlyFromTheGivenStates(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	made := handoffSession(t, st, "Handoff chat")
	sid := made.GetId()
	handoffIs(t, st, sid, nil)
	if has, err := coord.HasPendingHandoffs(ctx, ""); err != nil || has {
		t.Fatalf("HasPendingHandoffs before a request = %v, %v", has, err)
	}
	handoffRequest(t, st, sid, "telegram", false, true)
	handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffPending, Platform: "telegram"})
	for _, profile := range []string{"", delegProfile} {
		pending := coord.PendingHandoffs(ctx, profile)
		if len(pending) != 1 || pending[0].Session != sid || pending[0].Platform != "telegram" || pending[0].Title != "Handoff chat" ||
			!sameMoment(pending[0].Started, made.GetCreated().AsTime()) {
			t.Fatalf("PendingHandoffs(%q) = %+v", profile, pending)
		}
		if has, err := coord.HasPendingHandoffs(ctx, profile); err != nil || !has {
			t.Fatalf("HasPendingHandoffs(%q) = %v, %v", profile, has, err)
		}
	}
	if pending := coord.PendingHandoffs(ctx, "other"); len(pending) != 0 {
		t.Fatalf("another profile lists %+v", pending)
	}
	if has, err := coord.HasPendingHandoffs(ctx, "other"); err != nil || has {
		t.Fatalf("HasPendingHandoffs(other) = %v, %v", has, err)
	}
	handoffRequest(t, st, sid, "discord", false, false)
	if claimed, err := coord.ClaimHandoff(ctx, sid); err != nil || !claimed {
		t.Fatalf("ClaimHandoff = %v, %v", claimed, err)
	}
	if claimer := fencedText(t, st, `SELECT handoff_claimer FROM sessions WHERE id = ?`, sid); claimer != st.self() {
		t.Fatalf("the claim recorded the claimer %q", claimer)
	}
	if claimed, err := coord.ClaimHandoff(ctx, sid); err != nil || claimed {
		t.Fatalf("a second claim = %v, %v", claimed, err)
	}
	if pending := coord.PendingHandoffs(ctx, ""); len(pending) != 0 {
		t.Fatalf("a claimed handoff is listed as waiting: %+v", pending)
	}
	if failed, err := coord.FailHandoff(ctx, sid, "gave up", []authority.HandoffStatus{authority.HandoffPending}); err != nil || failed {
		t.Fatalf("a fail scoped to the waiting state = %v, %v", failed, err)
	}
	_, err := coord.FailHandoff(ctx, sid, "gave up", []authority.HandoffStatus{"bogus"})
	delegRefused(t, err, "only", "a fail scoped to an unknown state")
	handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffRunning, Platform: "telegram"})
	if failed, err := coord.FailHandoff(ctx, sid, "dispatch died", []authority.HandoffStatus{}); err != nil || !failed {
		t.Fatalf("a fail with an empty scope = %v, %v", failed, err)
	}
	handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffFailed, Platform: "telegram", Error: "dispatch died"})
	handoffRequest(t, st, sid, "telegram", false, true)
	if claimer := fencedText(t, st, `SELECT handoff_claimer FROM sessions WHERE id = ?`, sid); claimer != "" {
		t.Fatalf("a request kept the claimer %q", claimer)
	}
	if claimed, err := coord.ClaimHandoff(ctx, sid); err != nil || !claimed {
		t.Fatalf("ClaimHandoff after a failure = %v, %v", claimed, err)
	}
	if err := coord.ReturnHandoff(ctx, sid); err != nil {
		t.Fatal(err)
	}
	handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffPending, Platform: "telegram"})
	if claimer := fencedText(t, st, `SELECT handoff_claimer FROM sessions WHERE id = ?`, sid); claimer != "" {
		t.Fatalf("a return kept the claimer %q", claimer)
	}
	if err := coord.ReturnHandoff(ctx, sid); err != nil {
		t.Fatal(err)
	}
	handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffPending, Platform: "telegram"})
	if claimed, err := coord.ClaimHandoff(ctx, sid); err != nil || !claimed {
		t.Fatalf("ClaimHandoff after a return = %v, %v", claimed, err)
	}
	if err := coord.CompleteHandoff(ctx, sid); err != nil {
		t.Fatal(err)
	}
	handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffCompleted, Platform: "telegram"})
	handoffRequest(t, st, sid, "telegram", false, true)
	long := strings.Repeat("é", authority.HandoffErrorMax+100) + "\xff"
	if failed, err := coord.FailHandoff(ctx, sid, long, nil); err != nil || !failed {
		t.Fatalf("FailHandoff = %v, %v", failed, err)
	}
	if stored := coord.Handoff(ctx, sid).Error; utf8.RuneCountInString(stored) != authority.HandoffErrorMax || !utf8.ValidString(stored) {
		t.Fatalf("the stored error has %d characters", utf8.RuneCountInString(stored))
	}
	fencedExec(t, st, `UPDATE sessions SET handoff_state = 'bogus' WHERE id = ?`, sid)
	handoffIs(t, st, sid, nil)
	handoffRequest(t, st, "never", "telegram", false, false)
	if claimed, err := coord.ClaimHandoff(ctx, "never"); err != nil || claimed {
		t.Fatalf("a claim of a session that does not exist = %v, %v", claimed, err)
	}
	if failed, err := coord.FailHandoff(ctx, "never", "nope", nil); err != nil || failed {
		t.Fatalf("a fail of a session that does not exist = %v, %v", failed, err)
	}
	if err := coord.CompleteHandoff(ctx, "never"); err != nil {
		t.Fatalf("a completion of a session that does not exist failed: %v", err)
	}
	handoffIs(t, st, "never", nil)
	keyless := coordination{&store{registry: &sessions.Registry{}}}
	if _, err := keyless.ClaimHandoff(ctx, sid); !errors.Is(err, sessions.ErrNoProcess) {
		t.Fatalf("a process without a key claimed a handoff: %v", err)
	}
	if _, err := keyless.ClaimHandoffs(ctx, delegProfile, "telegram"); !errors.Is(err, sessions.ErrNoProcess) {
		t.Fatalf("a process without a key claimed handoffs: %v", err)
	}
}

// The waiting handoffs are listed by start, oldest first, and of several claims of one handoff at once exactly one wins, round after round
func TestHandoffClaimsHaveOneWinnerAndTheQueueRunsOldestFirst(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	first, second := handoffSession(t, st, "").GetId(), handoffSession(t, st, "").GetId()
	fencedExec(t, st, `UPDATE sessions SET started_at = started_at - 60 WHERE id = ?`, first)
	handoffRequest(t, st, second, "slack", false, true)
	handoffRequest(t, st, first, "slack", false, true)
	var order []string
	for _, pending := range coord.PendingHandoffs(ctx, "") {
		order = append(order, pending.Session)
	}
	if !slices.Equal(order, []string{first, second}) {
		t.Fatalf("PendingHandoffs lists %v, want %v", order, []string{first, second})
	}
	const racers = 8
	for round := range 3 {
		if round > 0 {
			handoffRequest(t, st, first, "slack", false, true)
		}
		won := make([]bool, racers)
		var wait sync.WaitGroup
		for i := range racers {
			wait.Go(func() {
				claimed, err := coord.ClaimHandoff(ctx, first)
				if err != nil {
					t.Errorf("racer %d: %v", i, err)
				}
				won[i] = claimed
			})
		}
		wait.Wait()
		if winners := len(slices.DeleteFunc(slices.Clone(won), func(claimed bool) bool { return !claimed })); winners != 1 {
			t.Fatalf("round %d: %d of %d claims at once won, want one", round, winners, racers)
		}
		if err := coord.CompleteHandoff(ctx, first); err != nil {
			t.Fatal(err)
		}
	}
}

// The batch claim takes, oldest first, every waiting handoff of the profile to the chat app, records this process as the claimer of each,
// and leaves a session that another live process owns, a handoff to another chat app and a handoff of another profile waiting
func TestHandoffBatchClaimTakesTheProfileQueue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	ctx, coord := t.Context(), coordination{st}
	older, newer, discord := handoffSession(t, st, "").GetId(), handoffSession(t, st, "").GetId(), handoffSession(t, st, "").GetId()
	busy := handoffSession(t, other, "").GetId()
	foreign, err := st.Create(ctx, &sessionsv1.Session{Profile: "elsewhere", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET started_at = started_at - 60 WHERE id = ?`, older)
	fencedExec(t, st, `UPDATE sessions SET started_at = started_at - 120 WHERE id = ?`, busy)
	for _, id := range []string{newer, older, foreign.GetId()} {
		handoffRequest(t, st, id, "telegram", false, true)
	}
	handoffRequest(t, st, discord, "discord", false, true)
	handoffRequest(t, other, busy, "telegram", false, true)
	if err := other.Own(ctx, busy); err != nil {
		t.Fatal(err)
	}
	claimed, err := coord.ClaimHandoffs(ctx, delegProfile, "telegram")
	if err != nil || !slices.Equal(claimed, []string{older, newer}) {
		t.Fatalf("ClaimHandoffs = %v, %v, want %v", claimed, err, []string{older, newer})
	}
	for _, id := range claimed {
		if claimer := fencedText(t, st, `SELECT handoff_claimer FROM sessions WHERE id = ?`, id); claimer != st.self() {
			t.Fatalf("the batch claim recorded the claimer %q for %s", claimer, id)
		}
	}
	for _, id := range []string{busy, discord, foreign.GetId()} {
		if state := coord.Handoff(ctx, id).State; state != authority.HandoffPending {
			t.Fatalf("the batch claim moved %s to %s", id, state)
		}
	}
}

// The reclaim settles the running handoffs of the profile and chat app whose claimer is gone: one whose session has no route and no chat
// peer waits again without a claimer, one whose session has either fails with the cut error, and a handoff of a live claimer or of another
// chat app stays running. A second reclaim finds nothing
func TestHandoffReclaimRequeuesUnsentMovesAndFailsSentOnes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	stopped, stoppedSelf := openTestStore(t, dir)
	ctx, coord := t.Context(), coordination{st}
	ids := map[string]string{}
	for _, name := range []string{"unsent", "unclaimed", "routed", "peered", "mine", "discord"} {
		ids[name] = handoffSession(t, st, "").GetId()
		platform := "telegram"
		if name == "discord" {
			platform = "discord"
		}
		handoffRequest(t, st, ids[name], platform, false, true)
	}
	for _, name := range []string{"unsent", "routed", "peered", "discord"} {
		if claimed, err := (coordination{stopped}).ClaimHandoff(ctx, ids[name]); err != nil || !claimed {
			t.Fatalf("the stopping process claimed %s: %v, %v", name, claimed, err)
		}
	}
	if claimed, err := coord.ClaimHandoff(ctx, ids["mine"]); err != nil || !claimed {
		t.Fatalf("ClaimHandoff(mine) = %v, %v", claimed, err)
	}
	fencedExec(t, st, `UPDATE sessions SET handoff_state = 'running', handoff_claimer = NULL WHERE id = ?`, ids["unclaimed"])
	if err := st.SetRoute(ctx, "telegram", "chat-key", `{"session_id": "`+ids["routed"]+`"}`); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET chat_id = 'chat-1' WHERE id = ?`, ids["peered"])
	if err := stoppedSelf.Close(); err != nil {
		t.Fatal(err)
	}
	failure := strings.Repeat("x", authority.HandoffErrorMax+20)
	reclaim := coord.ReclaimHandoffs(ctx, delegProfile, "telegram", failure)
	requeued, failed := slices.Sorted(slices.Values(reclaim.Requeued)), slices.Sorted(slices.Values(reclaim.Failed))
	wantRequeued, wantFailed := []string{ids["unsent"], ids["unclaimed"]}, []string{ids["routed"], ids["peered"]}
	slices.Sort(wantRequeued)
	slices.Sort(wantFailed)
	if !slices.Equal(requeued, wantRequeued) || !slices.Equal(failed, wantFailed) {
		t.Fatalf("ReclaimHandoffs = %+v, want requeued %v and failed %v", reclaim, wantRequeued, wantFailed)
	}
	for _, name := range []string{"unsent", "unclaimed"} {
		handoffIs(t, st, ids[name], &authority.HandoffState{State: authority.HandoffPending, Platform: "telegram"})
		if claimer := fencedText(t, st, `SELECT handoff_claimer FROM sessions WHERE id = ?`, ids[name]); claimer != "" {
			t.Fatalf("a requeued handoff kept the claimer %q", claimer)
		}
	}
	for _, name := range []string{"routed", "peered"} {
		handoffIs(t, st, ids[name], &authority.HandoffState{State: authority.HandoffFailed, Platform: "telegram",
			Error: authority.HandoffError(failure)})
	}
	for _, name := range []string{"mine", "discord"} {
		if state := coord.Handoff(ctx, ids[name]).State; state != authority.HandoffRunning {
			t.Fatalf("the reclaim moved %s to %s", name, state)
		}
	}
	if again := coord.ReclaimHandoffs(ctx, delegProfile, "telegram", "again"); len(again.Requeued) != 0 || len(again.Failed) != 0 {
		t.Fatalf("a second reclaim settled %+v", again)
	}
}

// handoffOwner adds to the session one kind of durable work that owns it, and returns the reason the settled check refuses it with
type handoffOwner struct {
	name, reason string
	seed         func(t *testing.T, st *store, session string)
}

// handoffOwners lists every kind of durable work that owns a session for the settled check
func handoffOwners() []handoffOwner {
	admission := func(status string, epoch, generation any) func(t *testing.T, st *store, session string) {
		return func(t *testing.T, st *store, session string) {
			ledgerInsert(t, st, "a-"+status, session, "[]", status, "", epoch, generation)
		}
	}
	worker := func(status string) func(t *testing.T, st *store, session string) {
		return func(t *testing.T, st *store, session string) {
			fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
				VALUES (?, ?, 'child', 1, 0, ?, 'digest')`, "w-"+status, session, status)
		}
	}
	return []handoffOwner{
		{"queued admission", fault.ReasonSessionBusy, admission("queued", nil, nil)},
		{"started admission", fault.ReasonSessionBusy, admission("started", 1, 0)},
		{"unknown admission", fault.ReasonUnknownExecution, admission("unknown", 1, 0)},
		{"registered worker", fault.ReasonSessionBusy, worker("registered")},
		{"running worker", fault.ReasonSessionBusy, worker("running")},
		{"unknown worker", fault.ReasonUnknownExecution, worker("unknown")},
		{"turn lease", fault.ReasonSessionBusy, func(t *testing.T, st *store, session string) {
			fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'turn-holder', ?, ?)`,
				session, now(), now()+300)
		}},
		{"compression lock", fault.ReasonSessionBusy, func(t *testing.T, st *store, session string) {
			fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'compress-holder', ?, ?)`,
				session, now(), now()+300)
		}},
	}
}

// handoffUnsettled fails the test unless err is the settled refusal with the reason
func handoffUnsettled(t *testing.T, err error, reason, what string) {
	t.Helper()
	var unsettled *fault.HandoffUnsettled
	if !errors.As(err, &unsettled) || unsettled.Reason != reason || !errors.Is(err, fault.ErrHandoffUnsettled) {
		t.Fatalf("%s: got %v, want the settled refusal %s", what, err, reason)
	}
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		t.Fatalf("%s: the refusal reads %+v", what, refusal)
	}
}

// Each kind of durable work refuses a settled request with its reason and arms nothing, a request without the check arms whatever owns the
// session, and the check of a claimed handoff refuses with the same reason and writes nothing
func TestHandoffSettledCheckRefusesEveryOwner(t *testing.T) {
	t.Parallel()
	for _, owner := range handoffOwners() {
		t.Run(owner.name, func(t *testing.T) {
			st, _ := openTestStore(t, t.TempDir())
			ctx, coord := t.Context(), coordination{st}
			sid := handoffSession(t, st, "").GetId()
			owner.seed(t, st, sid)
			_, err := coord.RequestHandoff(ctx, sid, "telegram", true)
			handoffUnsettled(t, err, owner.reason, "a settled request")
			handoffIs(t, st, sid, nil)
			if has, err := coord.HasPendingHandoffs(ctx, ""); err != nil || has {
				t.Fatalf("a refused request armed a handoff: %v, %v", has, err)
			}
			handoffRequest(t, st, sid, "telegram", false, true)
			if claimed, err := coord.ClaimHandoff(ctx, sid); err != nil || !claimed {
				t.Fatalf("ClaimHandoff = %v, %v", claimed, err)
			}
			handoffUnsettled(t, coord.CheckHandoffSettled(ctx, sid), owner.reason, "the check of a claimed handoff")
			handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffRunning, Platform: "telegram"})
		})
	}
}

// The settled check passes an idle session and a missing one, refuses before the in-flight check, keeps a failed handoff as it was, ignores
// settled admissions, ended executions, an expired lease, a lease of a stopped process and a lock on a session that a summary ended, and
// covers the whole runtime lineage: the compression relatives, the session a local conversation routes to and the conversation that owns
// the session
func TestHandoffSettledCheckCoversTheRuntimeLineage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	_, stoppedSelf := openTestStore(t, dir)
	ctx, coord := t.Context(), coordination{st}
	idle := handoffSession(t, st, "").GetId()
	handoffRequest(t, st, idle, "telegram", true, true)
	handoffIs(t, st, idle, &authority.HandoffState{State: authority.HandoffPending, Platform: "telegram"})
	handoffRequest(t, st, idle, "discord", true, false)
	handoffIs(t, st, idle, &authority.HandoffState{State: authority.HandoffPending, Platform: "telegram"})
	handoffRequest(t, st, "never", "telegram", true, false)
	if err := coord.CheckHandoffSettled(ctx, "never"); err != nil {
		t.Fatalf("the check of a session that does not exist = %v", err)
	}
	ledgerInsert(t, st, "a-busy", idle, "[]", "queued", "", nil, nil)
	_, err := coord.RequestHandoff(ctx, idle, "discord", true)
	handoffUnsettled(t, err, fault.ReasonSessionBusy, "a settled request while a handoff is in flight")
	handoffIs(t, st, idle, &authority.HandoffState{State: authority.HandoffPending, Platform: "telegram"})
	if failed, err := coord.FailHandoff(ctx, idle, "gave up", nil); err != nil || !failed {
		t.Fatalf("FailHandoff = %v, %v", failed, err)
	}
	_, err = coord.RequestHandoff(ctx, idle, "discord", true)
	handoffUnsettled(t, err, fault.ReasonSessionBusy, "a settled request after a failed handoff")
	handoffIs(t, st, idle, &authority.HandoffState{State: authority.HandoffFailed, Platform: "telegram", Error: "gave up"})

	quiet := handoffSession(t, st, "").GetId()
	ledgerInsert(t, st, "a-done", quiet, "[]", "terminal", "completed", 1, 0)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('w-done', ?, 'child', 1, 0, 'terminal', 'digest')`, quiet)
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'turn-holder', ?, ?)`,
		quiet, now()-600, now()-1)
	fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, ?, ?, ?)`, quiet,
		authority.LeaseHolder(stoppedSelf.Key(), "summary"), now(), now()+300)
	if err := stoppedSelf.Close(); err != nil {
		t.Fatal(err)
	}
	if err := coord.CheckHandoffSettled(ctx, quiet); err != nil {
		t.Fatalf("settled work, an expired lease and a stopped holder's lock refused the check: %v", err)
	}

	root, tip := handoffSession(t, st, "").GetId(), handoffSession(t, st, "").GetId()
	fencedExec(t, st, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, now(), sessions.EndCompression, root)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = ?, conversation_id = ?, relation = ? WHERE id = ?`, root, root,
		sessions.RelationContinuation, tip)
	fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'compress-holder', ?, ?)`, root,
		now(), now()+300)
	if err := coord.CheckHandoffSettled(ctx, root); err != nil {
		t.Fatalf("a lock on a session that a summary ended refused the check: %v", err)
	}
	ledgerInsert(t, st, "a-tip", tip, "[]", "started", "", 1, 0)
	_, err = coord.RequestHandoff(ctx, root, "telegram", true)
	handoffUnsettled(t, err, fault.ReasonSessionBusy, "work on the continuation of the session")
	handoffIs(t, st, root, nil)
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'a-tip'`)
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'turn-holder', ?, ?)`,
		root, now(), now()+300)
	handoffUnsettled(t, coord.CheckHandoffSettled(ctx, root), fault.ReasonSessionBusy, "a turn lease on the conversation of the session")

	principal := authority.PrincipalLocal.With("p")
	local := authority.LocalID(delegProfile, principal, "r-1")
	if _, err := st.Create(ctx, &sessionsv1.Session{Id: local, Profile: delegProfile, Source: "app"}); err != nil {
		t.Fatal(err)
	}
	target := handoffSession(t, st, "").GetId()
	fencedExec(t, st, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, now(), sessions.EndReset, local)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = ?, chat_id = ?,
		model_config = json_set(COALESCE(model_config, '{}'), '$.' || ?, ?) WHERE id = ?`, local, sessions.RelationFork, local, resetMarker, local,
		target)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		lineage_json, created_at) VALUES (?, ?, ?, 'r-1', 'route-1', ?, '{}', '{}', ?, ?)`, local, delegProfile, string(principal), target,
		`["`+local+`", "`+target+`"]`, now())
	unrelated := handoffSession(t, st, "").GetId()
	ledgerInsert(t, st, "a-unrelated", unrelated, "[]", "queued", "", nil, nil)
	for _, member := range []string{local, target} {
		if err := coord.CheckHandoffSettled(ctx, member); err != nil {
			t.Fatalf("work on an unrelated session refused the check of %s: %v", member, err)
		}
	}
	ledgerInsert(t, st, "a-local", local, "[]", "queued", "", nil, nil)
	handoffUnsettled(t, coord.CheckHandoffSettled(ctx, target), fault.ReasonSessionBusy, "work on the local conversation that owns the session")
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'a-local'`)
	handoffOwners()[5].seed(t, st, target)
	handoffUnsettled(t, coord.CheckHandoffSettled(ctx, local), fault.ReasonUnknownExecution,
		"work on the session the local conversation routes to")
	fencedExec(t, st, `UPDATE session_receipts SET lineage_json = ? WHERE session_id = ?`, `["`+target+`"]`, local)
	_, err = coord.RequestHandoff(ctx, local, "telegram", true)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonStorageUnavailable {
		t.Fatalf("a receipt whose lineage does not validate = %v, want storage_unavailable", err)
	}
}

// A request for a session that another live process runs is refused the way every write to it is, and nothing is armed
func TestHandoffRequestRefusesASessionAnotherProcessRuns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	ctx := t.Context()
	sid := handoffSession(t, other, "").GetId()
	if err := other.Own(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := (coordination{st}).RequestHandoff(ctx, sid, "telegram", false); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("a request for a session another process runs = %v, want *sessions.Elsewhere", err)
	}
	handoffIs(t, st, sid, nil)
	handoffRequest(t, other, sid, "telegram", false, true)
}

// A settled check that passes deletes, in its write, the locks and leases of the lineage that are no longer live, so a holder whose lease
// lapsed can no longer revive it with a refresh, and a settled request deletes them as it arms. A check that refuses rolls those
// deletions back with the rest of its write, and a lock on a session that a summary ended stays as it is (upstream _require_settled
// through require_idle, whose transcript guard deletes a stale lock or lease in the write)
func TestHandoffSettledCheckDeletesHoldsNoLongerLive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	ctx, coord := t.Context(), coordination{st}
	holds := func(session string) int {
		t.Helper()
		return readCount(t, st, `SELECT (SELECT COUNT(*) FROM compression_locks WHERE session_id = ?1) +
			(SELECT COUNT(*) FROM session_turn_leases WHERE conversation_id = ?1)`, session)
	}
	quiet := handoffSession(t, st, "").GetId()
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'lapsed-turn', ?, ?)`,
		quiet, now()-600, now()-1)
	fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, ?, ?, ?)`, quiet,
		authority.LeaseHolder(gone, "summary"), now(), now()+300)
	if err := coord.CheckHandoffSettled(ctx, quiet); err != nil {
		t.Fatalf("holds that are no longer live refused the check: %v", err)
	}
	if n := holds(quiet); n != 0 {
		t.Fatalf("the check that passed left %d holds that are no longer live", n)
	}
	leaseRefreshed(t, st.Coordination(), quiet, "lapsed-turn", authority.TurnLeaseTTL, false)

	busy := handoffSession(t, st, "").GetId()
	fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'lapsed-summary', ?, ?)`, busy,
		now()-600, now()-1)
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'turn-holder', ?, ?)`,
		busy, now(), now()+300)
	handoffUnsettled(t, coord.CheckHandoffSettled(ctx, busy), fault.ReasonSessionBusy, "a live lease behind a lapsed lock")
	if n := holds(busy); n != 2 {
		t.Fatalf("a refused check left %d of the two holds, want both", n)
	}

	armed := handoffSession(t, st, "").GetId()
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'lapsed-turn', ?, ?)`,
		armed, now()-600, now()-1)
	handoffRequest(t, st, armed, "telegram", true, true)
	if n := holds(armed); n != 0 {
		t.Fatalf("a settled request left %d holds that are no longer live", n)
	}

	root := handoffSession(t, st, "").GetId()
	fencedExec(t, st, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, now(), sessions.EndCompression, root)
	fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'lapsed-summary', ?, ?)`, root,
		now()-600, now()-1)
	if err := coord.CheckHandoffSettled(ctx, root); err != nil {
		t.Fatalf("the check of a session that a summary ended = %v", err)
	}
	if n := holds(root); n != 1 {
		t.Fatalf("the check of a session that a summary ended left %d of its lock, want it kept", n)
	}
}

// The handoff reads and the reclaim never fail their caller: with the store unreadable the state reads as none, no handoff waits and
// nothing is reclaimed, and the handoff that a stopped process claimed stays running for the next reclaim, while HasPendingHandoffs
// returns the failure. A handoff stops counting as waiting once it is claimed, completed or failed (upstream
// test_handoff_reads_never_raise_on_a_torn_down_store, test_reclaim_stale_running_handoffs_never_raises_on_a_torn_down_store and
// test_pending_handoff_existence_tracks_lifecycle_in_its_scope)
func TestHandoffReadsAndReclaimNeverFailTheCaller(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	stopped, stoppedSelf := openTestStore(t, dir)
	ctx, coord := t.Context(), coordination{st}
	waiting := func(want bool) {
		t.Helper()
		if has, err := coord.HasPendingHandoffs(ctx, delegProfile); err != nil || has != want {
			t.Fatalf("HasPendingHandoffs = %v, %v, want %v", has, err, want)
		}
	}
	sid := handoffSession(t, st, "").GetId()
	waiting(false)
	handoffRequest(t, st, sid, "telegram", false, true)
	waiting(true)
	if claimed, err := coord.ClaimHandoff(ctx, sid); err != nil || !claimed {
		t.Fatalf("ClaimHandoff = %v, %v", claimed, err)
	}
	waiting(false)
	if err := coord.CompleteHandoff(ctx, sid); err != nil {
		t.Fatal(err)
	}
	waiting(false)
	handoffRequest(t, st, sid, "telegram", false, true)
	if failed, err := coord.FailHandoff(ctx, sid, "failed", nil); err != nil || !failed {
		t.Fatalf("FailHandoff = %v, %v", failed, err)
	}
	waiting(false)
	handoffRequest(t, st, sid, "telegram", false, true)
	if claimed, err := (coordination{stopped}).ClaimHandoff(ctx, sid); err != nil || !claimed {
		t.Fatalf("the stopping process claimed the handoff: %v, %v", claimed, err)
	}
	if err := stoppedSelf.Close(); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if state := coord.Handoff(ended, sid); state != nil {
		t.Fatalf("a failed read answered the handoff %+v", state)
	}
	if pending := coord.PendingHandoffs(ended, ""); pending != nil {
		t.Fatalf("a failed read listed the waiting handoffs %+v", pending)
	}
	if reclaim := coord.ReclaimHandoffs(ended, delegProfile, "telegram", "stopped"); len(reclaim.Requeued) != 0 || len(reclaim.Failed) != 0 {
		t.Fatalf("a failed reclaim settled %+v", reclaim)
	}
	if _, err := coord.HasPendingHandoffs(ended, ""); err == nil {
		t.Fatal("a failed read answered whether a handoff waits without its failure")
	}
	handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffRunning, Platform: "telegram"})
	if reclaim := coord.ReclaimHandoffs(ctx, delegProfile, "telegram", "stopped"); !slices.Equal(reclaim.Requeued, []string{sid}) ||
		len(reclaim.Failed) != 0 {
		t.Fatalf("the reclaim after the failure settled %+v, want the handoff waiting again", reclaim)
	}
}

// Two reclaims at once, through two stores on one file, settle each running handoff of a stopped claimer exactly once between them
// (upstream test_reclaim_stale_running_handoffs_two_reclaimers_one_gets_each_row)
func TestHandoffReclaimersSettleEachRowOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	stopped, stoppedSelf := openTestStore(t, dir)
	ctx := t.Context()
	var ids []string
	for range 4 {
		sid := handoffSession(t, st, "").GetId()
		handoffRequest(t, st, sid, "telegram", false, true)
		if claimed, err := (coordination{stopped}).ClaimHandoff(ctx, sid); err != nil || !claimed {
			t.Fatalf("the stopping process claimed %s: %v, %v", sid, claimed, err)
		}
		ids = append(ids, sid)
	}
	if err := stoppedSelf.Close(); err != nil {
		t.Fatal(err)
	}
	reclaim := func(c coordination) func() (authority.HandoffReclaim, error) {
		return func() (authority.HandoffReclaim, error) {
			return c.ReclaimHandoffs(ctx, delegProfile, "telegram", "stopped"), nil
		}
	}
	settled := raced(t, reclaim(coordination{st}), reclaim(coordination{other}))
	seen := map[string]int{}
	for _, one := range settled {
		for _, id := range slices.Concat(one.Requeued, one.Failed) {
			seen[id]++
		}
	}
	for _, id := range ids {
		if seen[id] != 1 {
			t.Fatalf("the two reclaims settled %s %d times, want once: %+v", id, seen[id], settled)
		}
	}
	if len(seen) != len(ids) {
		t.Fatalf("the two reclaims settled %d handoffs, want %d: %+v", len(seen), len(ids), settled)
	}
}

// Of six claims of one handoff and of six claims of one delivery at once, through two stores on one file as two processes would make them,
// exactly one of each wins, and the delivery keeps the winner's claim with one attempt spent (upstream
// test_handoff_contested_claim_across_processes and test_delivery_contested_claim_across_processes)
func TestHandoffAndDeliveryClaimsAcrossTwoStoresHaveOneWinner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	ctx := t.Context()
	stores := []coordination{{first}, {second}}
	sid := handoffSession(t, first, "").GetId()
	handoffRequest(t, first, sid, "telegram", false, true)
	delegDispatch(t, first, delegProfile, delegUnit("d-contested", first.self()))
	delegComplete(t, first, delegProfile, "d-contested", authority.DelegationCompleted, time.Now())
	var handoffs, deliveries []func() (bool, error)
	for i := range 6 {
		c := stores[i%2]
		handoffs = append(handoffs, func() (bool, error) { return c.ClaimHandoff(ctx, sid) })
		deliveries = append(deliveries, func() (bool, error) {
			return c.ClaimDelivery(ctx, delegProfile, "d-contested", "claim-"+strconv.Itoa(i))
		})
	}
	oneWinner(t, raced(t, handoffs...))
	winner := oneWinner(t, raced(t, deliveries...))
	if row := delegRow(t, first, delegProfile, "d-contested"); row.Claim != "claim-"+strconv.Itoa(winner) || row.Attempts != 1 {
		t.Fatalf("the contested delivery reads %+v, want the claim of racer %d and one attempt", row, winner)
	}
}

// A settlement changes only a pending delivery under its claim: on a row the profile does not have, and on a delivered row whose claim
// MarkDelivered kept, every settlement answers false and writes nothing, so that claim can no longer complete it. A deferral of a claim
// whose attempt count is zero leaves it at zero. MarkDelivered checks no state, so it marks the delivery of a running unit, and answers
// false for a row the profile does not have (upstream test_delivery_claims, test_mark_delegation_delivered_stamps_once and
// test_mark_delegation_delivered_ignores_a_held_claim)
func TestDelegationSettlementsOutsideTheirState(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	settlements := func(id, claim string) map[string]func() (bool, error) {
		return map[string]func() (bool, error){
			"release": func() (bool, error) { return coord.ReleaseDelivery(ctx, delegProfile, id, claim) },
			"defer":   func() (bool, error) { return coord.DeferDelivery(ctx, delegProfile, id, claim) },
			"drop":    func() (bool, error) { return coord.DropDelivery(ctx, delegProfile, id, claim) },
			"deliver": func() (bool, error) { return coord.CompleteDelivery(ctx, delegProfile, id, claim) },
		}
	}
	for name, settle := range settlements("ghost", "c") {
		if settled, err := settle(); err != nil || settled {
			t.Fatalf("%s of a row the profile does not have = %v, %v", name, settled, err)
		}
	}
	if delegRow(t, st, delegProfile, "ghost") != nil {
		t.Fatal("a settlement of a missing row wrote one")
	}
	delegDispatch(t, st, delegProfile, delegUnit("d-marked", st.self()))
	delegComplete(t, st, delegProfile, "d-marked", authority.DelegationCompleted, time.Now())
	if claimed, err := coord.ClaimDelivery(ctx, delegProfile, "d-marked", "c"); err != nil || !claimed {
		t.Fatalf("ClaimDelivery = %v, %v", claimed, err)
	}
	if marked, err := coord.MarkDelivered(ctx, delegProfile, "d-marked"); err != nil || !marked {
		t.Fatalf("MarkDelivered = %v, %v", marked, err)
	}
	before := delegRow(t, st, delegProfile, "d-marked")
	for name, settle := range settlements("d-marked", "c") {
		if settled, err := settle(); err != nil || settled {
			t.Fatalf("%s of a delivery marked under a held claim = %v, %v", name, settled, err)
		}
	}
	if after := delegRow(t, st, delegProfile, "d-marked"); after.Delivery != authority.DeliveryDelivered || after.Claim != "c" ||
		after.Attempts != before.Attempts || !after.Updated.Equal(before.Updated) {
		t.Fatalf("settlements of a delivered row changed it from %+v to %+v", before, after)
	}
	delegDispatch(t, st, delegProfile, delegUnit("d-floor", st.self()))
	delegComplete(t, st, delegProfile, "d-floor", authority.DelegationCompleted, time.Now())
	if claimed, err := coord.ClaimDelivery(ctx, delegProfile, "d-floor", "c"); err != nil || !claimed {
		t.Fatalf("ClaimDelivery = %v, %v", claimed, err)
	}
	fencedExec(t, st, `UPDATE async_delegations SET delivery_attempts = 0 WHERE delegation_id = 'd-floor'`)
	if deferred, err := coord.DeferDelivery(ctx, delegProfile, "d-floor", "c"); err != nil || !deferred {
		t.Fatalf("DeferDelivery at zero attempts = %v, %v", deferred, err)
	}
	if row := delegRow(t, st, delegProfile, "d-floor"); row.Attempts != 0 || row.Claim != "" || row.Delivery != authority.DeliveryPending {
		t.Fatalf("a deferral at zero attempts left %+v", row)
	}
	delegDispatch(t, st, delegProfile, delegUnit("d-running", st.self()))
	if marked, err := coord.MarkDelivered(ctx, delegProfile, "d-running"); err != nil || !marked {
		t.Fatalf("MarkDelivered of a running unit = %v, %v", marked, err)
	}
	if row := delegRow(t, st, delegProfile, "d-running"); row.State != authority.DelegationRunning ||
		row.Delivery != authority.DeliveryDelivered || !delegRecent(row.Delivered) {
		t.Fatalf("a running unit marked delivered reads %+v", row)
	}
	if marked, err := coord.MarkDelivered(ctx, delegProfile, "ghost"); err != nil || marked {
		t.Fatalf("MarkDelivered of a row the profile does not have = %v, %v", marked, err)
	}
}

// A finished row without a completion time counts its age from its dispatch time: it comes first in the replay, and past the replay limit
// it is dropped like any other (upstream REPLAY_ROWS no-completion and the completed_at or dispatched_at of _replay_pending)
func TestDelegationReplayCountsAgeFromDispatchWithoutACompletion(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	old := delegUnit("d-nocomp-old", st.self())
	old.Dispatched = time.Now().Add(-49 * time.Hour)
	delegDispatch(t, st, delegProfile, old)
	delegDispatch(t, st, delegProfile, delegUnit("d-nocomp", st.self()))
	delegDispatch(t, st, delegProfile, delegUnit("d-recent", st.self()))
	for _, id := range []string{"d-nocomp-old", "d-nocomp", "d-recent"} {
		delegComplete(t, st, delegProfile, id, authority.DelegationCompleted, time.Now().Add(-10*time.Second))
	}
	fencedExec(t, st, `UPDATE async_delegations SET completed_at = NULL WHERE delegation_id IN ('d-nocomp-old', 'd-nocomp')`)
	offered, err := coord.TakeReplayable(ctx, delegProfile)
	if err != nil || !slices.Equal(delegIDs(offered), []string{"d-nocomp", "d-recent"}) {
		t.Fatalf("TakeReplayable = %v, %v, want d-nocomp then d-recent", delegIDs(offered), err)
	}
	if !offered[0].Completed.IsZero() || !delegRecent(offered[0].Dispatched.Add(time.Hour)) {
		t.Fatalf("the completion without a completion time carries %+v", offered[0])
	}
	if delivery := delegRow(t, st, delegProfile, "d-nocomp-old").Delivery; delivery != authority.DeliveryDropped {
		t.Fatalf("a completion dispatched past the replay limit without a completion time is %s, want dropped", delivery)
	}
	if delivery := delegRow(t, st, delegProfile, "d-nocomp").Delivery; delivery != authority.DeliveryPending {
		t.Fatalf("an offered completion without a completion time became %s", delivery)
	}
}

// The sweep reads its candidates again inside its write, so a row claimed or dispatched again after the caller read the owners is
// skipped, and a running row is never a candidate, an event stored on it included (upstream
// test_orphan_sweep_takes_owners_as_data_and_skips_rows_changed_since_the_read and ORPHAN_ROWS dead-running)
func TestDelegationOrphanSweepRereadsItsRowsInsideTheWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	const gone = "gone-owner"
	for _, id := range []string{"o-a", "o-b", "o-c"} {
		delegDispatch(t, st, delegProfile, delegUnit(id, gone))
		delegComplete(t, st, delegProfile, id, authority.DelegationCompleted, time.Now().Add(-10*time.Minute))
	}
	delegDispatch(t, st, delegProfile, delegUnit("o-running", gone))
	fencedExec(t, st, `UPDATE async_delegations SET event_json = '{"delegation_id": "o-running"}' WHERE delegation_id = 'o-running'`)
	fencedExec(t, st, `UPDATE async_delegations SET updated_at = ?`, now()-120)
	owners, err := coord.OrphanOwners(ctx, delegProfile, time.Time{})
	if err != nil || !slices.Equal(owners, []string{gone}) {
		t.Fatalf("OrphanOwners = %q, %v, want %q", owners, err, gone)
	}
	if candidates, err := coord.Orphans(ctx, delegProfile, time.Time{}); err != nil || len(candidates) != 3 {
		t.Fatalf("Orphans = %+v, %v, want the three finished rows", candidates, err)
	}
	if claimed, err := coord.ClaimDelivery(ctx, delegProfile, "o-b", "consumer"); err != nil || !claimed {
		t.Fatalf("ClaimDelivery = %v, %v", claimed, err)
	}
	delegDispatch(t, st, delegProfile, delegUnit("o-c", gone))
	swept, err := coord.SweepOrphans(ctx, delegProfile, authority.OrphanSweep{Dead: owners})
	if err != nil || !slices.Equal(delegIDs(swept), []string{"o-a"}) {
		t.Fatalf("SweepOrphans = %v, %v, want only the row unchanged since the read", delegIDs(swept), err)
	}
	if row := delegRow(t, st, delegProfile, "o-b"); row.Attempts != 1 || row.Claim != "consumer" || row.Delivery != authority.DeliveryPending {
		t.Fatalf("the row claimed after the read reads %+v", row)
	}
	if row := delegRow(t, st, delegProfile, "o-c"); row.State != authority.DelegationRunning || row.Delivery != authority.DeliveryPending {
		t.Fatalf("the row dispatched again after the read reads %+v", row)
	}
	if row := delegRow(t, st, delegProfile, "o-running"); row.Delivery != authority.DeliveryPending {
		t.Fatalf("the sweep touched a running row: %+v", row)
	}
}

// A row whose stored task or result is not JSON fails the read of the row as a damaged store, while the finished read answers an empty
// object for a task or a result that is not JSON and keeps the event (upstream _json_object answers {} for text it cannot decode, and
// get_delegation's json.loads raises)
func TestDelegationReadsOfStoredTextThatIsNotJSON(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-bad", st.self()))
	delegComplete(t, st, delegProfile, "d-bad", authority.DelegationError, time.Now())
	fencedExec(t, st, `UPDATE async_delegations SET task_json = 'not json', result_json = 'not json' WHERE delegation_id = 'd-bad'`)
	if row, err := coord.Delegation(ctx, delegProfile, "d-bad"); row != nil || !errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("a read of a row whose result is not JSON = %+v, %v, want the damaged store's error", row, err)
	}
	rows, err := coord.FinishedDelegations(ctx, delegProfile, authority.FinishedQuery{UISession: "ui-1"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("FinishedDelegations = %v, %v", delegRowIDs(rows), err)
	}
	delegJSON(t, rows[0].Task, `{}`, "a finished task that is not JSON")
	delegJSON(t, rows[0].Result, `{}`, "a finished result that is not JSON")
	delegJSON(t, rows[0].Event, `{"delegation_id": "d-bad", "status": "error"}`, "the event of the finished row")
}

// A ledger write behind a writer that another connection holds gives up with the store's contention error once it waited
// authority.LedgerPatience, before the store's usual write patience, and the same write lands once that writer let go (upstream
// test_ledger_writes_reach_the_writer_with_ten_second_patience)
func TestDelegationLedgerWriteGivesUpAfterTheLedgerPatience(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegRow(t, st, delegProfile, "warm")
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	held, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	dispatched := coord.DispatchDelegation(ctx, delegProfile, delegUnit("d-patient", st.self()))
	waited := time.Since(started)
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(dispatched, fault.ErrContention) {
		t.Fatalf("a ledger write behind a held writer answered %v, want the contention error", dispatched)
	}
	if waited < authority.LedgerPatience || waited >= writePatience {
		t.Fatalf("a ledger write behind a held writer waited %s, want its patience of %s and less than %s", waited, authority.LedgerPatience,
			writePatience)
	}
	if delegRow(t, st, delegProfile, "d-patient") != nil {
		t.Fatal("the write that gave up left its row")
	}
	delegDispatch(t, st, delegProfile, delegUnit("d-patient", st.self()))
}

// A ledger read that finds every reader of the store held waits for one at most authority.LedgerPatience, also when the caller's context
// has no end, and then fails with the end of that wait; the same read answers once the readers are given back (upstream
// test_ledger_reads_wait_ten_seconds_for_the_lock)
func TestDelegationLedgerReadWaitsAtMostTheLedgerPatience(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-read", st.self()))
	reader := readerOf(st)
	held := make([]*sql.Conn, 0, readPool)
	defer func() {
		for _, conn := range held {
			conn.Close()
		}
	}()
	for range readPool {
		conn, err := reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	started := time.Now()
	row, err := coord.Delegation(ctx, delegProfile, "d-read")
	waited := time.Since(started)
	if row != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a ledger read with every reader held answered %+v, %v, want the end of its wait", row, err)
	}
	if waited < authority.LedgerPatience || waited >= writePatience {
		t.Fatalf("a ledger read with every reader held waited %s, want its patience of %s and less than %s", waited,
			authority.LedgerPatience, writePatience)
	}
	for _, conn := range held {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	held = nil
	if delegRow(t, st, delegProfile, "d-read") == nil {
		t.Fatal("the read after the readers were given back found no row")
	}
}
