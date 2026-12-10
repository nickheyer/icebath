package sessions

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The execution the ledger cases register, the secret it proves itself with and the delegation id the cases dispatch
const (
	unitExecution = "exec-ledger"
	unitSecret    = "ledger-secret-0123456789abcdef"
	unitID        = "deleg-1"
)

// unitRig is a store with a session on a surface, a live epoch of this process and an execution registered on the session at generation
// 0. As a workers.Producer it sends each ledger operation of the typed verbs at the next free place of the stream of the execution, with
// the process of the rig
type unitRig struct {
	t         *testing.T
	st        *store
	epoch     authority.Epoch
	session   string
	execution string
	process   workers.Process
	sequence  int64
}

// newUnitRig opens a store with a session of the default profile from the source and registers unitExecution on it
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

// register registers the execution on the session of the rig at generation 0 and fails the test when the registration fails
func (r *unitRig) register(execution string) {
	r.t.Helper()
	if _, err := (executions{r.st}).Register(r.t.Context(), r.epoch, execution, r.session, 0, workers.KindCompute, unitSecret, false); err != nil {
		r.t.Fatalf("Register(%s) = %v", execution, err)
	}
}

// successor returns a rig on the same store and session for another execution, registered once the execution of the rig ended
func (r *unitRig) successor(execution string) *unitRig {
	r.t.Helper()
	next := &unitRig{t: r.t, st: r.st, epoch: r.epoch, session: r.session, execution: execution, process: r.process}
	next.register(execution)
	return next
}

// at returns the place of the write at the sequence on the stream of the execution of the rig
func (r *unitRig) at(sequence int64) workers.Ident {
	return workers.Ident{Epoch: r.epoch, Execution: r.execution, Session: r.session, Sequence: sequence}
}

// Persist sends the operation at the next free place of the stream, which a typed verb of the ledger calls
func (r *unitRig) Persist(_ context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	return r.raw(r.at(r.sequence+1), operation, payload)
}

// raw sends the payload text of the operation at at with the process of the rig, and moves the next free place past at when it landed
func (r *unitRig) raw(at workers.Ident, operation string, payload json.RawMessage) (json.RawMessage, error) {
	answer, err := (executions{r.st}).Ledger(r.t.Context(), at, r.process, operation, payload)
	if err == nil && at.Execution == r.execution && at.Sequence > r.sequence {
		r.sequence = at.Sequence
	}
	return answer, err
}

// send sends the payload v stands for, as workers.DelegationPayload maps it, as the operation at the sequence
func (r *unitRig) send(sequence int64, operation string, v any) (json.RawMessage, error) {
	r.t.Helper()
	return r.raw(r.at(sequence), operation, unitPayload(r.t, v))
}

// sent sends like send and fails the test unless the write landed, and returns its answer
func (r *unitRig) sent(sequence int64, operation string, v any) string {
	r.t.Helper()
	answer, err := r.send(sequence, operation, v)
	if err != nil {
		r.t.Fatalf("%s at %d: %v", operation, sequence, err)
	}
	return string(answer)
}

// refused sends like send and fails the test unless the write is refused with the reason
func (r *unitRig) refused(reason string, sequence int64, operation string, v any) {
	r.t.Helper()
	answer, err := r.send(sequence, operation, v)
	refusedWith(r.t, err, reason, operation+" at "+strconv.FormatInt(sequence, 10)+" answered "+string(answer))
}

// dispatch returns the dispatch of the delegation with the id from the session of the rig, with an empty route and the inert task
func (r *unitRig) dispatch(id string) workers.Dispatch {
	return workers.Dispatch{ID: id, Task: map[string]any{"goal": "inert"}, Dispatched: 1700000000.5, Parent: r.session}
}

// event returns the completion event of the delegation with the id, with every key of overrides set to its value
func (r *unitRig) event(id string, overrides map[string]any) map[string]any {
	event := map[string]any{"type": workers.CompletionEventType, "delegation_id": id, "parent_session_id": r.session, "session_key": "",
		"origin_ui_session_id": "", "origin_session_id": "", "status": "completed", "completed_at": 1700000100.25, "summary": "durable"}
	for key, value := range overrides {
		event[key] = value
	}
	return event
}

// completion returns the completion of the delegation with the id and the durable result
func (r *unitRig) completion(id string) workers.Completion {
	return workers.Completion{Event: r.event(id, nil), Result: map[string]any{"summary": "durable"}}
}

