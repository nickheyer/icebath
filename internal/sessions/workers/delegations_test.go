package workers

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// ledgerDispatch returns the dispatch the ledger cases send, the record of upstream's dispatch_record
func ledgerDispatch() Dispatch {
	return Dispatch{ID: "deleg-1", Task: map[string]any{"goal": "inert"}, Dispatched: 1700000000.5, Parent: "sess-1"}
}

// ledgerEvent returns the completion event the ledger cases send, the event of upstream's ledger tests
func ledgerEvent() map[string]any {
	return map[string]any{"type": CompletionEventType, "delegation_id": "deleg-1", "parent_session_id": "sess-1", "session_key": "",
		"origin_ui_session_id": "", "origin_session_id": "", "status": "completed", "completed_at": 1700000100.25, "summary": "durable"}
}

// TestLedgerVerbsSendTheProducerPayload checks that each ledger verb sends its operation with the payload the wire carries, key for
// key in the canonical encoding, and reads its answer back: a pending completion leaves its delivery out, a delivered one sends it,
// a read answers the view with every digit of its numbers, and the claim verbs answer their bool.
func TestLedgerVerbsSendTheProducerPayload(t *testing.T) {
	ctx := t.Context()
	event := `{"completed_at":1700000100.25,"delegation_id":"deleg-1","origin_session_id":"","origin_ui_session_id":"",` +
		`"parent_session_id":"sess-1","session_key":"","status":"completed","summary":"durable","type":"async_delegation"}`
	claim := Claim{ID: "deleg-1", Token: "first"}
	view := `{"value":{"completed_at":1700000100.25,"delegation_id":"deleg-1","delivery_attempts":1,"delivery_state":"pending",` +
		`"dispatched_at":1700000000.5,"origin_session":"key-1","origin_session_id":"sess-1","result":{"count":12345678901234567890,` +
		`"summary":"durable"},"state":"completed"}}`
	checkProduced(t, []producedCase{
		{"dispatch", func(p Producer) (any, error) { return nil, DispatchDelegation(ctx, p, ledgerDispatch()) }, `{"value":null}`,
			OpDelegationDispatch, `{"delegation_id":"deleg-1","dispatched_at":1700000000.5,"origin_session_id":"",` +
				`"origin_ui_session_id":"","parent_session_id":"sess-1","session_key":"","task":{"goal":"inert"}}`, nil},
		{"pending completion", func(p Producer) (any, error) {
			return nil, CompleteDelegation(ctx, p, Completion{Event: ledgerEvent(), Result: map[string]any{"summary": "durable"}})
		}, `{"value":null}`, OpDelegationComplete, `{"event":` + event + `,"result":{"summary":"durable"}}`, nil},
		{"completion named pending", func(p Producer) (any, error) {
			return nil, CompleteDelegation(ctx, p, Completion{Event: ledgerEvent(), Result: map[string]any{}, Delivery: authority.DeliveryPending})
		}, `{"value":null}`, OpDelegationComplete, `{"event":` + event + `,"result":{}}`, nil},
		{"delivered completion", func(p Producer) (any, error) {
			return nil, CompleteDelegation(ctx, p, Completion{Event: ledgerEvent(), Result: map[string]any{}, Delivery: authority.DeliveryDelivered})
		}, `{"value":null}`, OpDelegationComplete, `{"delivery":"delivered","event":` + event + `,"result":{}}`, nil},
		{"child", func(p Producer) (any, error) {
			return nil, RecordDelegationChild(ctx, p, ChildEntry{ID: "deleg-1", Entry: map[string]any{"task_index": 0, "summary": "a"}})
		}, `{"value":null}`, OpDelegationChild, `{"delegation_id":"deleg-1","entry":{"summary":"a","task_index":0}}`, nil},
		{"read", func(p Producer) (any, error) { return ReadDelegation(ctx, p, "deleg-1") }, view, OpDelegationRead,
			`{"delegation_id":"deleg-1"}`, DelegationView{ID: "deleg-1", Key: "key-1", State: authority.DelegationCompleted,
				Dispatched: 1700000000.5, Completed: pointTo(1700000100.25), Delivery: authority.DeliveryPending, Attempts: 1,
				Origin: "sess-1", Result: map[string]any{"count": json.Number("12345678901234567890"), "summary": "durable"}}},
		{"read of a running delegation", func(p Producer) (any, error) { return ReadDelegation(ctx, p, "deleg-1") },
			`{"value":{"completed_at":null,"delegation_id":"deleg-1","delivery_attempts":0,"delivery_state":"pending",` +
				`"dispatched_at":1700000000.5,"origin_session":"","origin_session_id":"","result":null,"state":"running"}}`,
			OpDelegationRead, `{"delegation_id":"deleg-1"}`, DelegationView{ID: "deleg-1", State: authority.DelegationRunning,
				Dispatched: 1700000000.5, Delivery: authority.DeliveryPending}},
		{"claim", func(p Producer) (any, error) { return ClaimDelegationDelivery(ctx, p, claim) }, `{"value":true}`, OpDelegationClaim,
			`{"claim_id":"first","delegation_id":"deleg-1"}`, true},
		{"claim of a running delegation", func(p Producer) (any, error) { return ClaimDelegationDelivery(ctx, p, claim) },
			`{"value":false}`, OpDelegationClaim, `{"claim_id":"first","delegation_id":"deleg-1"}`, false},
		{"ack", func(p Producer) (any, error) { return AckDelegationDelivery(ctx, p, claim) }, `{"value":true}`, OpDelegationAck,
			`{"claim_id":"first","delegation_id":"deleg-1"}`, true},
		{"drop", func(p Producer) (any, error) { return DropDelegationDelivery(ctx, p, claim) }, `{"value":false}`, OpDelegationDrop,
			`{"claim_id":"first","delegation_id":"deleg-1"}`, false},
		{"defer", func(p Producer) (any, error) { return DeferDelegationDelivery(ctx, p, claim) }, `{"value":true}`, OpDelegationDefer,
			`{"claim_id":"first","delegation_id":"deleg-1"}`, true},
		{"release", func(p Producer) (any, error) { return ReleaseDelegationDelivery(ctx, p, claim) }, `{"value":true}`,
			OpDelegationRelease, `{"claim_id":"first","delegation_id":"deleg-1"}`, true},
		{"withdraw", func(p Producer) (any, error) { return nil, WithdrawDelegation(ctx, p, "deleg-1") }, `{"value":null}`,
			OpDelegationUnscheduled, `{"delegation_id":"deleg-1"}`, nil},
	})
}

