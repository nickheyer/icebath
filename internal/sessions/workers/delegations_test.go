package workers

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// ledgerDispatch returns a test Dispatch payload.
func ledgerDispatch() Dispatch {
	return Dispatch{ID: "deleg-1", Task: map[string]any{"goal": "inert"}, Dispatched: 1700000000.5, Parent: "sess-1"}
}

// ledgerEvent returns a test completion event map.
func ledgerEvent() map[string]any {
	return map[string]any{"type": CompletionEventType, "delegation_id": "deleg-1", "parent_session_id": "sess-1", "session_key": "",
		"origin_ui_session_id": "", "origin_session_id": "", "status": "completed", "completed_at": 1700000100.25, "summary": "durable"}
}

// TestLedgerVerbsSendTheProducerPayload checks canonical JSON payloads and decoded responses for delegation verbs.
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
		{"explicit pending completion", func(p Producer) (any, error) {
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
		{"read running delegation", func(p Producer) (any, error) { return ReadDelegation(ctx, p, "deleg-1") },
			`{"value":{"completed_at":null,"delegation_id":"deleg-1","delivery_attempts":0,"delivery_state":"pending",` +
				`"dispatched_at":1700000000.5,"origin_session":"","origin_session_id":"","result":null,"state":"running"}}`,
			OpDelegationRead, `{"delegation_id":"deleg-1"}`, DelegationView{ID: "deleg-1", State: authority.DelegationRunning,
				Dispatched: 1700000000.5, Delivery: authority.DeliveryPending}},
		{"claim", func(p Producer) (any, error) { return ClaimDelegationDelivery(ctx, p, claim) }, `{"value":true}`, OpDelegationClaim,
			`{"claim_id":"first","delegation_id":"deleg-1"}`, true},
		{"claim running delegation", func(p Producer) (any, error) { return ClaimDelegationDelivery(ctx, p, claim) },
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

// TestWirePayloadDigestsAsTheRecord verifies that typed records, bare IDs, and equivalent Raw maps produce identical digests.
func TestWirePayloadDigestsAsTheRecord(t *testing.T) {
	digest := func(operation string, v any) string {
		t.Helper()
		sum, err := authority.Fingerprint("sess-1", map[string]any{"operation": operation, "payload": DelegationPayload(v)})
		if err != nil {
			t.Fatalf("Fingerprint(%#v) error = %v", v, err)
		}
		return sum
	}
	record := ledgerDispatch()
	wire := Raw{Value: map[string]any{"delegation_id": "deleg-1", "task": map[string]any{"goal": "inert"}, "dispatched_at": 1700000000.5,
		"session_key": "", "parent_session_id": "sess-1", "origin_ui_session_id": "", "origin_session_id": ""}}
	if digest(OpDelegationDispatch, record) != digest(OpDelegationDispatch, wire) {
		t.Error("dispatch record and equivalent Raw map produced different digests")
	}
	if digest(OpDelegationRead, "deleg-1") != digest(OpDelegationRead, Raw{Value: map[string]any{"delegation_id": "deleg-1"}}) {
		t.Error("bare delegation ID and equivalent Raw map produced different digests")
	}
	pending := Completion{Event: ledgerEvent(), Result: map[string]any{"summary": "durable"}}
	named := pending
	named.Delivery = authority.DeliveryPending
	twoKeys := Raw{Value: map[string]any{"event": ledgerEvent(), "result": map[string]any{"summary": "durable"}}}
	if digest(OpDelegationComplete, pending) != digest(OpDelegationComplete, twoKeys) ||
		digest(OpDelegationComplete, named) != digest(OpDelegationComplete, twoKeys) {
		t.Error("pending completion digest differs from two-key Raw payload")
	}
	delivered := pending
	delivered.Delivery = authority.DeliveryDelivered
	if digest(OpDelegationComplete, delivered) == digest(OpDelegationComplete, pending) {
		t.Error("delivered completion and pending completion produced the same digest")
	}
	for _, v := range []any{ChildEntry{ID: "deleg-1", Entry: map[string]any{"task_index": 1}}, Claim{ID: "deleg-1", Token: "t"}} {
		if got, want := DelegationPayload(v), DelegationPayload(Raw{Value: DelegationPayload(v)}); !mapsEqualJSON(t, got, want) {
			t.Errorf("DelegationPayload(%#v) = %v, want %v", v, got, want)
		}
	}
	if got := DelegationPayload(Raw{Value: "deleg-1"}); got != "deleg-1" {
		t.Errorf("Raw string payload = %#v, want \"deleg-1\"", got)
	}
	if got := DelegationPayload(Raw{}); got != nil {
		t.Errorf("Raw nil payload = %#v, want nil", got)
	}
}

// mapsEqualJSON reports whether a and b have the same canonical JSON encoding.
func mapsEqualJSON(t *testing.T, a, b any) bool {
	t.Helper()
	left, err := authority.Canonical(a)
	if err != nil {
		t.Fatalf("canonical encode %v: %v", a, err)
	}
	right, err := authority.Canonical(b)
	if err != nil {
		t.Fatalf("canonical encode %v: %v", b, err)
	}
	return string(left) == string(right)
}

// TestLedgerPayloadsAreRefusedBeforeSending checks that non-object or unencodable payloads fail with invalid_params before sending.
func TestLedgerPayloadsAreRefusedBeforeSending(t *testing.T) {
	ctx := t.Context()
	invalid := fault.Refuse(fault.ReasonInvalidParams, "", "")
	log := &producerLog{}
	for _, payload := range []any{"deleg-1", nil, 7, []any{"deleg-1"}} {
		if _, err := SendDelegation(ctx, log, OpDelegationRead, Raw{Value: payload}); !errors.Is(err, invalid) {
			t.Errorf("SendDelegation(%#v) = %v, want invalid_params", payload, err)
		}
	}
	unencodable := ledgerDispatch()
	unencodable.Task = map[string]any{"goal": make(chan int)}
	if err := DispatchDelegation(ctx, log, unencodable); !errors.Is(err, invalid) {
		t.Errorf("DispatchDelegation with unencodable task = %v, want invalid_params", err)
	}
	if len(log.writes) != 0 {
		t.Fatalf("refused payloads sent %q, want no writes", log.writes)
	}
	log.answers = []string{`{"value":null}`}
	raw, err := SendDelegation(ctx, log, OpDelegationUnscheduled, Raw{Value: map[string]any{"delegation_id": "deleg-1", "extra": 1}})
	if err != nil || string(raw) != `{"value":null}` {
		t.Fatalf("SendDelegation Raw object = %s (err=%v), want {\"value\":null}", raw, err)
	}
	if want := (producedWrite{operation: OpDelegationUnscheduled, payload: `{"delegation_id":"deleg-1","extra":1}`}); log.writes[0] != want {
		t.Errorf("SendDelegation Raw object wrote %q, want %q", log.writes[0], want)
	}
}

// TestSurrogatePairAndAstralCharacterAreTwoDispatches verifies that a split surrogate pair and its astral scalar encode distinctly.
func TestSurrogatePairAndAstralCharacterAreTwoDispatches(t *testing.T) {
	ctx := t.Context()
	log := &producerLog{answers: []string{`{"value":null}`, `{"value":null}`}}
	split, scalar := ledgerDispatch(), ledgerDispatch()
	split.Task = map[string]any{"context": "\xed\xa0\xbd\xed\xb9\x82"}
	scalar.Task = map[string]any{"context": "\U0001f642"}
	if err := DispatchDelegation(ctx, log, split); err != nil {
		t.Fatalf("DispatchDelegation(split) error = %v", err)
	}
	if err := DispatchDelegation(ctx, log, scalar); err != nil {
		t.Fatalf("DispatchDelegation(scalar) error = %v", err)
	}
	if log.writes[0].payload == log.writes[1].payload {
		t.Errorf("split surrogate pair and astral scalar produced identical payload %q", log.writes[0].payload)
	}
}

// TestProcessIdentityIsCheckedFirst verifies Process.Check and LedgerText validation bounds.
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
			t.Errorf("Check(%q) on %+v = %v, want nil", ok.execution, ok.process, err)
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
			t.Errorf("Check(%q) on %+v = %v, want invalid_params", bad.execution, bad.process, err)
		}
	}
	if !LedgerText(strings.Repeat("x", LedgerTextMax)) || LedgerText(strings.Repeat("x", LedgerTextMax+1)) || LedgerText("") {
		t.Errorf("LedgerText bounds check failed for LedgerTextMax=%d", LedgerTextMax)
	}
}

