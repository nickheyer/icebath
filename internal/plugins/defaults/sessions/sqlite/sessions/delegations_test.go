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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// delegProfile is the default profile created by openTestStore for ledger tests.
const delegProfile = "default"

// delegUnit returns a unit dispatched an hour ago with standard route keys and task payload.
func delegUnit(id, owner string) authority.DelegationDispatch {
	return authority.DelegationDispatch{ID: id, SessionKey: "route-1", UISession: "ui-1", Parent: "parent-1", OriginSession: "origin-1",
		Dispatched: time.Now().Add(-time.Hour), Owner: owner, Task: map[string]any{"goal": "g"}}
}

// delegDispatch records a dispatch in the profile and fails the test on error.
func delegDispatch(t *testing.T, st *store, profile string, dispatch authority.DelegationDispatch) {
	t.Helper()
	if err := (coordination{st}).DispatchDelegation(t.Context(), profile, dispatch); err != nil {
		t.Fatalf("DispatchDelegation(%s): %v", dispatch.ID, err)
	}
}

// delegComplete records unit completion with the given state and time and fails the test on error.
func delegComplete(t *testing.T, st *store, profile, id string, state authority.DelegationState, at time.Time) {
	t.Helper()
	err := (coordination{st}).CompleteDelegation(t.Context(), profile, authority.DelegationCompletion{ID: id, State: state, Completed: at,
		Event: map[string]any{"delegation_id": id, "status": string(state)}, Result: map[string]any{"status": string(state)}})
	if err != nil {
		t.Fatalf("CompleteDelegation(%s): %v", id, err)
	}
}

// delegRow returns the unit row in the profile, or nil if absent, failing the test on read error.
func delegRow(t *testing.T, st *store, profile, id string) *authority.Delegation {
	t.Helper()
	row, err := (coordination{st}).Delegation(t.Context(), profile, id)
	if err != nil {
		t.Fatalf("Delegation(%s): %v", id, err)
	}
	return row
}

// delegIDs returns completion IDs in order.
func delegIDs(completions []authority.PendingCompletion) []string {
	out := []string{}
	for _, completion := range completions {
		out = append(out, completion.ID)
	}
	return out
}

// delegRowIDs returns row IDs in order.
func delegRowIDs(rows []authority.Delegation) []string {
	out := []string{}
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

// delegRecent reports whether t is set, within the last minute, and not in the future.
func delegRecent(at time.Time) bool {
	return !at.IsZero() && time.Since(at) < time.Minute && !at.After(time.Now().Add(time.Millisecond))
}

// delegRefused fails the test unless err is an invalid_params refusal for field.
func delegRefused(t *testing.T, err error, field, what string) {
	t.Helper()
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != field {
		t.Fatalf("%s: got %v, want invalid_params for %s", what, err, field)
	}
}

// delegJSON fails the test unless got matches want when decoded as JSON.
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

// Dispatch records a running row stamped now, resets reused IDs, defaults zero dispatch times to store time, deletes regardless of state,
// and validates before writing.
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
		t.Fatalf("dispatch stamped %s instead of the write time", row.Updated)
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
		t.Fatalf("reused ID left %+v", replaced)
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
	delegRefused(t, coord.DispatchDelegation(ctx, delegProfile, nan), "task", "a dispatch with a non-JSON task")
	nan = delegUnit("d-3", self)
	nan.Record = jsonx.NewObject("cost", math.Inf(1))
	delegRefused(t, coord.DispatchDelegation(ctx, delegProfile, nan), "record", "a dispatch with a non-JSON record")
	if delegRow(t, st, delegProfile, "d-3") != nil {
		t.Fatal("a refused dispatch wrote its row")
	}
}