// TestWirePayloadDigestsAsTheRecord ports upstream's a_well_formed_wire_payload_is_the_record and the payload rules of
// delegation_payload: the payload a record stands for, a bare delegation id and the same payload written out by hand as a Raw digest
// alike, so a receipt committed from either replays for the other. A pending completion digests as its two keys, whether its delivery
// is empty or named.
func TestWirePayloadDigestsAsTheRecord(t *testing.T) {
	digest := func(operation string, v any) string {
		t.Helper()
		sum, err := authority.Fingerprint("sess-1", map[string]any{"operation": operation, "payload": DelegationPayload(v)})
		if err != nil {
			t.Fatalf("the payload of %#v has no digest: %v", v, err)
		}
		return sum
	}
	record := ledgerDispatch()
	wire := Raw{Value: map[string]any{"delegation_id": "deleg-1", "task": map[string]any{"goal": "inert"}, "dispatched_at": 1700000000.5,
		"session_key": "", "parent_session_id": "sess-1", "origin_ui_session_id": "", "origin_session_id": ""}}
	if digest(OpDelegationDispatch, record) != digest(OpDelegationDispatch, wire) {
		t.Error("a dispatch record and its wire payload digest apart, want one digest")
	}
	if digest(OpDelegationRead, "deleg-1") != digest(OpDelegationRead, Raw{Value: map[string]any{"delegation_id": "deleg-1"}}) {
		t.Error("a bare delegation id and its wire payload digest apart, want one digest")
	}
	pending := Completion{Event: ledgerEvent(), Result: map[string]any{"summary": "durable"}}
	named := pending
	named.Delivery = authority.DeliveryPending
	twoKeys := Raw{Value: map[string]any{"event": ledgerEvent(), "result": map[string]any{"summary": "durable"}}}
	if digest(OpDelegationComplete, pending) != digest(OpDelegationComplete, twoKeys) ||
		digest(OpDelegationComplete, named) != digest(OpDelegationComplete, twoKeys) {
		t.Error("a pending completion digests apart from its two-key wire payload, want one digest")
	}
	delivered := pending
	delivered.Delivery = authority.DeliveryDelivered
	if digest(OpDelegationComplete, delivered) == digest(OpDelegationComplete, pending) {
		t.Error("a delivered completion digests like a pending one, want two digests")
	}
	for _, v := range []any{ChildEntry{ID: "deleg-1", Entry: map[string]any{"task_index": 1}}, Claim{ID: "deleg-1", Token: "t"}} {
		if got, want := DelegationPayload(v), DelegationPayload(Raw{Value: DelegationPayload(v)}); !mapsEqualJSON(t, got, want) {
			t.Errorf("DelegationPayload(%#v) = %v, want %v", v, got, want)
		}
	}
	if got := DelegationPayload(Raw{Value: "deleg-1"}); got != "deleg-1" {
		t.Errorf("a Raw string payload stands for %#v, want it as sent", got)
	}
	if got := DelegationPayload(Raw{}); got != nil {
		t.Errorf("a Raw null payload stands for %#v, want nil", got)
	}
}