// TestDispatchesFromSurfacesThatReceiveLaterResults verifies Dispatches and UndeliveredSurfaces.
func TestDispatchesFromSurfacesThatReceiveLaterResults(t *testing.T) {
	for _, surface := range UndeliveredSurfaces() {
		if Dispatches(surface) {
			t.Errorf("Dispatches(%q) = true, want false", surface)
		}
	}
	if !slices.Equal(UndeliveredSurfaces(), []string{"oneshot", "cron"}) {
		t.Errorf("UndeliveredSurfaces = %v, want [oneshot cron]", UndeliveredSurfaces())
	}
	for _, surface := range []string{"", "tui", "cli", "desktop", "acp", "api_server", "telegram", "subagent"} {
		if !Dispatches(surface) {
			t.Errorf("Dispatches(%q) = false, want true", surface)
		}
	}
}

// TestLedgerAnswersRefuseTheirWrongShape verifies that malformed stored answers return fault.ErrPermanent and DecodeEvent preserves big ints.
func TestLedgerAnswersRefuseTheirWrongShape(t *testing.T) {
	ctx := t.Context()
	for _, answer := range []string{`{"value":null}`, `{}`, `{"value":"deleg-1"}`, `[1]`, `{"value":{"delivery_attempts":"1"}}`} {
		if _, err := ReadDelegation(ctx, &producerLog{answers: []string{answer}}, "deleg-1"); !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("ReadDelegation(%s) = %v, want ErrPermanent", answer, err)
		}
	}
	claim := Claim{ID: "deleg-1", Token: "t"}
	for _, answer := range []string{`{"value":null}`, `{}`, `{"value":"true"}`} {
		if _, err := ClaimDelegationDelivery(ctx, &producerLog{answers: []string{answer}}, claim); !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("ClaimDelegationDelivery(%s) = %v, want ErrPermanent", answer, err)
		}
	}
	if err := WithdrawDelegation(ctx, &producerLog{answers: []string{`{}`}}, "deleg-1"); !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("WithdrawDelegation({}) = %v, want ErrPermanent", err)
	}
	for _, answer := range []string{`[1]`, `"event"`, ``, `{"type":`} {
		if _, err := DecodeEvent(json.RawMessage(answer)); !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("DecodeEvent(%q) = %v, want ErrPermanent", answer, err)
		}
	}
	if event, err := DecodeEvent(json.RawMessage(`null`)); err != nil || event != nil {
		t.Errorf("DecodeEvent(null) = %v (err=%v), want nil", event, err)
	}
	event, err := DecodeEvent(json.RawMessage(`{"type":"async_delegation","api_calls":12345678901234567890}`))
	if err != nil || event["type"] != CompletionEventType || event["api_calls"] != json.Number("12345678901234567890") {
		t.Errorf("DecodeEvent = %v (err=%v), want type and preserved json.Number", event, err)
	}
}