// Delegation IDs are unique across profiles, each profile sees only its own rows, moves reassign profiles, and clearing a deleted profile removes only its rows.
func TestDelegationIDsAreOneRowAcrossProfiles(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-shared", st.self()))
	err := coord.DispatchDelegation(ctx, "other", delegUnit("d-shared", st.self()))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "delegation_id" {
		t.Fatalf("dispatching another profile's id = %v, want admission_conflict for delegation_id", err)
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
		t.Fatalf("moved row = %+v", after)
	}
	if profiles, err := coord.DelegationProfiles(ctx); err != nil || !slices.Equal(profiles, []string{"renamed"}) {
		t.Fatalf("DelegationProfiles after the move = %v, %v", profiles, err)
	}
	_, err = coord.MoveDelegations(ctx, "renamed", "")
	delegRefused(t, err, "profile", "a move to an empty profile")
	delegDispatch(t, st, delegProfile, delegUnit("d-saved", st.self()))
	if err := st.write(ctx, func(tx *sql.Tx) error { return clearDelegations(ctx, tx, "renamed") }); err != nil {
		t.Fatal(err)
	}
	if profiles, err := coord.DelegationProfiles(ctx); err != nil || !slices.Equal(profiles, []string{delegProfile}) {
		t.Fatalf("clearing a removed profile left profiles %v, %v", profiles, err)
	}
}

// Completion records state, timestamps, event, result, and delivery, skips missing rows, excludes delivered items from replay, and validates before writing.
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
	delegRefused(t, coord.CompleteDelegation(ctx, delegProfile, bad), "result", "a completion with a non-JSON result")
	if row := delegRow(t, st, delegProfile, "d-2"); row.State != authority.DelegationError {
		t.Fatalf("a refused completion wrote %s", row.State)
	}
}