// mapsEqualJSON reports whether a and b have the same canonical encoding
func mapsEqualJSON(t *testing.T, a, b any) bool {
	t.Helper()
	left, err := authority.Canonical(a)
	if err != nil {
		t.Fatalf("%v does not encode: %v", a, err)
	}
	right, err := authority.Canonical(b)
	if err != nil {
		t.Fatalf("%v does not encode: %v", b, err)
	}
	return string(left) == string(right)
}

// TestLedgerPayloadsAreRefusedBeforeSending ports upstream's a_payload_that_is_not_a_mapping_is_refused_before_the_fences and the
// unencodable task of boundary_arguments_refuse_before_the_store: a payload that is not a JSON object, or that has no JSON form, is
// invalid_params before anything is sent, so the stream keeps its next sequence free. A JSON object sent as a Raw goes out unchanged.
func TestLedgerPayloadsAreRefusedBeforeSending(t *testing.T) {
	ctx := t.Context()
	invalid := fault.Refuse(fault.ReasonInvalidParams, "", "")
	log := &producerLog{}
	for _, payload := range []any{"deleg-1", nil, 7, []any{"deleg-1"}} {
		if _, err := SendDelegation(ctx, log, OpDelegationRead, Raw{Value: payload}); !errors.Is(err, invalid) {
			t.Errorf("a %#v payload = %v, want invalid_params", payload, err)
		}
	}
	unencodable := ledgerDispatch()
	unencodable.Task = map[string]any{"goal": make(chan int)}
	if err := DispatchDelegation(ctx, log, unencodable); !errors.Is(err, invalid) {
		t.Errorf("a task with no JSON form = %v, want invalid_params", err)
	}
	if len(log.writes) != 0 {
		t.Fatalf("the refused payloads sent %q, want nothing sent", log.writes)
	}
	log.answers = []string{`{"value":null}`}
	raw, err := SendDelegation(ctx, log, OpDelegationUnscheduled, Raw{Value: map[string]any{"delegation_id": "deleg-1", "extra": 1}})
	if err != nil || string(raw) != `{"value":null}` {
		t.Fatalf("a Raw object answered %s (%v), want the stored result", raw, err)
	}
	if want := (producedWrite{operation: OpDelegationUnscheduled, payload: `{"delegation_id":"deleg-1","extra":1}`}); log.writes[0] != want {
		t.Errorf("a Raw object sent %q, want %q", log.writes[0], want)
	}
}

// TestSurrogatePairAndAstralCharacterAreTwoDispatches ports upstream's surrogate_pair_and_astral_scalar_are_distinct_requests: a task
// holding a split surrogate pair and a task holding the character it spells send two payloads, so a retry compares the original
// request and the second is a conflict and not a replay.
func TestSurrogatePairAndAstralCharacterAreTwoDispatches(t *testing.T) {
	ctx := t.Context()
	log := &producerLog{answers: []string{`{"value":null}`, `{"value":null}`}}
	split, whole := ledgerDispatch(), ledgerDispatch()
	split.Task = map[string]any{"context": "\xed\xa0\xbd\xed\xb9\x82"}
	whole.Task = map[string]any{"context": "\U0001f642"}
	if err := DispatchDelegation(ctx, log, split); err != nil {
		t.Fatalf("the split pair did not send: %v", err)
	}
	if err := DispatchDelegation(ctx, log, whole); err != nil {
		t.Fatalf("the character did not send: %v", err)
	}
	if log.writes[0].payload == log.writes[1].payload {
		t.Errorf("a split surrogate pair and its character sent one payload %q, want two", log.writes[0].payload)
	}
}