// view reads the delegation through the typed verb at the next free place and fails the test when the read fails
func (r *unitRig) view(id string) workers.DelegationView {
	r.t.Helper()
	view, err := workers.ReadDelegation(r.t.Context(), r, id)
	if err != nil {
		r.t.Fatalf("ReadDelegation(%s) = %v", id, err)
	}
	return view
}

// deliver runs the delivery verb with the token on the delegation at the next free place, and fails the test when it fails
func (r *unitRig) deliver(verb func(context.Context, workers.Producer, workers.Claim) (bool, error), id, token string) bool {
	r.t.Helper()
	done, err := verb(r.t.Context(), r, workers.Claim{ID: id, Token: token})
	if err != nil {
		r.t.Fatalf("the delivery verb with %s on %s = %v", token, id, err)
	}
	return done
}

// pending returns the event PendingEvent answers for the delegation, nil for none, and the refusal it answers
func (r *unitRig) pending(id string) (map[string]any, error) {
	raw, err := (executions{r.st}).PendingEvent(r.t.Context(), r.execution, r.session, id)
	if err != nil {
		return nil, err
	}
	return workers.DecodeEvent(raw)
}

// finish ends the execution of the rig with execution.finish at the next free place
func (r *unitRig) finish() {
	r.t.Helper()
	at := r.at(r.sequence + 1)
	if _, err := r.st.receipt(r.t.Context(), at, workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		r.t.Fatalf("execution.finish: %v", err)
	}
	r.sequence = at.Sequence
}

