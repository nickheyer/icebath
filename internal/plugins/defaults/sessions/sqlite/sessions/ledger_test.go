package sessions

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Execution, secret, and delegation ID fixtures shared across ledger tests.
const (
	unitExecution = "exec-ledger"
	unitSecret    = "ledger-secret-0123456789abcdef"
	unitID        = "deleg-1"
)

// unitRig wires a test store, session, epoch, and execution, implementing workers.Producer to submit ledger operations sequentially.
type unitRig struct {
	t         *testing.T
	st        *store
	epoch     authority.Epoch
	session   string
	execution string
	process   workers.Process
	sequence  int64
}

// newUnitRig opens a store with a session under source and registers unitExecution.
func newUnitRig(t *testing.T, source string) *unitRig {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	session, err := st.Create(t.Context(), &sessionsv1.Session{Profile: delegProfile, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	r := &unitRig{t: t, st: st, session: session.GetId(), execution: unitExecution, process: workers.Process{Key: st.self()}}
	r.epoch = begunEpoch(t, st, "ledger")
	r.register(unitExecution)
	return r
}

func (r *unitRig) register(execution string) {
	r.t.Helper()
	if _, err := (executions{r.st}).Register(r.t.Context(), r.epoch, execution, r.session, 0, workers.KindCompute, unitSecret, false); err != nil {
		r.t.Fatalf("Register(%s) = %v", execution, err)
	}
}

// successor creates a rig for a subsequent execution registered on the same store and session.
func (r *unitRig) successor(execution string) *unitRig {
	r.t.Helper()
	next := &unitRig{t: r.t, st: r.st, epoch: r.epoch, session: r.session, execution: execution, process: r.process}
	next.register(execution)
	return next
}

func (r *unitRig) at(sequence int64) workers.Ident {
	return workers.Ident{Epoch: r.epoch, Execution: r.execution, Session: r.session, Sequence: sequence}
}

// Persist submits operation at the next unused sequence number.
func (r *unitRig) Persist(_ context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	return r.raw(r.at(r.sequence+1), operation, payload)
}

func (r *unitRig) raw(at workers.Ident, operation string, payload json.RawMessage) (json.RawMessage, error) {
	answer, err := (executions{r.st}).Ledger(r.t.Context(), at, r.process, operation, payload)
	if err == nil && at.Execution == r.execution && at.Sequence > r.sequence {
		r.sequence = at.Sequence
	}
	return answer, err
}

func (r *unitRig) send(sequence int64, operation string, v any) (json.RawMessage, error) {
	r.t.Helper()
	return r.raw(r.at(sequence), operation, unitPayload(r.t, v))
}

func (r *unitRig) sent(sequence int64, operation string, v any) string {
	r.t.Helper()
	answer, err := r.send(sequence, operation, v)
	if err != nil {
		r.t.Fatalf("%s at %d: %v", operation, sequence, err)
	}
	return string(answer)
}

func (r *unitRig) refused(reason string, sequence int64, operation string, v any) {
	r.t.Helper()
	answer, err := r.send(sequence, operation, v)
	refusedWith(r.t, err, reason, operation+" at "+strconv.FormatInt(sequence, 10)+" returned "+string(answer))
}

func (r *unitRig) dispatch(id string) workers.Dispatch {
	return workers.Dispatch{ID: id, Task: map[string]any{"goal": "inert"}, Dispatched: 1700000000.5, Parent: r.session}
}

func (r *unitRig) event(id string, overrides map[string]any) map[string]any {
	event := map[string]any{"type": workers.CompletionEventType, "delegation_id": id, "parent_session_id": r.session, "session_key": "",
		"origin_ui_session_id": "", "origin_session_id": "", "status": "completed", "completed_at": 1700000100.25, "summary": "durable"}
	for key, value := range overrides {
		event[key] = value
	}
	return event
}

func (r *unitRig) completion(id string) workers.Completion {
	return workers.Completion{Event: r.event(id, nil), Result: map[string]any{"summary": "durable"}}
}

func (r *unitRig) view(id string) workers.DelegationView {
	r.t.Helper()
	view, err := workers.ReadDelegation(r.t.Context(), r, id)
	if err != nil {
		r.t.Fatalf("ReadDelegation(%s) = %v", id, err)
	}
	return view
}

func (r *unitRig) deliver(verb func(context.Context, workers.Producer, workers.Claim) (bool, error), id, token string) bool {
	r.t.Helper()
	done, err := verb(r.t.Context(), r, workers.Claim{ID: id, Token: token})
	if err != nil {
		r.t.Fatalf("delivery verb(%s, %s) = %v", id, token, err)
	}
	return done
}

func (r *unitRig) pending(id string) (map[string]any, error) {
	raw, err := (executions{r.st}).PendingEvent(r.t.Context(), r.execution, r.session, id)
	if err != nil {
		return nil, err
	}
	return workers.DecodeEvent(raw)
}

func (r *unitRig) finish() {
	r.t.Helper()
	at := r.at(r.sequence + 1)
	if _, err := r.st.receipt(r.t.Context(), at, workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		r.t.Fatalf("execution.finish: %v", err)
	}
	r.sequence = at.Sequence
}

func (r *unitRig) lastSequence() string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = ?`, r.execution)
}

func (r *unitRig) updated(id string) float64 {
	r.t.Helper()
	db, done, err := r.st.read(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	defer done()
	var at float64
	if err := db.QueryRowContext(r.t.Context(), `SELECT updated_at FROM async_delegations WHERE delegation_id = ?`, id).Scan(&at); err != nil {
		r.t.Fatalf("reading updated_at for %s: %v", id, err)
	}
	return at
}

func unitPayload(t *testing.T, v any) json.RawMessage {
	t.Helper()
	text, err := authority.CanonicalObject(workers.DelegationPayload(v))
	if err != nil {
		t.Fatalf("canonicalizing payload %v: %v", v, err)
	}
	return json.RawMessage(text)
}

func unitJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestWorkerLedgerRunsTheLifecycleOfADelegation(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	ctx := t.Context()
	if err := workers.DispatchDelegation(ctx, r, r.dispatch(unitID)); err != nil {
		t.Fatalf("DispatchDelegation() = %v", err)
	}
	view := r.view(unitID)
	if view.ID != unitID || view.Key != "" || view.State != authority.DelegationRunning || view.Dispatched != 1700000000.5 ||
		view.Completed != nil || view.Delivery != authority.DeliveryPending || view.Attempts != 0 || view.Origin != "" || view.Result != nil {
		t.Fatalf("running delegation view = %+v", view)
	}
	row := delegRow(t, r.st, delegProfile, unitID)
	if row == nil || row.State != authority.DelegationRunning || row.Owner != r.process.Key || row.Execution != unitExecution ||
		row.Parent != r.session || row.Profile != delegProfile {
		t.Fatalf("owner row = %+v", row)
	}
	delegJSON(t, row.Task, `{"goal": "inert"}`, "stored task")
	if r.deliver(workers.ClaimDelegationDelivery, unitID, "early") {
		t.Error("claimed a running delegation")
	}
	if event, err := r.pending(unitID); err != nil || event != nil {
		t.Errorf("PendingEvent() before completion = %v, %v, want nil, nil", event, err)
	}
	if err := workers.CompleteDelegation(ctx, r, r.completion(unitID)); err != nil {
		t.Fatalf("CompleteDelegation() = %v", err)
	}
	event, err := r.pending(unitID)
	if err != nil {
		t.Fatalf("PendingEvent() = %v", err)
	}
	delegJSON(t, event, unitJSON(t, r.event(unitID, nil)), "pending event")
	view = r.view(unitID)
	if view.State != authority.DelegationCompleted || view.Completed == nil || *view.Completed != 1700000100.25 {
		t.Fatalf("completed delegation view = %+v", view)
	}
	delegJSON(t, view.Result, `{"summary": "durable"}`, "read result")
	row = delegRow(t, r.st, delegProfile, unitID)
	if row.State != authority.DelegationCompleted {
		t.Fatalf("owner row state = %s, want completed", row.State)
	}
	delegJSON(t, row.Result, `{"summary": "durable"}`, "stored result")
	if !r.deliver(workers.ClaimDelegationDelivery, unitID, "first") {
		t.Fatal("failed to claim pending delivery")
	}
	if r.deliver(workers.AckDelegationDelivery, unitID, "foreign") {
		t.Error("foreign token acknowledged delivery")
	}
	if !r.deliver(workers.AckDelegationDelivery, unitID, "first") {
		t.Fatal("claim failed to acknowledge delivery")
	}
	if event, err := r.pending(unitID); err != nil || event != nil {
		t.Errorf("PendingEvent() after ack = %v, %v, want nil, nil", event, err)
	}
	view = r.view(unitID)
	if view.Delivery != authority.DeliveryDelivered || view.Attempts != 1 {
		t.Errorf("delivered view = %+v", view)
	}
	if row := delegRow(t, r.st, delegProfile, unitID); row.Delivery != authority.DeliveryDelivered || row.Delivered.IsZero() {
		t.Errorf("owner delivery = %s at %v", row.Delivery, row.Delivered)
	}
	if r.deliver(workers.ClaimDelegationDelivery, unitID, "late") {
		t.Error("claimed an already delivered delegation")
	}
}

func TestWorkerLedgerReplaysAnExactResendAndKeepsTheFirstCompletion(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	dispatch := r.dispatch(unitID)
	r.sent(1, workers.OpDelegationDispatch, dispatch)
	r.sent(1, workers.OpDelegationDispatch, dispatch)
	changed := dispatch
	changed.Dispatched = 1
	r.refused(fault.ReasonAdmissionConflict, 1, workers.OpDelegationDispatch, changed)
	first := r.sent(2, workers.OpDelegationRead, unitID)
	r.sent(3, workers.OpDelegationComplete, r.completion(unitID))
	if again := r.sent(2, workers.OpDelegationRead, unitID); again != first {
		t.Errorf("replayed read at 2 = %s, want %s", again, first)
	}
	view, err := workers.DecodeDelegation(json.RawMessage(r.sent(4, workers.OpDelegationRead, unitID)))
	if err != nil || view.State != authority.DelegationCompleted {
		t.Fatalf("read at 4 = %+v, %v", view, err)
	}
	overwrite := workers.Completion{Event: r.event(unitID, map[string]any{"summary": "overwrite"}), Result: map[string]any{"summary": "overwrite"}}
	r.refused(fault.ReasonAdmissionConflict, 5, workers.OpDelegationComplete, overwrite)
	delegJSON(t, r.view(unitID).Result, `{"summary": "durable"}`, "result after second completion")
}

// TestWorkerLedgerMeetsEveryFenceBeforeThePayload verifies fence checks precede object payload validation, while non-object payloads fail
// with invalid_params before fences.
func TestWorkerLedgerMeetsEveryFenceBeforeThePayload(t *testing.T) {
	t.Parallel()
	malformed := map[string]func(r *unitRig) map[string]any{
		workers.OpDelegationDispatch: func(*unitRig) map[string]any { return map[string]any{"delegation_id": unitID} },
		workers.OpDelegationComplete: func(r *unitRig) map[string]any { return map[string]any{"event": r.event(unitID, nil)} },
		workers.OpDelegationChild: func(*unitRig) map[string]any {
			return map[string]any{"delegation_id": unitID, "entry": map[string]any{"task_index": 0}, "extra": 1}
		},
		workers.OpDelegationRead:        func(*unitRig) map[string]any { return map[string]any{} },
		workers.OpDelegationUnscheduled: func(*unitRig) map[string]any { return map[string]any{"delegation_id": unitID, "extra": 1} },
	}
	for _, operation := range []string{workers.OpDelegationClaim, workers.OpDelegationAck, workers.OpDelegationDrop, workers.OpDelegationDefer,
		workers.OpDelegationRelease} {
		malformed[operation] = func(*unitRig) map[string]any { return map[string]any{"delegation_id": unitID} }
	}
	if len(malformed) != len(workers.DelegationOperations()) {
		t.Fatalf("covered %d operations, want %d", len(malformed), len(workers.DelegationOperations()))
	}
	for _, operation := range workers.DelegationOperations() {
		t.Run(operation, func(t *testing.T) {
			r := newUnitRig(t, "app")
			r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
			payload := unitPayload(t, workers.Raw{Value: malformed[operation](r)})
			fenced := map[string]workers.Ident{
				fault.ReasonStaleEpoch:        {Epoch: r.epoch + 1, Execution: unitExecution, Session: r.session, Sequence: 2},
				fault.ReasonStaleGeneration:   {Epoch: r.epoch, Execution: unitExecution, Session: r.session, Generation: 1, Sequence: 2},
				fault.ReasonNotFound:          {Epoch: r.epoch, Execution: "exec-unknown", Session: r.session, Sequence: 1},
				fault.ReasonAdmissionConflict: r.at(1),
			}
			for reason, at := range fenced {
				_, err := r.raw(at, operation, payload)
				refusedWith(t, err, reason, "malformed payload vs "+reason+" fence")
			}
			_, err := r.raw(r.at(3), operation, payload)
			refusedWith(t, err, fault.ReasonInvalidParams, "malformed payload past next sequence")
			_, err = r.raw(r.at(2), operation, payload)
			if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "" || refusal.Detail != "" {
				t.Fatalf("malformed payload at sequence 2 = %v, want bare invalid_params", err)
			}
			if view := r.view(unitID); view.State != authority.DelegationRunning || r.sequence != 2 {
				t.Errorf("refused payload consumed sequence: read ran at %d with %+v", r.sequence, view)
			}
			stale := workers.Ident{Epoch: r.epoch + 1, Execution: unitExecution, Session: r.session, Sequence: 3}
			for _, text := range []string{`"deleg-1"`, `null`, `7`, `["deleg-1"]`} {
				_, err := r.raw(stale, operation, json.RawMessage(text))
				refusedWith(t, err, fault.ReasonInvalidParams, "non-object payload "+text+" under stale epoch")
			}
		})
	}
}

func TestWorkerLedgerChecksTheProcessBeforeAnythingElse(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	dispatch := unitPayload(t, r.dispatch(unitID))
	stored, err := r.raw(r.at(1), workers.OpDelegationDispatch, dispatch)
	if err != nil {
		t.Fatal(err)
	}
	other := unitPayload(t, workers.Raw{Value: map[string]any{"other": 1}})
	good := r.process
	for _, bad := range []workers.Process{{Key: ""}, {Key: strings.Repeat("k", workers.LedgerTextMax+1)}, {Key: good.Key, Refused: "refused"}} {
		r.process = bad
		for what, call := range map[string]func() error{
			"exact replay":  func() error { _, err := r.raw(r.at(1), workers.OpDelegationDispatch, dispatch); return err },
			"used sequence": func() error { _, err := r.raw(r.at(1), workers.OpDelegationDispatch, other); return err },
			"stale epoch": func() error {
				_, err := r.raw(workers.Ident{Epoch: r.epoch + 1, Execution: unitExecution, Session: r.session, Sequence: 2},
					workers.OpDelegationRead, unitPayload(t, unitID))
				return err
			},
			"stale generation": func() error {
				_, err := r.raw(workers.Ident{Epoch: r.epoch, Execution: unitExecution, Session: r.session, Generation: 1, Sequence: 2},
					workers.OpDelegationRead, unitPayload(t, unitID))
				return err
			},
			"unknown execution": func() error {
				_, err := r.raw(workers.Ident{Epoch: r.epoch, Execution: "exec-unknown", Session: r.session, Sequence: 2},
					workers.OpDelegationRead, unitPayload(t, unitID))
				return err
			},
		} {
			refusedWith(t, call(), fault.ReasonInvalidParams, what+" with invalid process "+bad.Key)
		}
	}
	r.process = good
	for _, execution := range []string{"", strings.Repeat("x", workers.LedgerTextMax+1)} {
		_, err := r.raw(workers.Ident{Epoch: r.epoch, Execution: execution, Session: r.session, Sequence: 2}, workers.OpDelegationRead,
			unitPayload(t, unitID))
		refusedWith(t, err, fault.ReasonInvalidParams, "execution id length "+strconv.Itoa(len(execution)))
	}
	_, err = r.raw(workers.Ident{Epoch: r.epoch, Execution: strings.Repeat("x", workers.LedgerTextMax), Session: r.session, Sequence: 2},
		workers.OpDelegationRead, unitPayload(t, unitID))
	refusedWith(t, err, fault.ReasonNotFound, "unknown 512-char execution id")
	for _, process := range []workers.Process{{Key: "4242-other-key"}, {Key: good.Key, Refused: fault.ReasonWorkerNotLive},
		{Key: good.Key, Refused: fault.ReasonPermissionDenied}} {
		r.process = process
		answer, err := r.raw(r.at(1), workers.OpDelegationDispatch, dispatch)
		if err != nil || string(answer) != string(stored) {
			t.Errorf("replay under %+v = %s, %v, want %s", process, answer, err, stored)
		}
	}
	if last := r.lastSequence(); last != "1" {
		t.Errorf("last_sequence = %s, want 1", last)
	}
}

func TestWorkerLedgerDispatchChecksTheSessionAndTheRoute(t *testing.T) {
	t.Parallel()
	for _, surface := range workers.UndeliveredSurfaces() {
		r := newUnitRig(t, surface)
		r.refused(fault.ReasonUnsupportedProducer, 1, workers.OpDelegationDispatch, r.dispatch(unitID))
		if row := delegRow(t, r.st, delegProfile, unitID); row != nil {
			t.Errorf("dispatch from %s stored %+v", surface, row)
		}
	}
	r := newUnitRig(t, "app")
	fencedExec(t, r.st, `UPDATE sessions SET session_key = 'key-1' WHERE id = ?`, r.session)
	keyed := r.dispatch(unitID)
	keyed.Key = "key-1"
	for _, edit := range []func(*workers.Dispatch){
		func(d *workers.Dispatch) { d.Key = "" },
		func(d *workers.Dispatch) { d.Parent = "other" },
		func(d *workers.Dispatch) { d.OriginUI = "other" },
		func(d *workers.Dispatch) { d.Origin = "other" },
	} {
		foreign := keyed
		edit(&foreign)
		r.refused(fault.ReasonPermissionDenied, 1, workers.OpDelegationDispatch, foreign)
	}
	wire := workers.Raw{Value: keyed.Payload()}
	for what, edit := range map[string]func(map[string]any){
		"empty id":                  func(p map[string]any) { p["delegation_id"] = "" },
		"id over 512 chars":         func(p map[string]any) { p["delegation_id"] = strings.Repeat("x", workers.LedgerTextMax+1) },
		"negative dispatched_at":    func(p map[string]any) { p["dispatched_at"] = -1 },
		"boolean dispatched_at":     func(p map[string]any) { p["dispatched_at"] = true },
		"array task":                func(p map[string]any) { p["task"] = []any{"goal"} },
		"unknown task key":          func(p map[string]any) { p["task"] = map[string]any{"unknown": 1} },
		"missing origin_session_id": func(p map[string]any) { delete(p, "origin_session_id") },
		"extra payload key":         func(p map[string]any) { p["extra"] = 1 },
		"non-string parent":         func(p map[string]any) { p["parent_session_id"] = 7 },
		"string dispatched_at":      func(p map[string]any) { p["dispatched_at"] = "soon" },
	} {
		payload := map[string]any{}
		for key, value := range wire.Value.(map[string]any) {
			payload[key] = value
		}
		edit(payload)
		answer, err := r.raw(r.at(1), workers.OpDelegationDispatch, unitPayload(t, workers.Raw{Value: payload}))
		want := fault.ReasonInvalidParams
		if what == "non-string parent" {
			want = fault.ReasonPermissionDenied
		}
		refusedWith(t, err, want, what+" returned "+string(answer))
	}
	keyed.Origin = r.session
	r.sent(1, workers.OpDelegationDispatch, keyed)
	again := keyed
	again.Dispatched = 2
	r.refused(fault.ReasonAdmissionConflict, 2, workers.OpDelegationDispatch, again)
	view := r.view(unitID)
	if view.Key != "key-1" || view.Origin != r.session {
		t.Errorf("view key=%q origin=%q, want key-1, %q", view.Key, view.Origin, r.session)
	}
	if row := delegRow(t, r.st, delegProfile, unitID); row.SessionKey != "key-1" || row.OriginSession != r.session || row.UISession != "" {
		t.Errorf("owner row = %+v", row)
	}
}

func TestWorkerLedgerRaisesTheProbeAfterTheDuplicateCheck(t *testing.T) {
	t.Parallel()
	for _, verdict := range []string{fault.ReasonPermissionDenied, fault.ReasonWorkerNotLive} {
		t.Run(verdict, func(t *testing.T) {
			r := newUnitRig(t, "app")
			owner := r.process.Key
			r.process.Refused = verdict
			r.refused(verdict, 1, workers.OpDelegationDispatch, r.dispatch(unitID))
			if row := delegRow(t, r.st, delegProfile, unitID); row != nil {
				t.Fatalf("refused process still inserted row: %+v", row)
			}
			r.process.Refused = ""
			r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
			r.process.Refused = verdict
			r.refused(fault.ReasonAdmissionConflict, 2, workers.OpDelegationDispatch, r.dispatch(unitID))
			r.process = workers.Process{Key: "4242-another-key", Refused: verdict}
			r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
			if row := delegRow(t, r.st, delegProfile, unitID); row.Owner != owner || row.Execution != unitExecution {
				t.Errorf("row owner=%q execution=%q, want %q, %q", row.Owner, row.Execution, owner, unitExecution)
			}
		})
	}
}

func TestWorkerLedgerRowsBelongToTheirExecutionAndProfile(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	r.finish()
	next := r.successor("exec-2")
	next.refused(fault.ReasonPermissionDenied, 1, workers.OpDelegationRead, unitID)
	next.refused(fault.ReasonPermissionDenied, 1, workers.OpDelegationDispatch, next.dispatch(unitID))
	next.refused(fault.ReasonNotFound, 1, workers.OpDelegationRead, "deleg-missing")
	_, err := next.pending(unitID)
	refusedWith(t, err, fault.ReasonPermissionDenied, "pending event for another execution")
	_, err = next.pending("")
	refusedWith(t, err, fault.ReasonInvalidParams, "pending event for empty id")
	delegDispatch(t, r.st, delegProfile, authority.DelegationDispatch{ID: "deleg-owner", SessionKey: "route", Dispatched: time.Now()})
	next.refused(fault.ReasonPermissionDenied, 1, workers.OpDelegationRead, "deleg-owner")
	next.refused(fault.ReasonPermissionDenied, 1, workers.OpDelegationDispatch, next.dispatch("deleg-owner"))
	delegDispatch(t, r.st, "other", authority.DelegationDispatch{ID: "deleg-other", Parent: r.session, Dispatched: time.Now()})
	next.refused(fault.ReasonNotFound, 1, workers.OpDelegationRead, "deleg-other")
	next.refused(fault.ReasonAdmissionConflict, 1, workers.OpDelegationDispatch, next.dispatch("deleg-other"))
	_, err = next.pending("deleg-other")
	refusedWith(t, err, fault.ReasonNotFound, "pending event for cross-profile delegation")
	next.sent(1, workers.OpDelegationDispatch, next.dispatch("deleg-2"))
	if view := next.view("deleg-2"); view.State != authority.DelegationRunning {
		t.Errorf("successor dispatch view = %+v", view)
	}
}

func TestWorkerLedgerCompletionChecksItsPayloadThenTheRouteThenTheState(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	for what, payload := range map[string]map[string]any{
		"status done":           {"event": r.event(unitID, map[string]any{"status": "done"}), "result": map[string]any{}},
		"status success":        {"event": r.event(unitID, map[string]any{"status": "success"}), "result": map[string]any{}},
		"array result":          {"event": r.event(unitID, nil), "result": []any{"x"}},
		"string event":          {"event": "event", "result": map[string]any{}},
		"wrong event type":      {"event": r.event(unitID, map[string]any{"type": "other"}), "result": map[string]any{}},
		"unknown event key":     {"event": r.event(unitID, map[string]any{"unknown": 1}), "result": map[string]any{}},
		"delivery dropped":      {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": "dropped"},
		"delivery Delivered":    {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": "Delivered"},
		"empty delivery":        {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": ""},
		"null delivery":         {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": nil},
		"numeric delivery":      {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": 1},
		"missing result":        {"event": r.event(unitID, nil)},
		"empty id":              {"event": r.event("", nil), "result": map[string]any{}},
		"null completed_at":     {"event": r.event(unitID, map[string]any{"completed_at": nil}), "result": map[string]any{}},
		"negative completed_at": {"event": r.event(unitID, map[string]any{"completed_at": -1}), "result": map[string]any{}},
		"string completed_at":   {"event": r.event(unitID, map[string]any{"completed_at": "soon"}), "result": map[string]any{}},
	} {
		answer, err := r.send(2, workers.OpDelegationComplete, workers.Raw{Value: payload})
		refusedWith(t, err, fault.ReasonInvalidParams, what+" returned "+string(answer))
	}
	r.refused(fault.ReasonNotFound, 2, workers.OpDelegationComplete, workers.Completion{Event: r.event("deleg-missing", nil),
		Result: map[string]any{}})
	for key := range authority.DelegationRouteKeys() {
		r.refused(fault.ReasonPermissionDenied, 2, workers.OpDelegationComplete, workers.Completion{
			Event: r.event(unitID, map[string]any{key: "foreign"}), Result: map[string]any{}})
	}
	r.refused(fault.ReasonPermissionDenied, 2, workers.OpDelegationComplete, workers.Completion{
		Event: r.event(unitID, map[string]any{"completed_at": "soon", "origin_session_id": "x"}), Result: map[string]any{}})
	if view := r.view(unitID); view.State != authority.DelegationRunning {
		t.Fatalf("refused completion changed state to %s", view.State)
	}
	event := r.event(unitID, map[string]any{"results": []any{"a", "b"}})
	result := map[string]any{"items": []any{"a", "b"}}
	place := r.sequence + 1
	r.sent(place, workers.OpDelegationComplete, workers.Completion{Event: event, Result: result})
	r.sent(place, workers.OpDelegationComplete, workers.Raw{Value: map[string]any{"event": event, "result": result}})
	r.refused(fault.ReasonAdmissionConflict, place, workers.OpDelegationComplete, workers.Completion{Event: event, Result: result,
		Delivery: authority.DeliveryDelivered})
	pending, err := r.pending(unitID)
	if err != nil {
		t.Fatal(err)
	}
	delegJSON(t, pending, unitJSON(t, event), "pending event")
	delegJSON(t, r.view(unitID).Result, `{"items": ["a", "b"]}`, "stored result")
}

func TestWorkerLedgerDeliveredCompletionIsNeverOffered(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	for id, delivery := range map[string]any{"deleg-delivered": "delivered", "deleg-pending": "pending", "deleg-absent": nil} {
		r.sent(r.sequence+1, workers.OpDelegationDispatch, r.dispatch(id))
		payload := map[string]any{"event": r.event(id, nil), "result": map[string]any{"summary": "waiting"}}
		if delivery != nil {
			payload["delivery"] = delivery
		}
		r.sent(r.sequence+1, workers.OpDelegationComplete, workers.Raw{Value: payload})
		want := authority.DeliveryPending
		if delivery == "delivered" {
			want = authority.DeliveryDelivered
		}
		view := r.view(id)
		if view.State != authority.DelegationCompleted || view.Delivery != want {
			t.Errorf("%s view = %+v, want delivery %s", id, view, want)
		}
		event, err := r.pending(id)
		if err != nil || (event == nil) != (want == authority.DeliveryDelivered) {
			t.Errorf("PendingEvent(%s) = %v, %v", id, event, err)
		}
		if claimed := r.deliver(workers.ClaimDelegationDelivery, id, "late"); claimed != (want == authority.DeliveryPending) {
			t.Errorf("Claim(%s) = %v", id, claimed)
		}
	}
}

func TestWorkerLedgerChildrenKeepOneEntryPerIndex(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	ctx := t.Context()
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	child := func(entry map[string]any) error {
		return workers.RecordDelegationChild(ctx, r, workers.ChildEntry{ID: unitID, Entry: entry})
	}
	for _, entry := range []map[string]any{{"task_index": 1, "summary": "a"}, {"task_index": 0, "summary": "b"}, {"task_index": 1, "summary": "c"}} {
		if err := child(entry); err != nil {
			t.Fatalf("child(%v): %v", entry, err)
		}
	}
	delegJSON(t, r.view(unitID).Result, `{"results": [{"task_index": 0, "summary": "b"}, {"task_index": 1, "summary": "c"}], "partial": true}`,
		"partial result")
	for _, entry := range []map[string]any{{"task_index": -1}, {"task_index": true}, {"task_index": 1.5}, {"task_index": "1"}, {}} {
		refusedWith(t, child(entry), fault.ReasonInvalidParams, "entry "+unitJSON(t, entry))
	}
	r.refused(fault.ReasonInvalidParams, r.sequence+1, workers.OpDelegationChild,
		workers.Raw{Value: map[string]any{"delegation_id": unitID, "entry": []any{"task_index"}}})
	refusedWith(t, workers.WithdrawDelegation(ctx, r, unitID), fault.ReasonAdmissionConflict, "withdraw with partial result")
	if err := workers.CompleteDelegation(ctx, r, r.completion(unitID)); err != nil {
		t.Fatal(err)
	}
	before := r.updated(unitID)
	if err := child(map[string]any{"task_index": 2, "summary": "late"}); err != nil {
		t.Fatalf("late child entry: %v", err)
	}
	delegJSON(t, r.view(unitID).Result, `{"summary": "durable"}`, "result after late entry")
	if after := r.updated(unitID); after != before {
		t.Errorf("late child entry updated timestamp from %v to %v", before, after)
	}
}

func TestWorkerLedgerWithdrawsOnlyAnUntouchedRunningDelegation(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	ctx := t.Context()
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	if err := workers.WithdrawDelegation(ctx, r, unitID); err != nil {
		t.Fatalf("WithdrawDelegation() = %v", err)
	}
	if row := delegRow(t, r.st, delegProfile, unitID); row != nil {
		t.Fatalf("withdrawn row still present: %+v", row)
	}
	r.refused(fault.ReasonNotFound, r.sequence+1, workers.OpDelegationRead, unitID)
	r.sent(r.sequence+1, workers.OpDelegationDispatch, r.dispatch("deleg-2"))
	if err := workers.CompleteDelegation(ctx, r, r.completion("deleg-2")); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, workers.WithdrawDelegation(ctx, r, "deleg-2"), fault.ReasonAdmissionConflict, "withdraw completed delegation")
}

func TestWorkerLedgerClaimsAPendingDeliveryOnce(t *testing.T) {
	t.Parallel()
	completed := func(t *testing.T) *unitRig {
		r := newUnitRig(t, "app")
		r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
		r.sent(2, workers.OpDelegationComplete, r.completion(unitID))
		return r
	}
	t.Run("finished", func(t *testing.T) {
		r := newUnitRig(t, "app")
		r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
		delegComplete(t, r.st, delegProfile, unitID, authority.DelegationStalling, time.Now())
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "t") {
			t.Error("finished non-completed delegation rejected delivery claim")
		}
	})
	t.Run("tokens", func(t *testing.T) {
		r := completed(t)
		r.refused(fault.ReasonNotFound, 3, workers.OpDelegationClaim, workers.Claim{ID: "deleg-missing", Token: ""})
		r.refused(fault.ReasonInvalidParams, 3, workers.OpDelegationClaim, workers.Claim{ID: unitID, Token: ""})
		r.refused(fault.ReasonInvalidParams, 3, workers.OpDelegationClaim,
			workers.Claim{ID: strings.Repeat("x", workers.LedgerTextMax+1), Token: "t"})
		r.refused(fault.ReasonInvalidParams, 3, workers.OpDelegationClaim,
			workers.Raw{Value: map[string]any{"delegation_id": unitID, "claim_id": strings.Repeat("t", workers.LedgerTextMax+1)}})
		for _, operation := range []string{workers.OpDelegationAck, workers.OpDelegationDrop, workers.OpDelegationDefer,
			workers.OpDelegationRelease} {
			r.refused(fault.ReasonInvalidParams, 3, operation, workers.Claim{ID: unitID, Token: ""})
		}
	})
	t.Run("live", func(t *testing.T) {
		r := completed(t)
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "a") || r.deliver(workers.ClaimDelegationDelivery, unitID, "b") ||
			r.deliver(workers.AckDelegationDelivery, unitID, "b") {
			t.Fatal("live claim failed to block competing claimant")
		}
		if view := r.view(unitID); view.Attempts != 1 {
			t.Errorf("attempts = %d, want 1", view.Attempts)
		}
	})
	t.Run("stale", func(t *testing.T) {
		r := completed(t)
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "a") {
			t.Fatal("initial claim failed")
		}
		age := func(seconds float64) {
			fencedExec(t, r.st, `UPDATE async_delegations SET delivery_claimed_at = ? WHERE delegation_id = ?`, now()-seconds, unitID)
		}
		age(authority.DelegationClaimStale.Seconds() - 30)
		if r.deliver(workers.ClaimDelegationDelivery, unitID, "b") {
			t.Fatal("reclaimed unexpired delivery claim")
		}
		age(authority.DelegationClaimStale.Seconds() + 1)
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "b") {
			t.Fatal("stale delivery claim blocked replacement claimant")
		}
		if r.deliver(workers.AckDelegationDelivery, unitID, "a") {
			t.Error("stale claim token acknowledged delivery")
		}
		if view := r.view(unitID); view.Attempts != 2 {
			t.Errorf("attempts = %d, want 2", view.Attempts)
		}
	})
	t.Run("defer and release", func(t *testing.T) {
		r := completed(t)
		for index := range 3 {
			token := "c" + strconv.Itoa(index)
			if !r.deliver(workers.ClaimDelegationDelivery, unitID, token) || !r.deliver(workers.DeferDelegationDelivery, unitID, token) {
				t.Fatalf("claim/defer failed for %s", token)
			}
		}
		if view := r.view(unitID); view.Attempts != 0 {
			t.Fatalf("defer left attempts=%d, want 0", view.Attempts)
		}
		if r.deliver(workers.DeferDelegationDelivery, unitID, "c0") {
			t.Error("defer succeeded for released claim token")
		}
		for index := range authority.DelegationMaxDeliveries - 1 {
			token := "r" + strconv.Itoa(index)
			if !r.deliver(workers.ClaimDelegationDelivery, unitID, token) || !r.deliver(workers.ReleaseDelegationDelivery, unitID, token) {
				t.Fatalf("claim/release failed for %s", token)
			}
			if view := r.view(unitID); view.Delivery != authority.DeliveryPending {
				t.Fatalf("release %d dropped delivery prematurely", index)
			}
		}
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "last") || r.deliver(workers.ReleaseDelegationDelivery, unitID, "wrong") ||
			!r.deliver(workers.ReleaseDelegationDelivery, unitID, "last") {
			t.Fatal("final claim/release did not honor owning token")
		}
		view := r.view(unitID)
		if view.Delivery != authority.DeliveryDropped || view.Attempts != authority.DelegationMaxDeliveries {
			t.Errorf("exhausted delivery view = %+v", view)
		}
		if r.deliver(workers.ClaimDelegationDelivery, unitID, "after") {
			t.Error("claimed a dropped delivery")
		}
	})
	t.Run("drop", func(t *testing.T) {
		r := completed(t)
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "t") || !r.deliver(workers.DropDelegationDelivery, unitID, "t") {
			t.Fatal("claim/drop failed")
		}
		if event, err := r.pending(unitID); err != nil || event != nil {
			t.Errorf("PendingEvent after drop = %v, %v, want nil, nil", event, err)
		}
		row := delegRow(t, r.st, delegProfile, unitID)
		if view := r.view(unitID); row.Delivery != authority.DeliveryDropped || view.Delivery != authority.DeliveryDropped {
			t.Errorf("dropped delivery: owner=%s worker=%s", row.Delivery, view.Delivery)
		}
	})
}

func TestWorkerLedgerMovesTheUpdatedTimeOnlyOnAWrite(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	dispatched := r.updated(unitID)
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	r.view(unitID)
	if r.updated(unitID) != dispatched {
		t.Fatal("replay or read altered updated_at")
	}
	steps := []struct {
		what  string
		write func() bool
		moves bool
	}{
		{"completion", func() bool { return workers.CompleteDelegation(t.Context(), r, r.completion(unitID)) == nil }, true},
		{"claim", func() bool { return r.deliver(workers.ClaimDelegationDelivery, unitID, "owner") }, true},
		{"foreign token release", func() bool { return !r.deliver(workers.ReleaseDelegationDelivery, unitID, "wrong") }, false},
		{"release", func() bool { return r.deliver(workers.ReleaseDelegationDelivery, unitID, "owner") }, true},
	}
	last := dispatched
	for _, step := range steps {
		if !step.write() {
			t.Fatalf("step %s failed", step.what)
		}
		updated := r.updated(unitID)
		if moved := updated > last; moved != step.moves {
			t.Errorf("%s updated timestamp from %v to %v (moved=%v, want %v)", step.what, last, updated, moved, step.moves)
		}
		last = updated
	}
}

func TestWorkerLedgerSharesTheOwnerSide(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	fencedExec(t, r.st, `UPDATE sessions SET session_key = 'route' WHERE id = ?`, r.session)
	owner := coordination{r.st}
	ctx := t.Context()
	dispatch := r.dispatch(unitID)
	dispatch.Key = "route"
	r.sent(1, workers.OpDelegationDispatch, dispatch)
	if row := delegRow(t, r.st, delegProfile, unitID); row.State != authority.DelegationRunning {
		t.Fatalf("owner state = %s, want running", row.State)
	}
	if r.deliver(workers.ClaimDelegationDelivery, unitID, "early") {
		t.Error("claimed a running delegation")
	}
	r.sent(r.sequence+1, workers.OpDelegationComplete, workers.Completion{Event: r.event(unitID, map[string]any{"session_key": "route"}),
		Result: map[string]any{"summary": "durable"}})
	row := delegRow(t, r.st, delegProfile, unitID)
	if row.State != authority.DelegationCompleted {
		t.Fatalf("owner state = %s, want completed", row.State)
	}
	delegJSON(t, row.Result, `{"summary": "durable"}`, "owner result")
	if !r.deliver(workers.ClaimDelegationDelivery, unitID, "worker") {
		t.Fatal("worker failed to claim delivery")
	}
	if released, err := owner.ReleaseDelivery(ctx, delegProfile, unitID, "worker"); err != nil || !released {
		t.Fatalf("owner.ReleaseDelivery = %v, %v", released, err)
	}
	if claimed, err := owner.ClaimDelivery(ctx, delegProfile, unitID, "coordinator"); err != nil || !claimed {
		t.Fatalf("owner.ClaimDelivery = %v, %v", claimed, err)
	}
	if !r.deliver(workers.AckDelegationDelivery, unitID, "coordinator") {
		t.Fatal("worker failed to ack coordinator claim")
	}
	if row := delegRow(t, r.st, delegProfile, unitID); row.Delivery != authority.DeliveryDelivered {
		t.Errorf("owner delivery = %s, want delivered", row.Delivery)
	}
}

// TestWorkerLedgerSplitSurrogatePairIsAnotherDispatch verifies that split surrogate pairs stay escaped as distinct UTF-8 JSON dispatches
// that decode back to the astral codepoint.
func TestWorkerLedgerSplitSurrogatePairIsAnotherDispatch(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	split, combined := r.dispatch(unitID), r.dispatch(unitID)
	split.Task = map[string]any{"context": "\xed\xa0\xbd\xed\xb9\x82"}
	combined.Task = map[string]any{"context": "\U0001f642"}
	r.sent(1, workers.OpDelegationDispatch, split)
	r.sent(1, workers.OpDelegationDispatch, split)
	r.refused(fault.ReasonAdmissionConflict, 1, workers.OpDelegationDispatch, combined)
	// Encoded JSON surrogate escapes using ASCII 92 for backslashes.
	escaped := strings.ReplaceAll(`{"context":"%ud83d%ude42"}`, "%", string(rune(92)))
	if stored := fencedText(t, r.st, `SELECT task_json FROM async_delegations WHERE delegation_id = ?`, unitID); stored != escaped {
		t.Errorf("stored task JSON = %s, want %s", stored, escaped)
	}
	row := delegRow(t, r.st, delegProfile, unitID)
	task, ok := row.Task.(*jsonx.Object)
	if !ok || task.Value("context") != "\U0001f642" {
		t.Errorf("decoded stored task = %v", row.Task)
	}
	if view := r.view(unitID); view.State != authority.DelegationRunning {
		t.Errorf("dispatch view = %+v", view)
	}
}

func TestWorkerLedgerRunsOnlyTheLedgerFamily(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	for _, operation := range slices.Concat(workers.PersistOperations(), []string{workers.OpChildReserve, "delegation.unknown"}) {
		_, err := r.raw(r.at(1), operation, json.RawMessage(`{}`))
		refusedWith(t, err, fault.ReasonInvalidParams, "operation "+operation)
	}
	if last := r.lastSequence(); last != "0" {
		t.Errorf("last_sequence = %s, want 0", last)
	}
}