// TestProcessIdentityIsCheckedFirst ports the identity checks of upstream's boundary_arguments_refuse_before_the_store and
// the_execution_id_text_is_checked_with_the_identity: the execution id and the process key must be text of 1 to 512 characters, and
// the probe verdict empty or one of its two reasons. A refused identity is invalid_params.
func TestProcessIdentityIsCheckedFirst(t *testing.T) {
	invalid := fault.Refuse(fault.ReasonInvalidParams, "", "")
	live := Process{Key: "4242-abc-0000-1-host"}
	for _, ok := range []struct {
		execution string
		process   Process
	}{
		{"exec-1", live}, {strings.Repeat("x", 512), live}, {strings.Repeat("é", 512), live},
		{"exec-1", Process{Key: live.Key, Refused: fault.ReasonWorkerNotLive}},
		{"exec-1", Process{Key: live.Key, Refused: fault.ReasonPermissionDenied}},
	} {
		if err := ok.process.Check(ok.execution); err != nil {
			t.Errorf("Check(%q) of %+v = %v, want nil", ok.execution, ok.process, err)
		}
	}
	for _, bad := range []struct {
		execution string
		process   Process
	}{
		{"", live}, {strings.Repeat("x", 513), live}, {"exec-\xff", live}, {"exec-1", Process{}},
		{"exec-1", Process{Key: strings.Repeat("k", 513)}}, {"exec-1", Process{Key: live.Key, Refused: "refused"}},
		{"exec-1", Process{Key: live.Key, Refused: fault.ReasonStaleEpoch}},
	} {
		if err := bad.process.Check(bad.execution); !errors.Is(err, invalid) {
			t.Errorf("Check(%q) of %+v = %v, want invalid_params", bad.execution, bad.process, err)
		}
	}
	if !LedgerText(strings.Repeat("x", LedgerTextMax)) || LedgerText(strings.Repeat("x", LedgerTextMax+1)) || LedgerText("") {
		t.Errorf("LedgerText takes 1 to %d characters, but its bounds disagree", LedgerTextMax)
	}
}

// TestDispatchesFromSurfacesThatReceiveLaterResults checks the surface rule of a dispatch: a one-shot run and a scheduled job can't
// receive a background result after their turn, so their dispatch is refused, while a terminal, the desktop, an editor, the API, a chat
// app and a session with no surface label dispatch.
func TestDispatchesFromSurfacesThatReceiveLaterResults(t *testing.T) {
	for _, surface := range UndeliveredSurfaces() {
		if Dispatches(surface) {
			t.Errorf("Dispatches(%q) is true, want false", surface)
		}
	}
	if !slices.Equal(UndeliveredSurfaces(), []string{"oneshot", "cron"}) {
		t.Errorf("UndeliveredSurfaces is %v, want the one-shot and scheduled surfaces", UndeliveredSurfaces())
	}
	for _, surface := range []string{"", "tui", "cli", "desktop", "acp", "api_server", "telegram", "subagent"} {
		if !Dispatches(surface) {
			t.Errorf("Dispatches(%q) is false, want true", surface)
		}
	}
}