// lastSequence returns the place the receipts of the execution of the rig reached
func (r *unitRig) lastSequence() string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = ?`, r.execution)
}

// updated returns the updated time the row of the delegation stores
func (r *unitRig) updated(id string) float64 {
	r.t.Helper()
	db, done, err := r.st.read(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	defer done()
	var at float64
	if err := db.QueryRowContext(r.t.Context(), `SELECT updated_at FROM async_delegations WHERE delegation_id = ?`, id).Scan(&at); err != nil {
		r.t.Fatalf("the updated time of %s: %v", id, err)
	}
	return at
}

// unitPayload returns the canonical text of the payload v stands for, the bytes a typed ledger verb sends
func unitPayload(t *testing.T, v any) json.RawMessage {
	t.Helper()
	text, err := authority.CanonicalObject(workers.DelegationPayload(v))
	if err != nil {
		t.Fatalf("the payload %v has no canonical form: %v", v, err)
	}
	return json.RawMessage(text)
}

// unitJSON returns the JSON text of the value for delegJSON
func unitJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A dispatch reads back as a running delegation on both sides of the ledger, owned by the process key and the execution; a running
// delegation refuses a claim and has no pending event; a completion stores the event and the result and offers the event; a claim and
// its ack deliver it once, a foreign token holds nothing, and a delivered delegation is never claimed again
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
		t.Fatalf("the view of a running delegation is %+v", view)
	}
	row := delegRow(t, r.st, delegProfile, unitID)
	if row == nil || row.State != authority.DelegationRunning || row.Owner != r.process.Key || row.Execution != unitExecution ||
		row.Parent != r.session || row.Profile != delegProfile {
		t.Fatalf("the owner side reads %+v", row)
	}
	delegJSON(t, row.Task, `{"goal": "inert"}`, "the stored task")
	if r.deliver(workers.ClaimDelegationDelivery, unitID, "early") {
		t.Error("a running delegation was claimed")
	}
	if event, err := r.pending(unitID); err != nil || event != nil {
		t.Errorf("PendingEvent() before the completion = %v, %v, want none", event, err)
	}
	if err := workers.CompleteDelegation(ctx, r, r.completion(unitID)); err != nil {
		t.Fatalf("CompleteDelegation() = %v", err)
	}
	event, err := r.pending(unitID)
	if err != nil {
		t.Fatalf("PendingEvent() = %v", err)
	}
	delegJSON(t, event, unitJSON(t, r.event(unitID, nil)), "the pending event")
	view = r.view(unitID)
	if view.State != authority.DelegationCompleted || view.Completed == nil || *view.Completed != 1700000100.25 {
		t.Fatalf("the view of a completed delegation is %+v", view)
	}
	delegJSON(t, view.Result, `{"summary": "durable"}`, "the read result")
	row = delegRow(t, r.st, delegProfile, unitID)
	if row.State != authority.DelegationCompleted {
		t.Fatalf("the owner side reads the state %s", row.State)
	}
	delegJSON(t, row.Result, `{"summary": "durable"}`, "the stored result")
	if !r.deliver(workers.ClaimDelegationDelivery, unitID, "first") {
		t.Fatal("the pending delivery was not claimed")
	}
	if r.deliver(workers.AckDelegationDelivery, unitID, "foreign") {
		t.Error("a foreign token acknowledged the delivery")
	}
	if !r.deliver(workers.AckDelegationDelivery, unitID, "first") {
		t.Fatal("the claim did not acknowledge its delivery")
	}
	if event, err := r.pending(unitID); err != nil || event != nil {
		t.Errorf("PendingEvent() after the delivery = %v, %v, want none", event, err)
	}
	view = r.view(unitID)
	if view.Delivery != authority.DeliveryDelivered || view.Attempts != 1 {
		t.Errorf("the delivered view is %+v", view)
	}
	if row := delegRow(t, r.st, delegProfile, unitID); row.Delivery != authority.DeliveryDelivered || row.Delivered.IsZero() {
		t.Errorf("the owner side reads the delivery %s at %v", row.Delivery, row.Delivered)
	}
	if r.deliver(workers.ClaimDelegationDelivery, unitID, "late") {
		t.Error("a delivered delegation was claimed")
	}
}

// An exact resend replays its receipt without judging the record again, a changed record at a used place conflicts, a read replays what
// its place saw, and the first completion wins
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
		t.Errorf("the read at 2 replayed %s, want %s", again, first)
	}
	view, err := workers.DecodeDelegation(json.RawMessage(r.sent(4, workers.OpDelegationRead, unitID)))
	if err != nil || view.State != authority.DelegationCompleted {
		t.Fatalf("the read at 4 = %+v, %v", view, err)
	}
	overwrite := workers.Completion{Event: r.event(unitID, map[string]any{"summary": "overwrite"}), Result: map[string]any{"summary": "overwrite"}}
	r.refused(fault.ReasonAdmissionConflict, 5, workers.OpDelegationComplete, overwrite)
	delegJSON(t, r.view(unitID).Result, `{"summary": "durable"}`, "the result after a second completion")
}

// On every ledger operation a payload no record can hold meets the epoch, the assignment, the replay and the sequence first, each with
// its own refusal, and is then refused with a bare invalid_params that leaves the place free. A payload that is not a JSON object is
// refused before the fences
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
		t.Fatalf("the cases cover %d operations, want %d", len(malformed), len(workers.DelegationOperations()))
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
				refusedWith(t, err, reason, "the malformed payload against the "+reason+" fence")
			}
			_, err := r.raw(r.at(3), operation, payload)
			refusedWith(t, err, fault.ReasonInvalidParams, "the malformed payload past the next place")
			_, err = r.raw(r.at(2), operation, payload)
			if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "" || refusal.Detail != "" {
				t.Fatalf("the malformed payload at the next place = %v, want the bare invalid_params", err)
			}
			if view := r.view(unitID); view.State != authority.DelegationRunning || r.sequence != 2 {
				t.Errorf("the refused payload took the place: the read landed at %d with %+v", r.sequence, view)
			}
			stale := workers.Ident{Epoch: r.epoch + 1, Execution: unitExecution, Session: r.session, Sequence: 3}
			for _, text := range []string{`"deleg-1"`, `null`, `7`, `["deleg-1"]`} {
				_, err := r.raw(stale, operation, json.RawMessage(text))
				refusedWith(t, err, fault.ReasonInvalidParams, "the payload "+text+" under a stale epoch")
			}
		})
	}
}

// The process identity is checked before the payload, the fences and the replay: a malformed key or probe verdict is invalid_params
// wherever a good identity meets a fence or a stored receipt, and so is an execution id that is not ledger text. A replay answers under
// any well formed identity, and a refused identity leaves the place where it was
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
			"the exact replay": func() error { _, err := r.raw(r.at(1), workers.OpDelegationDispatch, dispatch); return err },
			"a used place":     func() error { _, err := r.raw(r.at(1), workers.OpDelegationDispatch, other); return err },
			"a stale epoch": func() error {
				_, err := r.raw(workers.Ident{Epoch: r.epoch + 1, Execution: unitExecution, Session: r.session, Sequence: 2},
					workers.OpDelegationRead, unitPayload(t, unitID))
				return err
			},
			"another generation": func() error {
				_, err := r.raw(workers.Ident{Epoch: r.epoch, Execution: unitExecution, Session: r.session, Generation: 1, Sequence: 2},
					workers.OpDelegationRead, unitPayload(t, unitID))
				return err
			},
			"an unknown execution": func() error {
				_, err := r.raw(workers.Ident{Epoch: r.epoch, Execution: "exec-unknown", Session: r.session, Sequence: 2},
					workers.OpDelegationRead, unitPayload(t, unitID))
				return err
			},
		} {
			refusedWith(t, call(), fault.ReasonInvalidParams, what+" under the process "+bad.Key)
		}
	}
	r.process = good
	for _, execution := range []string{"", strings.Repeat("x", workers.LedgerTextMax+1)} {
		_, err := r.raw(workers.Ident{Epoch: r.epoch, Execution: execution, Session: r.session, Sequence: 2}, workers.OpDelegationRead,
			unitPayload(t, unitID))
		refusedWith(t, err, fault.ReasonInvalidParams, "the execution id of "+strconv.Itoa(len(execution))+" characters")
	}
	_, err = r.raw(workers.Ident{Epoch: r.epoch, Execution: strings.Repeat("x", workers.LedgerTextMax), Session: r.session, Sequence: 2},
		workers.OpDelegationRead, unitPayload(t, unitID))
	refusedWith(t, err, fault.ReasonNotFound, "an execution id of 512 characters that no execution has")
	for _, process := range []workers.Process{{Key: "4242-other-key"}, {Key: good.Key, Refused: fault.ReasonWorkerNotLive},
		{Key: good.Key, Refused: fault.ReasonPermissionDenied}} {
		r.process = process
		answer, err := r.raw(r.at(1), workers.OpDelegationDispatch, dispatch)
		if err != nil || string(answer) != string(stored) {
			t.Errorf("the replay under %+v = %s, %v, want %s", process, answer, err, stored)
		}
	}
	if last := r.lastSequence(); last != "1" {
		t.Errorf("the stream reached %s, want 1", last)
	}
}

// A dispatch from a surface that runs its background calls inside its turn is unsupported_producer and writes nothing. A route other than
// the session's is permission_denied, a malformed record is invalid_params, an id that exists conflicts, and the row keeps the session
// key and the origin the dispatch carried
func TestWorkerLedgerDispatchChecksTheSessionAndTheRoute(t *testing.T) {
	t.Parallel()
	for _, surface := range workers.UndeliveredSurfaces() {
		r := newUnitRig(t, surface)
		r.refused(fault.ReasonUnsupportedProducer, 1, workers.OpDelegationDispatch, r.dispatch(unitID))
		if row := delegRow(t, r.st, delegProfile, unitID); row != nil {
			t.Errorf("a dispatch from %s stored %+v", surface, row)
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
		"an empty id":                  func(p map[string]any) { p["delegation_id"] = "" },
		"an id past 512 characters":    func(p map[string]any) { p["delegation_id"] = strings.Repeat("x", workers.LedgerTextMax+1) },
		"a dispatch time below 0":      func(p map[string]any) { p["dispatched_at"] = -1 },
		"a dispatch time of true":      func(p map[string]any) { p["dispatched_at"] = true },
		"a task that is a list":        func(p map[string]any) { p["task"] = []any{"goal"} },
		"a task with an unknown key":   func(p map[string]any) { p["task"] = map[string]any{"unknown": 1} },
		"a missing key":                func(p map[string]any) { delete(p, "origin_session_id") },
		"a key past the seven":         func(p map[string]any) { p["extra"] = 1 },
		"a parent that is not text":    func(p map[string]any) { p["parent_session_id"] = 7 },
		"a dispatch time that is text": func(p map[string]any) { p["dispatched_at"] = "soon" },
	} {
		payload := map[string]any{}
		for key, value := range wire.Value.(map[string]any) {
			payload[key] = value
		}
		edit(payload)
		answer, err := r.raw(r.at(1), workers.OpDelegationDispatch, unitPayload(t, workers.Raw{Value: payload}))
		want := fault.ReasonInvalidParams
		if what == "a parent that is not text" {
			want = fault.ReasonPermissionDenied
		}
		refusedWith(t, err, want, what+" answered "+string(answer))
	}
	keyed.Origin = r.session
	r.sent(1, workers.OpDelegationDispatch, keyed)
	again := keyed
	again.Dispatched = 2
	r.refused(fault.ReasonAdmissionConflict, 2, workers.OpDelegationDispatch, again)
	view := r.view(unitID)
	if view.Key != "key-1" || view.Origin != r.session {
		t.Errorf("the view keeps the session key %q and the origin %q", view.Key, view.Origin)
	}
	if row := delegRow(t, r.st, delegProfile, unitID); row.SessionKey != "key-1" || row.OriginSession != r.session || row.UISession != "" {
		t.Errorf("the owner side keeps %+v", row)
	}
}

// A refused probe of the process is raised after the duplicate check and before the insert, an existing id answers as an existing id
// whatever the probe found, and an exact replay ignores both the verdict and the key and keeps the owner it stored
func TestWorkerLedgerRaisesTheProbeAfterTheDuplicateCheck(t *testing.T) {
	t.Parallel()
	for _, verdict := range []string{fault.ReasonPermissionDenied, fault.ReasonWorkerNotLive} {
		t.Run(verdict, func(t *testing.T) {
			r := newUnitRig(t, "app")
			owner := r.process.Key
			r.process.Refused = verdict
			r.refused(verdict, 1, workers.OpDelegationDispatch, r.dispatch(unitID))
			if row := delegRow(t, r.st, delegProfile, unitID); row != nil {
				t.Fatalf("a refused probe stored %+v", row)
			}
			r.process.Refused = ""
			r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
			r.process.Refused = verdict
			r.refused(fault.ReasonAdmissionConflict, 2, workers.OpDelegationDispatch, r.dispatch(unitID))
			r.process = workers.Process{Key: "4242-another-key", Refused: verdict}
			r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
			if row := delegRow(t, r.st, delegProfile, unitID); row.Owner != owner || row.Execution != unitExecution {
				t.Errorf("the row is owned by %q and %q, want %q and %q", row.Owner, row.Execution, owner, unitExecution)
			}
		})
	}
}

// A delegation belongs to the execution that dispatched it, to its session and to its profile: another execution of the session is
// permission_denied on it, also for the pending event, a row the owner side dispatched belongs to no execution, and a row of another
// profile is out of sight, while its id stays taken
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
	refusedWith(t, err, fault.ReasonPermissionDenied, "the pending event of another execution")
	_, err = next.pending("")
	refusedWith(t, err, fault.ReasonInvalidParams, "the pending event of an empty id")
	delegDispatch(t, r.st, delegProfile, authority.DelegationDispatch{ID: "deleg-owner", SessionKey: "route", Dispatched: time.Now()})
	next.refused(fault.ReasonPermissionDenied, 1, workers.OpDelegationRead, "deleg-owner")
	next.refused(fault.ReasonPermissionDenied, 1, workers.OpDelegationDispatch, next.dispatch("deleg-owner"))
	delegDispatch(t, r.st, "other", authority.DelegationDispatch{ID: "deleg-other", Parent: r.session, Dispatched: time.Now()})
	next.refused(fault.ReasonNotFound, 1, workers.OpDelegationRead, "deleg-other")
	next.refused(fault.ReasonAdmissionConflict, 1, workers.OpDelegationDispatch, next.dispatch("deleg-other"))
	_, err = next.pending("deleg-other")
	refusedWith(t, err, fault.ReasonNotFound, "the pending event of a row of another profile")
	next.sent(1, workers.OpDelegationDispatch, next.dispatch("deleg-2"))
	if view := next.view("deleg-2"); view.State != authority.DelegationRunning {
		t.Errorf("the successor reads its own dispatch as %+v", view)
	}
}

// A completion checks its payload first, then the ownership by the id of its event, then the route, then the completion time and then
// the state. The documents are stored as their JSON form, the record and the two-key wire payload are one operation, and a delivered
// completion is another
func TestWorkerLedgerCompletionChecksItsPayloadThenTheRouteThenTheState(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	for what, payload := range map[string]map[string]any{
		"the status done":           {"event": r.event(unitID, map[string]any{"status": "done"}), "result": map[string]any{}},
		"the status success":        {"event": r.event(unitID, map[string]any{"status": "success"}), "result": map[string]any{}},
		"a result that is a list":   {"event": r.event(unitID, nil), "result": []any{"x"}},
		"an event that is text":     {"event": "event", "result": map[string]any{}},
		"another type":              {"event": r.event(unitID, map[string]any{"type": "other"}), "result": map[string]any{}},
		"an unknown event key":      {"event": r.event(unitID, map[string]any{"unknown": 1}), "result": map[string]any{}},
		"the delivery dropped":      {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": "dropped"},
		"the delivery Delivered":    {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": "Delivered"},
		"an empty delivery":         {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": ""},
		"a null delivery":           {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": nil},
		"a delivery of 1":           {"event": r.event(unitID, nil), "result": map[string]any{}, "delivery": 1},
		"a missing result":          {"event": r.event(unitID, nil)},
		"an empty id":               {"event": r.event("", nil), "result": map[string]any{}},
		"no completion time":        {"event": r.event(unitID, map[string]any{"completed_at": nil}), "result": map[string]any{}},
		"a completion time below 0": {"event": r.event(unitID, map[string]any{"completed_at": -1}), "result": map[string]any{}},
		"a completion time of text": {"event": r.event(unitID, map[string]any{"completed_at": "soon"}), "result": map[string]any{}},
	} {
		answer, err := r.send(2, workers.OpDelegationComplete, workers.Raw{Value: payload})
		refusedWith(t, err, fault.ReasonInvalidParams, what+" answered "+string(answer))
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
		t.Fatalf("a refused completion moved the delegation to %s", view.State)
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
	delegJSON(t, pending, unitJSON(t, event), "the pending event")
	delegJSON(t, r.view(unitID).Result, `{"items": ["a", "b"]}`, "the stored result")
}

// A completion recorded as delivered is never offered, and an explicit pending delivery and an absent one both offer it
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
			t.Errorf("%s reads %+v, want the delivery %s", id, view, want)
		}
		event, err := r.pending(id)
		if err != nil || (event == nil) != (want == authority.DeliveryDelivered) {
			t.Errorf("the pending event of %s is %v, %v", id, event, err)
		}
		if claimed := r.deliver(workers.ClaimDelegationDelivery, id, "late"); claimed != (want == authority.DeliveryPending) {
			t.Errorf("the claim of %s answered %v", id, claimed)
		}
	}
}

// A running delegation keeps one entry for each task_index in its partial result, a malformed entry is refused, a delegation with a
// partial result can't be withdrawn, and an entry after the completion is a no-op whose receipt still commits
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
			t.Fatalf("the entry %v: %v", entry, err)
		}
	}
	delegJSON(t, r.view(unitID).Result, `{"results": [{"task_index": 0, "summary": "b"}, {"task_index": 1, "summary": "c"}], "partial": true}`,
		"the partial result")
	for _, entry := range []map[string]any{{"task_index": -1}, {"task_index": true}, {"task_index": 1.5}, {"task_index": "1"}, {}} {
		refusedWith(t, child(entry), fault.ReasonInvalidParams, "the entry "+unitJSON(t, entry))
	}
	r.refused(fault.ReasonInvalidParams, r.sequence+1, workers.OpDelegationChild,
		workers.Raw{Value: map[string]any{"delegation_id": unitID, "entry": []any{"task_index"}}})
	refusedWith(t, workers.WithdrawDelegation(ctx, r, unitID), fault.ReasonAdmissionConflict, "the withdrawal of a delegation with a result")
	if err := workers.CompleteDelegation(ctx, r, r.completion(unitID)); err != nil {
		t.Fatal(err)
	}
	before := r.updated(unitID)
	if err := child(map[string]any{"task_index": 2, "summary": "late"}); err != nil {
		t.Fatalf("a late entry: %v", err)
	}
	delegJSON(t, r.view(unitID).Result, `{"summary": "durable"}`, "the result after a late entry")
	if after := r.updated(unitID); after != before {
		t.Errorf("a late entry moved the updated time from %v to %v", before, after)
	}
}

// Only a running delegation with no result is withdrawn: its row is gone, a read of it is not_found, and a finished delegation conflicts
func TestWorkerLedgerWithdrawsOnlyAnUntouchedRunningDelegation(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	ctx := t.Context()
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	if err := workers.WithdrawDelegation(ctx, r, unitID); err != nil {
		t.Fatalf("WithdrawDelegation() = %v", err)
	}
	if row := delegRow(t, r.st, delegProfile, unitID); row != nil {
		t.Fatalf("the withdrawn row is still stored: %+v", row)
	}
	r.refused(fault.ReasonNotFound, r.sequence+1, workers.OpDelegationRead, unitID)
	r.sent(r.sequence+1, workers.OpDelegationDispatch, r.dispatch("deleg-2"))
	if err := workers.CompleteDelegation(ctx, r, r.completion("deleg-2")); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, workers.WithdrawDelegation(ctx, r, "deleg-2"), fault.ReasonAdmissionConflict, "the withdrawal of a finished delegation")
}

// The claim of a delivery: only a running delegation refuses it, a live claim blocks another claimant until it is older than
// authority.DelegationClaimStale, defer gives the attempt back, release drops the delivery once the attempts reached the cap, and drop
// ends the delivery. A token that is not ledger text is refused only once the row was found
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
			t.Error("a delegation in a finished state other than completed refused the claim")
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
			t.Fatal("a live claim did not block another claimant")
		}
		if view := r.view(unitID); view.Attempts != 1 {
			t.Errorf("the delivery spent %d attempts, want 1", view.Attempts)
		}
	})
	t.Run("stale", func(t *testing.T) {
		r := completed(t)
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "a") {
			t.Fatal("the first claim failed")
		}
		age := func(seconds float64) {
			fencedExec(t, r.st, `UPDATE async_delegations SET delivery_claimed_at = ? WHERE delegation_id = ?`, now()-seconds, unitID)
		}
		age(authority.DelegationClaimStale.Seconds() - 30)
		if r.deliver(workers.ClaimDelegationDelivery, unitID, "b") {
			t.Fatal("a claim younger than the stale bound was taken over")
		}
		age(authority.DelegationClaimStale.Seconds() + 1)
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "b") {
			t.Fatal("a stale claim still blocked another claimant")
		}
		if r.deliver(workers.AckDelegationDelivery, unitID, "a") {
			t.Error("the stale token acknowledged the delivery")
		}
		if view := r.view(unitID); view.Attempts != 2 {
			t.Errorf("the delivery spent %d attempts, want 2", view.Attempts)
		}
	})
	t.Run("defer and release", func(t *testing.T) {
		r := completed(t)
		for index := range 3 {
			token := "c" + strconv.Itoa(index)
			if !r.deliver(workers.ClaimDelegationDelivery, unitID, token) || !r.deliver(workers.DeferDelegationDelivery, unitID, token) {
				t.Fatalf("the claim and defer of %s failed", token)
			}
		}
		if view := r.view(unitID); view.Attempts != 0 {
			t.Fatalf("defer left %d attempts spent, want 0", view.Attempts)
		}
		if r.deliver(workers.DeferDelegationDelivery, unitID, "c0") {
			t.Error("a defer of a released claim answered true")
		}
		for index := range authority.DelegationMaxDeliveries - 1 {
			token := "r" + strconv.Itoa(index)
			if !r.deliver(workers.ClaimDelegationDelivery, unitID, token) || !r.deliver(workers.ReleaseDelegationDelivery, unitID, token) {
				t.Fatalf("the claim and release of %s failed", token)
			}
			if view := r.view(unitID); view.Delivery != authority.DeliveryPending {
				t.Fatalf("release %d dropped the delivery early", index)
			}
		}
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "last") || r.deliver(workers.ReleaseDelegationDelivery, unitID, "wrong") ||
			!r.deliver(workers.ReleaseDelegationDelivery, unitID, "last") {
			t.Fatal("the last claim and its release did not answer in turn")
		}
		view := r.view(unitID)
		if view.Delivery != authority.DeliveryDropped || view.Attempts != authority.DelegationMaxDeliveries {
			t.Errorf("the spent delivery reads %+v", view)
		}
		if r.deliver(workers.ClaimDelegationDelivery, unitID, "after") {
			t.Error("a dropped delivery was claimed")
		}
	})
	t.Run("drop", func(t *testing.T) {
		r := completed(t)
		if !r.deliver(workers.ClaimDelegationDelivery, unitID, "t") || !r.deliver(workers.DropDelegationDelivery, unitID, "t") {
			t.Fatal("the claim and drop failed")
		}
		if event, err := r.pending(unitID); err != nil || event != nil {
			t.Errorf("a dropped delivery has the pending event %v, %v", event, err)
		}
		row := delegRow(t, r.st, delegProfile, unitID)
		if view := r.view(unitID); row.Delivery != authority.DeliveryDropped || view.Delivery != authority.DeliveryDropped {
			t.Errorf("the dropped delivery reads %s on the owner side and %s on the execution side", row.Delivery, view.Delivery)
		}
	})
}

// Each write of a row moves its updated time and nothing else does: a replay, a read and a verdict whose token holds nothing leave it
func TestWorkerLedgerMovesTheUpdatedTimeOnlyOnAWrite(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	dispatched := r.updated(unitID)
	r.sent(1, workers.OpDelegationDispatch, r.dispatch(unitID))
	r.view(unitID)
	if r.updated(unitID) != dispatched {
		t.Fatal("a replay or a read moved the updated time")
	}
	steps := []struct {
		what  string
		write func() bool
		moves bool
	}{
		{"the completion", func() bool { return workers.CompleteDelegation(t.Context(), r, r.completion(unitID)) == nil }, true},
		{"the claim", func() bool { return r.deliver(workers.ClaimDelegationDelivery, unitID, "owner") }, true},
		{"a release of a foreign token", func() bool { return !r.deliver(workers.ReleaseDelegationDelivery, unitID, "wrong") }, false},
		{"the release", func() bool { return r.deliver(workers.ReleaseDelegationDelivery, unitID, "owner") }, true},
	}
	last := dispatched
	for _, step := range steps {
		if !step.write() {
			t.Fatalf("%s did not answer as expected", step.what)
		}
		updated := r.updated(unitID)
		if moved := updated > last; moved != step.moves {
			t.Errorf("%s moved the updated time from %v to %v, want moved %v", step.what, last, updated, step.moves)
		}
		last = updated
	}
}

// The execution side and the owner side share one ledger: the owner reads what the execution dispatched and completed, and a claim taken
// on one side is released, claimed and acknowledged across them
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
		t.Fatalf("the owner reads the state %s", row.State)
	}
	if r.deliver(workers.ClaimDelegationDelivery, unitID, "early") {
		t.Error("a running delegation was claimed")
	}
	r.sent(r.sequence+1, workers.OpDelegationComplete, workers.Completion{Event: r.event(unitID, map[string]any{"session_key": "route"}),
		Result: map[string]any{"summary": "durable"}})
	row := delegRow(t, r.st, delegProfile, unitID)
	if row.State != authority.DelegationCompleted {
		t.Fatalf("the owner reads the state %s", row.State)
	}
	delegJSON(t, row.Result, `{"summary": "durable"}`, "the result the owner reads")
	if !r.deliver(workers.ClaimDelegationDelivery, unitID, "worker") {
		t.Fatal("the execution did not claim the delivery")
	}
	if released, err := owner.ReleaseDelivery(ctx, delegProfile, unitID, "worker"); err != nil || !released {
		t.Fatalf("the owner released the claim of the execution: %v, %v", released, err)
	}
	if claimed, err := owner.ClaimDelivery(ctx, delegProfile, unitID, "coordinator"); err != nil || !claimed {
		t.Fatalf("the owner claimed the delivery: %v, %v", claimed, err)
	}
	if !r.deliver(workers.AckDelegationDelivery, unitID, "coordinator") {
		t.Fatal("the execution did not acknowledge the claim of the owner")
	}
	if row := delegRow(t, r.st, delegProfile, unitID); row.Delivery != authority.DeliveryDelivered {
		t.Errorf("the owner reads the delivery %s", row.Delivery)
	}
}

// A split surrogate pair and its astral character are two dispatches, so the second conflicts with the first at its place. The stored
// task keeps the pair as two escapes in valid UTF-8, which read back as the character, the way upstream's ASCII task text reads back
func TestWorkerLedgerSplitSurrogatePairIsAnotherDispatch(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	split, whole := r.dispatch(unitID), r.dispatch(unitID)
	split.Task = map[string]any{"context": "\xed\xa0\xbd\xed\xb9\x82"}
	whole.Task = map[string]any{"context": "\U0001f642"}
	r.sent(1, workers.OpDelegationDispatch, split)
	r.sent(1, workers.OpDelegationDispatch, split)
	r.refused(fault.ReasonAdmissionConflict, 1, workers.OpDelegationDispatch, whole)
	// The JSON text of the pair as two escapes, with rune 92 for each backslash
	escaped := strings.ReplaceAll(`{"context":"%ud83d%ude42"}`, "%", string(rune(92)))
	if stored := fencedText(t, r.st, `SELECT task_json FROM async_delegations WHERE delegation_id = ?`, unitID); stored != escaped {
		t.Errorf("the stored task text is %s, want %s", stored, escaped)
	}
	row := delegRow(t, r.st, delegProfile, unitID)
	task, ok := row.Task.(*jsonx.Object)
	if !ok || task.Value("context") != "\U0001f642" {
		t.Errorf("the stored task reads back as %v", row.Task)
	}
	if view := r.view(unitID); view.State != authority.DelegationRunning {
		t.Errorf("the dispatch reads %+v", view)
	}
}

// The ledger runs only its own family of operations: an operation of another family is invalid_params and takes no place
func TestWorkerLedgerRunsOnlyTheLedgerFamily(t *testing.T) {
	t.Parallel()
	r := newUnitRig(t, "app")
	for _, operation := range slices.Concat(workers.PersistOperations(), []string{workers.OpChildReserve, "delegation.unknown"}) {
		_, err := r.raw(r.at(1), operation, json.RawMessage(`{}`))
		refusedWith(t, err, fault.ReasonInvalidParams, "the operation "+operation)
	}
	if last := r.lastSequence(); last != "0" {
		t.Errorf("the stream reached %s, want 0", last)
	}
}