// Finished child entries replace matching task_index items while running, reset non-object results to partial, skip missing rows, and require non-nil entry.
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
		{"task_index": 1.0, "status": "error"}], "partial": true}`, "numeric index matching existing entry")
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

// Recovery atomically applies subagent recoveries and expected-version delegation updates, skips stale rows, and validates before writing.
func TestDelegationRecoveryWritesOnlyUnchangedRows(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	for _, id := range []string{"d-saved", "d-moved", "d-promised"} {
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
		Owner: "gone-owner", Document: jsonx.NewObject("unit_id", "d-saved")}}}
	recovered, err := coord.RecoverDelegations(ctx, delegProfile, []authority.DelegationRecovery{recovery("d-saved", ""),
		recovery("d-moved", ""), recovery("d-promised", authority.DeliveryDelivered)}, subagents, nil)
	if err != nil || recovered != 2 {
		t.Fatalf("RecoverDelegations wrote %d rows: %v, want 2", recovered, err)
	}
	saved := delegRow(t, st, delegProfile, "d-saved")
	if saved.State != authority.DelegationUnknown || saved.Delivery != authority.DeliveryPending || !delegRecent(saved.Completed) ||
		!saved.Updated.After(read["d-saved"].Updated) {
		t.Fatalf("the recovered row is %+v", saved)
	}
	delegJSON(t, saved.Result, `{"status": "unknown"}`, "the recovered result")
	if state := delegRow(t, st, delegProfile, "d-moved").State; state != authority.DelegationRunning {
		t.Fatalf("a row that moved since the read became %s", state)
	}
	if delivery := delegRow(t, st, delegProfile, "d-promised").Delivery; delivery != authority.DeliveryDelivered {
		t.Fatalf("a delivered recovery stored the delivery %s", delivery)
	}
	if state := fencedText(t, st, `SELECT state FROM resumable_subagents WHERE subagent_id = 'sub-1'`); state != string(authority.SubagentResumable) {
		t.Fatalf("the subagent recovery in the same write left the record %s", state)
	}
	if recovered, err := coord.RecoverDelegations(ctx, delegProfile, []authority.DelegationRecovery{recovery("d-saved", "")}, nil, nil); err != nil ||
		recovered != 0 {
		t.Fatalf("recovering a row that left the expected state wrote %d: %v", recovered, err)
	}
	_, err = coord.RecoverDelegations(ctx, delegProfile, []authority.DelegationRecovery{recovery("d-moved", authority.DeliveryDropped)}, nil, nil)
	delegRefused(t, err, "delivery", "a recovery recorded as dropped")
	_, err = coord.RecoverDelegations(ctx, delegProfile, []authority.DelegationRecovery{{ID: ""}}, nil, nil)
	delegRefused(t, err, "delegation_id", "a recovery without an id")
}

// Replay lists pending finished rows with events in completion order without changing delivery state, and drops stale entries past the replay limit.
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
		t.Fatalf("offered completion = %+v", offered[0])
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

// Orphan sweep selects unclaimed idle pending rows that are lost or have gone/empty owners, drops expired or exhausted entries, and matches OrphanOffers.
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
		t.Fatalf("candidates = %+v", candidates)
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
		t.Fatalf("sweeping at the store clock took %v, %v", delegIDs(clocked), err)
	}
}

// Delivery claims acquire pending or stale-claimed rows, enforce claim ownership on defer/release/drop/complete, ignore missing rows, and serialize concurrent claims.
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
	// done returns whether a settlement modified the row and fails the test on error.
	done := func(changed bool, err error) bool {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	if !claim("d-claim", "c1") || claim("d-claim", "c2") {
		t.Fatal("active claim failed to block second claimant")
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
		t.Fatalf("delivered completion = %+v", row)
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
		t.Fatalf("taken-over claim = %+v", row)
	}
	if !claim("d-drop", "c") || !done(coord.DropDelivery(ctx, delegProfile, "d-drop", "c")) {
		t.Fatal("DropDelivery under the claim did nothing")
	}
	if row := delegRow(t, st, delegProfile, "d-drop"); row.Delivery != authority.DeliveryDropped || row.Claim != "" {
		t.Fatalf("dropped delivery = %+v", row)
	}
	fencedExec(t, st, `UPDATE async_delegations SET delivery_attempts = ? WHERE delegation_id = 'd-cap'`, authority.DelegationMaxDeliveries-1)
	if !claim("d-cap", "last") || !done(coord.ReleaseDelivery(ctx, delegProfile, "d-cap", "last")) {
		t.Fatal("the release of the last attempt did nothing")
	}
	if row := delegRow(t, st, delegProfile, "d-cap"); row.Delivery != authority.DeliveryDropped || row.Claim != "" ||
		row.Attempts != authority.DelegationMaxDeliveries {
		t.Fatalf("release after last attempt = %+v", row)
	}
	if !claim("d-mark", "locked") {
		t.Fatal("the claim before the mark failed")
	}
	if marked, err := coord.MarkDelivered(ctx, delegProfile, "d-mark"); err != nil || !marked {
		t.Fatalf("MarkDelivered = %v, %v", marked, err)
	}
	if row := delegRow(t, st, delegProfile, "d-mark"); row.Delivery != authority.DeliveryDelivered || row.Claim != "locked" ||
		!delegRecent(row.Delivered) {
		t.Fatalf("marked delivery = %+v", row)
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

// Reopening restores eligible delivered completions to pending, drops exhausted or expired rows, returns nil otherwise, and matches AdmittedCompletion without writing.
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
		t.Fatalf("reading an admitted completion wrote %s", delivery)
	}
	reopened, err := coord.ReopenCompletion(ctx, delegProfile, "d-reopen")
	if err != nil || reopened == nil || reopened.ID != admitted.ID || !jsonx.Equal(reopened.Event, admitted.Event) ||
		!reopened.Completed.Equal(admitted.Completed) || !reopened.Dispatched.Equal(admitted.Dispatched) {
		t.Fatalf("ReopenCompletion = %+v, %v, want %+v", reopened, err, admitted)
	}
	if row := delegRow(t, st, delegProfile, "d-reopen"); row.Delivery != authority.DeliveryPending || !row.Delivered.IsZero() {
		t.Fatalf("reopened completion = %+v", row)
	}
	deliver("d-spent", time.Now(), authority.DelegationMaxDeliveries)
	deliver("d-old", time.Now().Add(-49*time.Hour), 1)
	for _, id := range []string{"d-spent", "d-old"} {
		if admitted, err := coord.AdmittedCompletion(ctx, delegProfile, id); err != nil || admitted != nil {
			t.Fatalf("AdmittedCompletion(%s) = %+v, %v, want nil", id, admitted, err)
		}
		if delivery := delegRow(t, st, delegProfile, id).Delivery; delivery != authority.DeliveryDelivered {
			t.Fatalf("reading %s wrote %s", id, delivery)
		}
		if reopened, err := coord.ReopenCompletion(ctx, delegProfile, id); err != nil || reopened != nil {
			t.Fatalf("ReopenCompletion(%s) = %+v, %v, want nil", id, reopened, err)
		}
		if delivery := delegRow(t, st, delegProfile, id).Delivery; delivery != authority.DeliveryDropped {
			t.Fatalf("reopening %s left %s, want dropped", id, delivery)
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

// Pruning removes expired delivered rows, trims finished rows above the terminal cap (delivered first, then oldest), and preserves running rows.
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
	for id, want := range map[string]bool{"d-stale": false, "d-live": true, newest: false, "d-tAa": false, "d-tAb": true} {
		if (delegRow(t, st, delegProfile, id) != nil) != want {
			t.Fatalf("after the prune %s retained is %v, want %v", id, !want, want)
		}
	}
	if count := readCount(t, st, `SELECT COUNT(*) FROM async_delegations WHERE profile = ? AND state <> 'running'`, delegProfile); count !=
		authority.DelegationMaxTerminal {
		t.Fatalf("the prune retained %d finished rows, want %d", count, authority.DelegationMaxTerminal)
	}
	delegRefused(t, coord.PruneDelegations(ctx, ""), "profile", "a prune without a profile")
}

// delegOwed inserts a subagent record referencing unit with automatic resume metadata.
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

// Units referenced by active subagent children are exempt from retention and terminal-cap pruning, though still subject to the pending cap.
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
	for _, id := range []string{"u-due", "u-gave-up", "u-free", "u-expired"} {
		delivered(id, aged)
	}
	delegOwed(t, st, "c-due", "u-due", "resumable", true, "")
	delegOwed(t, st, "c-gave-up", "u-gave-up", "resumable", true, "r")
	delegOwed(t, st, "c-free", "u-free", "resumable", false, "")
	delegOwed(t, st, "c-expired", "u-expired", "expired", true, "")
	if err := coord.PruneDelegations(ctx, delegProfile); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"u-due": true, "u-gave-up": false, "u-free": false, "u-expired": true} {
		if (delegRow(t, st, delegProfile, id) != nil) != want {
			t.Fatalf("after the retention %s retained is %v, want %v", id, !want, want)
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
		t.Fatalf("terminal cap included protected units: %d rows left, want %d", count, authority.DelegationMaxTerminal+2)
	}
	delivered("u-extra", base+float64(authority.DelegationMaxTerminal))
	if err := coord.PruneDelegations(ctx, delegProfile); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"u-Aa": false, "u-Ab": true, "u-extra": true, "u-due": true, "u-expired": true} {
		if (delegRow(t, st, delegProfile, id) != nil) != want {
			t.Fatalf("after the terminal cap %s retained is %v, want %v", id, !want, want)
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
		t.Fatal("pending cap did not delete oldest protected unit")
	}
}

// FinishedDelegations returns matching rows within the window newest-first with JSON objects, capped at Limit, or empty when no selector is set.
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
		t.Fatalf("finished row = %+v", rows[1])
	}
	if limited, err := coord.FinishedDelegations(ctx, delegProfile, authority.FinishedQuery{UISession: "ui-x", Limit: 1}); err != nil ||
		!slices.Equal(delegRowIDs(limited), []string{"d-f1"}) {
		t.Fatalf("limiting to 1 read %v, %v", delegRowIDs(limited), err)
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
	delegJSON(t, rows[0].Result, `{}`, "a finished row with a non-object result")
}

// Revision and forget compare updated_at timestamps for optimistic concurrency and advance updated_at even past future timestamps.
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
		t.Fatal("revision did not advance updated_at")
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
	delegRefused(t, err, "record", "a non-JSON record")
	if forgotten, err := coord.ForgetDelegation(ctx, delegProfile, "d-rev", read.Updated); err != nil || forgotten ||
		delegRow(t, st, delegProfile, "d-rev") == nil {
		t.Fatalf("forgetting a row that moved = %v, %v", forgotten, err)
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

// handoffRequest requests a session handoff to the chat app and fails the test unless the request answers want
func handoffRequest(t *testing.T, st *store, session, platform string, settled, want bool) {
	t.Helper()
	requested, err := (coordination{st}).RequestHandoff(t.Context(), session, platform, settled)
	if err != nil || requested != want {
		t.Fatalf("RequestHandoff(%s, %s, %v) = %v, %v, want %v", session, platform, settled, requested, err, want)
	}
}

// handoffIs asserts the session's handoff state matches want (or nil).
func handoffIs(t *testing.T, st *store, session string, want *authority.HandoffState) {
	t.Helper()
	got := (coordination{st}).Handoff(t.Context(), session)
	if (got == nil) != (want == nil) || got != nil && *got != *want {
		t.Fatalf("Handoff(%s) = %+v, want %+v", session, got, want)
	}
}

// Handoff lifecycle tests request gating, single-claimer claims, state-scoped failures, error truncation, requeuing, completion, and missing sessions.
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
		t.Fatalf("request preserved claimer %q", claimer)
	}
	if claimed, err := coord.ClaimHandoff(ctx, sid); err != nil || !claimed {
		t.Fatalf("ClaimHandoff after a failure = %v, %v", claimed, err)
	}
	if err := coord.ReturnHandoff(ctx, sid); err != nil {
		t.Fatal(err)
	}
	handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffPending, Platform: "telegram"})
	if claimer := fencedText(t, st, `SELECT handoff_claimer FROM sessions WHERE id = ?`, sid); claimer != "" {
		t.Fatalf("requeue preserved claimer %q", claimer)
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
		t.Fatalf("claiming a missing session = %v, %v", claimed, err)
	}
	if failed, err := coord.FailHandoff(ctx, "never", "nope", nil); err != nil || failed {
		t.Fatalf("failing a missing session = %v, %v", failed, err)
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

// Pending handoffs are ordered oldest first, and concurrent claims admit at most one winner per round.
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

// Batch claiming acquires pending handoffs for the profile and platform oldest first, skipping live foreign owners and other platforms or profiles.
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

// Handoff reclaim requeues unrouted stale handoffs, fails routed or peered handoffs with a truncated error, preserves live or other-platform handoffs, and is idempotent.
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
			t.Fatalf("requeued handoff preserved claimer %q", claimer)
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

// handoffOwner attaches durable work to a session and returns the expected unsettled refusal reason.
type handoffOwner struct {
	name, reason string
	seed         func(t *testing.T, st *store, session string)
}

// handoffOwners returns all durable work kinds tested by settled checks.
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
		t.Fatalf("%s: refusal = %+v", what, refusal)
	}
}

// Settled handoff checks refuse active durable work without modifying state, while non-settled requests still arm.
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
			handoffUnsettled(t, coord.CheckHandoffSettled(ctx, sid), owner.reason, "checking a claimed handoff")
			handoffIs(t, st, sid, &authority.HandoffState{State: authority.HandoffRunning, Platform: "telegram"})
		})
	}
}

// Settled checks allow idle or missing sessions, ignore finished/expired/dead work, preserve failed handoffs, and traverse full runtime lineage.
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
		t.Fatalf("checking a missing session = %v", err)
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
	handoffUnsettled(t, err, fault.ReasonSessionBusy, "work on the session's continuation")
	handoffIs(t, st, root, nil)
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'a-tip'`)
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'turn-holder', ?, ?)`,
		root, now(), now()+300)
	handoffUnsettled(t, coord.CheckHandoffSettled(ctx, root), fault.ReasonSessionBusy, "a turn lease on the session's conversation")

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
			t.Fatalf("work on an unrelated session refused checking %s: %v", member, err)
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
		t.Fatalf("a receipt with an invalid lineage = %v, want storage_unavailable", err)
	}
}

// Requests targeting sessions owned by another live process fail with *sessions.Elsewhere without arming a handoff.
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

// Passing settled checks prune expired lineage locks and leases in the same transaction (rolling back on refusal), while keeping locks on compacted roots.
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
		t.Fatalf("expired locks and leases refused the check: %v", err)
	}
	if n := holds(quiet); n != 0 {
		t.Fatalf("passing check left %d expired locks or leases", n)
	}
	leaseRefreshed(t, st.Coordination(), quiet, "lapsed-turn", authority.TurnLeaseTTL, false)

	busy := handoffSession(t, st, "").GetId()
	fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'lapsed-summary', ?, ?)`, busy,
		now()-600, now()-1)
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'turn-holder', ?, ?)`,
		busy, now(), now()+300)
	handoffUnsettled(t, coord.CheckHandoffSettled(ctx, busy), fault.ReasonSessionBusy, "a live lease behind a lapsed lock")
	if n := holds(busy); n != 2 {
		t.Fatalf("refused check removed locks or leases: got %d, want 2", n)
	}

	armed := handoffSession(t, st, "").GetId()
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'lapsed-turn', ?, ?)`,
		armed, now()-600, now()-1)
	handoffRequest(t, st, armed, "telegram", true, true)
	if n := holds(armed); n != 0 {
		t.Fatalf("settled request left %d expired locks or leases", n)
	}

	root := handoffSession(t, st, "").GetId()
	fencedExec(t, st, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, now(), sessions.EndCompression, root)
	fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'lapsed-summary', ?, ?)`, root,
		now()-600, now()-1)
	if err := coord.CheckHandoffSettled(ctx, root); err != nil {
		t.Fatalf("checking a session that a summary ended = %v", err)
	}
	if n := holds(root); n != 1 {
		t.Fatalf("compacted root lock count = %d, want 1", n)
	}
}

// Handoff reads and reclaims degrade gracefully on a closed store without mutating state, while HasPendingHandoffs returns errors and tracks pending states only.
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

// Concurrent reclaims across two stores claim each stale handoff exactly once.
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

// Concurrent cross-process handoff and delivery claims yield one winner each, storing one attempt for the winning delivery claim.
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
		t.Fatalf("contested delivery = %+v, want claim of racer %d and one attempt", row, winner)
	}
}

// Delivery settlements modify only matching claimed pending rows. MarkDelivered ignores state and claims, and missing rows return false without writes.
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
		t.Fatal("settling a missing row wrote a row")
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
			t.Fatalf("%s of delivery marked under active claim = %v, %v", name, settled, err)
		}
	}
	if after := delegRow(t, st, delegProfile, "d-marked"); after.Delivery != authority.DeliveryDelivered || after.Claim != "c" ||
		after.Attempts != before.Attempts || !after.Updated.Equal(before.Updated) {
		t.Fatalf("settling a delivered row changed it from %+v to %+v", before, after)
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
		t.Fatalf("MarkDelivered on a running unit = %v, %v", marked, err)
	}
	if row := delegRow(t, st, delegProfile, "d-running"); row.State != authority.DelegationRunning ||
		row.Delivery != authority.DeliveryDelivered || !delegRecent(row.Delivered) {
		t.Fatalf("running unit marked delivered = %+v", row)
	}
	if marked, err := coord.MarkDelivered(ctx, delegProfile, "ghost"); err != nil || marked {
		t.Fatalf("MarkDelivered on a row the profile does not have = %v, %v", marked, err)
	}
}

// Finished rows missing completed_at fall back to dispatched_at for replay ordering and TTL expiration.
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
		t.Fatalf("completion without completed_at = %+v", offered[0])
	}
	if delivery := delegRow(t, st, delegProfile, "d-nocomp-old").Delivery; delivery != authority.DeliveryDropped {
		t.Fatalf("a completion dispatched past the replay limit without a completion time is %s, want dropped", delivery)
	}
	if delivery := delegRow(t, st, delegProfile, "d-nocomp").Delivery; delivery != authority.DeliveryPending {
		t.Fatalf("an offered completion without a completion time became %s", delivery)
	}
}

// SweepOrphans rechecks candidates inside the write transaction, skipping claimed, re-dispatched, or running rows.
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
		t.Fatalf("row claimed after read = %+v", row)
	}
	if row := delegRow(t, st, delegProfile, "o-c"); row.State != authority.DelegationRunning || row.Delivery != authority.DeliveryPending {
		t.Fatalf("row re-dispatched after read = %+v", row)
	}
	if row := delegRow(t, st, delegProfile, "o-running"); row.Delivery != authority.DeliveryPending {
		t.Fatalf("the sweep touched a running row: %+v", row)
	}
}

// Invalid JSON in task or result causes Delegation to return ErrCorrupt, while FinishedDelegations substitutes {} and preserves the event.
func TestDelegationReadsOfStoredTextThatIsNotJSON(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, coord := t.Context(), coordination{st}
	delegDispatch(t, st, delegProfile, delegUnit("d-bad", st.self()))
	delegComplete(t, st, delegProfile, "d-bad", authority.DelegationError, time.Now())
	fencedExec(t, st, `UPDATE async_delegations SET task_json = 'not json', result_json = 'not json' WHERE delegation_id = 'd-bad'`)
	if row, err := coord.Delegation(ctx, delegProfile, "d-bad"); row != nil || !errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("reading a row with non-JSON result = %+v, %v, want the damaged store's error", row, err)
	}
	rows, err := coord.FinishedDelegations(ctx, delegProfile, authority.FinishedQuery{UISession: "ui-1"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("FinishedDelegations = %v, %v", delegRowIDs(rows), err)
	}
	delegJSON(t, rows[0].Task, `{}`, "a finished task that is not JSON")
	delegJSON(t, rows[0].Result, `{}`, "a finished result that is not JSON")
	delegJSON(t, rows[0].Event, `{"delegation_id": "d-bad", "status": "error"}`, "the finished row's event")
}

// Contended ledger writes time out after authority.LedgerPatience with ErrContention and succeed once the external writer releases the lock.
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
		t.Fatalf("ledger write behind a locked writer returned %v, want contention error", dispatched)
	}
	if waited < authority.LedgerPatience || waited >= writePatience {
		t.Fatalf("ledger write behind a locked writer waited %s, want >= %s and < %s", waited, authority.LedgerPatience,
			writePatience)
	}
	if delegRow(t, st, delegProfile, "d-patient") != nil {
		t.Fatal("the write that gave up left its row")
	}
	delegDispatch(t, st, delegProfile, delegUnit("d-patient", st.self()))
}

// Contended ledger reads wait up to authority.LedgerPatience before timing out, then succeed once reader connections close.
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
		t.Fatalf("ledger read while all readers are locked returned %+v, %v, want timeout", row, err)
	}
	if waited < authority.LedgerPatience || waited >= writePatience {
		t.Fatalf("ledger read while all readers are locked waited %s, want >= %s and < %s", waited,
			authority.LedgerPatience, writePatience)
	}
	for _, conn := range held {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	held = nil
	if delegRow(t, st, delegProfile, "d-read") == nil {
		t.Fatal("read after readers were closed found zero rows")
	}
}