// TestLedgerAnswersRefuseTheirWrongShape checks that a read whose stored result holds no view, a claim whose result holds no bool, a
// withdrawal whose result has no value key, and a pending event that is not an object or null, are permanent store failures, while a
// null event is no pending delivery and an event keeps every digit.
func TestLedgerAnswersRefuseTheirWrongShape(t *testing.T) {
	ctx := t.Context()
	for _, answer := range []string{`{"value":null}`, `{}`, `{"value":"deleg-1"}`, `[1]`, `{"value":{"delivery_attempts":"1"}}`} {
		if _, err := ReadDelegation(ctx, &producerLog{answers: []string{answer}}, "deleg-1"); !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("a read answered %s = %v, want a permanent store failure", answer, err)
		}
	}
	claim := Claim{ID: "deleg-1", Token: "t"}
	for _, answer := range []string{`{"value":null}`, `{}`, `{"value":"true"}`} {
		if _, err := ClaimDelegationDelivery(ctx, &producerLog{answers: []string{answer}}, claim); !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("a claim answered %s = %v, want a permanent store failure", answer, err)
		}
	}
	if err := WithdrawDelegation(ctx, &producerLog{answers: []string{`{}`}}, "deleg-1"); !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("a withdrawal answered {} = %v, want a permanent store failure", err)
	}
	for _, answer := range []string{`[1]`, `"event"`, ``, `{"type":`} {
		if _, err := DecodeEvent(json.RawMessage(answer)); !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("a pending event %q = %v, want a permanent store failure", answer, err)
		}
	}
	if event, err := DecodeEvent(json.RawMessage(`null`)); err != nil || event != nil {
		t.Errorf("a null pending event = %v (%v), want none", event, err)
	}
	event, err := DecodeEvent(json.RawMessage(`{"type":"async_delegation","api_calls":12345678901234567890}`))
	if err != nil || event["type"] != CompletionEventType || event["api_calls"] != json.Number("12345678901234567890") {
		t.Errorf("a pending event decodes as %v (%v), want its type and every digit", event, err)
	}
}

// TestLedgerVerbsPassRefusalsOn checks that the refusals of the ledger come back unchanged: a delegation of another execution is
// permission_denied, a second completion is admission_conflict, and a dispatch from a session that can't receive the result is
// unsupported_producer.
func TestLedgerVerbsPassRefusalsOn(t *testing.T) {
	ctx := t.Context()
	denied := fault.Refuse(fault.ReasonPermissionDenied, "", "")
	if _, err := ReadDelegation(ctx, &producerLog{refusal: denied}, "deleg-1"); !errors.Is(err, fault.ErrProofRejected) {
		t.Errorf("a read of a foreign delegation = %v, want permission_denied", err)
	}
	conflict := fault.Refuse(fault.ReasonAdmissionConflict, "", "")
	if err := CompleteDelegation(ctx, &producerLog{refusal: conflict}, Completion{Event: ledgerEvent()}); !errors.Is(err, conflict) {
		t.Errorf("a second completion = %v, want admission_conflict", err)
	}
	unsupported := fault.Refuse(fault.ReasonUnsupportedProducer, "", "")
	if err := DispatchDelegation(ctx, &producerLog{refusal: unsupported}, ledgerDispatch()); !errors.Is(err, unsupported) {
		t.Errorf("a dispatch from a one-shot session = %v, want unsupported_producer", err)
	}
}

// TestOperationFamiliesAreDisjoint checks that the ledger family names its ten operations once, each a delegation operation, that no
// operation of the session, compression, read, compaction, execution and ledger families or child.reserve belongs to two of them, so a
// store routes each one to one handler, and that the table Persist runs is every family but the ledger.
func TestOperationFamiliesAreDisjoint(t *testing.T) {
	ledger := DelegationOperations()
	if len(ledger) != 10 {
		t.Errorf("DelegationOperations has %d operations, want 10", len(ledger))
	}
	for _, op := range ledger {
		if !strings.HasPrefix(op, "delegation.") {
			t.Errorf("DelegationOperations names %s, which is not a delegation operation", op)
		}
	}
	seen := map[string]bool{}
	for _, op := range slices.Concat(SessionOperations(), CompressionOperations(), ReadOperations(), CompactionOperations(),
		ExecutionOperations(), ledger, []string{OpChildReserve}) {
		if seen[op] {
			t.Errorf("%s is named twice across the operation families", op)
		}
		seen[op] = true
	}
	persist := slices.Sorted(slices.Values(PersistOperations()))
	families := slices.Sorted(slices.Values(slices.Concat(SessionOperations(), CompressionOperations(), ReadOperations(),
		CompactionOperations(), ExecutionOperations())))
	if !slices.Equal(persist, families) {
		t.Errorf("PersistOperations is %v, want every operation of the session, compression, read, compaction and execution families", persist)
	}
	for _, op := range ledger {
		if slices.Contains(persist, op) {
			t.Errorf("PersistOperations names the ledger operation %s, which only the ledger entry point runs", op)
		}
	}
}