// TestLedgerVerbsPassRefusalsOn checks that ledger refusals propagate unchanged.
func TestLedgerVerbsPassRefusalsOn(t *testing.T) {
	ctx := t.Context()
	denied := fault.Refuse(fault.ReasonPermissionDenied, "", "")
	if _, err := ReadDelegation(ctx, &producerLog{refusal: denied}, "deleg-1"); !errors.Is(err, fault.ErrProofRejected) {
		t.Errorf("ReadDelegation foreign = %v, want permission_denied", err)
	}
	conflict := fault.Refuse(fault.ReasonAdmissionConflict, "", "")
	if err := CompleteDelegation(ctx, &producerLog{refusal: conflict}, Completion{Event: ledgerEvent()}); !errors.Is(err, conflict) {
		t.Errorf("CompleteDelegation duplicate = %v, want admission_conflict", err)
	}
	unsupported := fault.Refuse(fault.ReasonUnsupportedProducer, "", "")
	if err := DispatchDelegation(ctx, &producerLog{refusal: unsupported}, ledgerDispatch()); !errors.Is(err, unsupported) {
		t.Errorf("DispatchDelegation oneshot = %v, want unsupported_producer", err)
	}
}

// TestOperationFamiliesAreDisjoint checks that all receipt operation families are disjoint and PersistOperations excludes ledger ops.
func TestOperationFamiliesAreDisjoint(t *testing.T) {
	ledger := DelegationOperations()
	if len(ledger) != 10 {
		t.Errorf("DelegationOperations has %d operations, want 10", len(ledger))
	}
	for _, op := range ledger {
		if !strings.HasPrefix(op, "delegation.") {
			t.Errorf("DelegationOperations includes %s, want delegation.* prefix", op)
		}
	}
	seen := map[string]bool{}
	for _, op := range slices.Concat(SessionOperations(), CompressionOperations(), ReadOperations(), CompactionOperations(),
		ExecutionOperations(), ledger, []string{OpChildReserve}) {
		if seen[op] {
			t.Errorf("operation %s appears in multiple families", op)
		}
		seen[op] = true
	}
	persist := slices.Sorted(slices.Values(PersistOperations()))
	families := slices.Sorted(slices.Values(slices.Concat(SessionOperations(), CompressionOperations(), ReadOperations(),
		CompactionOperations(), ExecutionOperations())))
	if !slices.Equal(persist, families) {
		t.Errorf("PersistOperations = %v, want union of session, compression, read, compaction, and execution families", persist)
	}
	for _, op := range ledger {
		if slices.Contains(persist, op) {
			t.Errorf("PersistOperations includes ledger operation %s", op)
		}
	}
}
