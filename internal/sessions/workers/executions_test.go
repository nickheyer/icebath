package workers_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// executionsWrite records a single write received by executionsProducer.
type executionsWrite struct {
	operation, payload string
}

// executionsProducer is a test Producer that records writes and returns configured answers or refusals.
type executionsProducer struct {
	writes  []executionsWrite
	answer  string
	refusal error
}

func (p *executionsProducer) Persist(_ context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	p.writes = append(p.writes, executionsWrite{operation: operation, payload: string(payload)})
	if p.refusal != nil {
		return nil, p.refusal
	}
	return json.RawMessage(p.answer), nil
}

// TestKindsAndStatuses verifies Kind and Status validation, Live, and Writable predicates.
func TestKindsAndStatuses(t *testing.T) {
	kinds := []workers.Kind{workers.KindCron, workers.KindChild, workers.KindCompute, workers.KindKanban}
	if !slices.Equal(workers.Kinds(), kinds) || string(workers.KindCron) != "cron" || string(workers.KindChild) != "child" ||
		string(workers.KindCompute) != "compute" || string(workers.KindKanban) != "kanban" {
		t.Errorf("Kinds = %q, want cron, child, compute, kanban", workers.Kinds())
	}
	for _, kind := range kinds {
		if err := kind.Check(); err != nil {
			t.Errorf("%q: Check = %v, want nil", kind, err)
		}
	}
	for _, kind := range []workers.Kind{"remote", "", "CRON"} {
		if err := kind.Check(); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "kind", "")) {
			t.Errorf("%q: Check = %v, want invalid_params for kind", kind, err)
		}
	}
	statuses := []workers.Status{workers.StatusRegistered, workers.StatusRunning, workers.StatusUnknown, workers.StatusTerminal}
	if !slices.Equal(workers.Statuses(), statuses) || string(workers.StatusRegistered) != "registered" ||
		string(workers.StatusRunning) != "running" || string(workers.StatusUnknown) != "unknown" || string(workers.StatusTerminal) != "terminal" {
		t.Errorf("Statuses = %q, want registered, running, unknown, terminal", workers.Statuses())
	}
	for _, status := range statuses {
		if err := status.Check(); err != nil {
			t.Errorf("%q: Check = %v, want nil", status, err)
		}
	}
	if err := workers.Status("done").Check(); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "status", "")) {
		t.Errorf("done: Check = %v, want invalid_params for status", err)
	}
	for status, want := range map[workers.Status][2]bool{
		workers.StatusRegistered: {true, true},
		workers.StatusRunning:    {true, true},
		workers.StatusUnknown:    {true, false},
		workers.StatusTerminal:   {false, false},
	} {
		if got := [2]bool{status.Live(), status.Writable()}; got != want {
			t.Errorf("%q: Live, Writable = %v, want %v", status, got, want)
		}
	}
}

// TestRecordCheck validates Record.Check for valid records and invalid fields.
func TestRecordCheck(t *testing.T) {
	valid := workers.Record{Execution: "e", Session: "s", Kind: workers.KindCron, Epoch: 1, Generation: 0, Status: workers.StatusRegistered}
	if err := valid.Check(); err != nil {
		t.Errorf("registered record at sequence 0: Check = %v, want nil", err)
	}
	for field, record := range map[string]workers.Record{
		"last_sequence": {Execution: "e", Session: "s", Kind: workers.KindCron, Status: workers.StatusRegistered, Sequence: -1},
		"kind":          {Execution: "e", Session: "s", Kind: "remote", Status: workers.StatusRegistered},
		"status":        {Execution: "e", Session: "s", Kind: workers.KindChild, Status: "done"},
	} {
		if err := record.Check(); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, field, "")) {
			t.Errorf("%+v: Check = %v, want invalid_params for %s", record, err, field)
		}
	}
}

// TestScopeClaimPinsTheFingerprint checks that Scope.Claim hashes scope fields and principal without Epoch.
func TestScopeClaimPinsTheFingerprint(t *testing.T) {
	scope := workers.Scope{Profile: "pr", Session: "sid", Execution: "admission-worker:a", Generation: 3, PID: 42, Birth: 1.5, Secret: "s",
		Epoch: 7}
	sum := sha256.Sum256([]byte(`{"payload":{"birth":1.5,"execution_id":"admission-worker:a","generation":3,"pid":42,"principal":"api:k1",` +
		`"profile_id":"pr","secret":"s","session_id":"sid"},"target":"sid"}`))
	claim, err := scope.Claim("api:k1")
	if err != nil || claim != hex.EncodeToString(sum[:]) {
		t.Errorf("Claim = %q, %v, want %x", claim, err, sum)
	}
	scope.Epoch = 8
	if again, err := scope.Claim("api:k1"); err != nil || again != claim {
		t.Errorf("Claim changed with epoch: %q, %v", again, err)
	}
	if other, err := scope.Claim("api:k2"); err != nil || other == claim {
		t.Errorf("Claim did not change with principal: %q, %v", other, err)
	}
	integer := workers.Scope{Session: "sid", Birth: 2}
	sum = sha256.Sum256([]byte(`{"payload":{"birth":2.0,"execution_id":"","generation":0,"pid":0,"principal":"","profile_id":"",` +
		`"secret":"","session_id":"sid"},"target":"sid"}`))
	if claim, err := integer.Claim(""); err != nil || claim != hex.EncodeToString(sum[:]) {
		t.Errorf("integer birth Claim = %q, %v, want %x", claim, err, sum)
	}
}

// TestReserveClaimant checks that Claimant returns Subject when set and Principal otherwise.
func TestReserveClaimant(t *testing.T) {
	if got := (workers.Reserve{Principal: "api:k1"}).Claimant(); got != "api:k1" {
		t.Errorf("Claimant without subject = %q, want api:k1", got)
	}
	if got := (workers.Reserve{Principal: "api:k1", Subject: "subagent:s"}).Claimant(); got != "subagent:s" {
		t.Errorf("Claimant with subject = %q, want subagent:s", got)
	}
}

// TestChildClaimRefuses checks ChildClaim.Refuses precedence across caller refusal, depth, and capacity.
func TestChildClaimRefuses(t *testing.T) {
	if workers.RefusedDepth != "delegation_depth_exceeded" || workers.RefusedCapacity != "delegation_capacity" {
		t.Errorf("RefusedDepth, RefusedCapacity = %q, %q", workers.RefusedDepth, workers.RefusedCapacity)
	}
	root, child := "root", "root/child:0123456789abcdef"
	cases := []struct {
		name      string
		claim     workers.ChildClaim
		execution string
		live      int
		want      string
	}{
		{"within limits", workers.ChildClaim{Children: 2, Depth: 1}, root, 1, ""},
		{"caller refusal first", workers.ChildClaim{Children: 2, Depth: 1, Refused: "session_closing"}, child, 5, "session_closing"},
		{"past depth limit", workers.ChildClaim{Children: 2, Depth: 1}, child, 0, workers.RefusedDepth},
		{"at depth limit", workers.ChildClaim{Children: 2, Depth: 2}, child, 0, ""},
		{"depth before capacity", workers.ChildClaim{Children: 1, Depth: 1}, child, 3, workers.RefusedDepth},
		{"at capacity", workers.ChildClaim{Children: 2, Depth: 1}, root, 2, workers.RefusedCapacity},
		{"past capacity", workers.ChildClaim{Children: 2, Depth: 1}, root, 3, workers.RefusedCapacity},
	}
	for _, c := range cases {
		if got := c.claim.Refuses(c.execution, c.live); got != c.want {
			t.Errorf("%s: Refuses = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestChildClaimScopeAndWire verifies child Scope construction and ChildReservation JSON serialization.
func TestChildClaimScopeAndWire(t *testing.T) {
	claim := workers.ChildClaim{Profile: "pr", PID: 42, Birth: 1.5, Principal: "subagent:s"}
	child := workers.Child{Session: "c1", Execution: "root/child:0123456789abcdef"}
	want := workers.Scope{Profile: "pr", Session: "c1", Execution: child.Execution, PID: 42, Birth: 1.5, Secret: "sixteen-or-more!"}
	if got := claim.Scope(child, "sixteen-or-more!"); got != want {
		t.Errorf("Scope = %+v, want %+v", got, want)
	}
	if got := workers.ReservePayload("sixteen-or-more!"); !reflect.DeepEqual(got, map[string]any{"secret": "sixteen-or-more!"}) {
		t.Errorf("ReservePayload = %v, want secret map", got)
	}
	for _, c := range []struct {
		result workers.ChildReservation
		wire   string
	}{
		{workers.ChildReservation{Child: &child}, `{"child":{"session_id":"c1","execution_id":"root/child:0123456789abcdef","generation":0}}`},
		{workers.ChildReservation{Refused: workers.RefusedCapacity}, `{"refused":"delegation_capacity"}`},
	} {
		data, err := json.Marshal(c.result)
		if err != nil || string(data) != c.wire {
			t.Errorf("%+v marshaled as %s (err=%v), want %s", c.result, data, err, c.wire)
		}
		var back workers.ChildReservation
		if err := json.Unmarshal([]byte(c.wire), &back); err != nil || !reflect.DeepEqual(back, c.result) {
			t.Errorf("%s unmarshaled as %+v (err=%v)", c.wire, back, err)
		}
	}
	if workers.ChildSecretMin != 16 || workers.ChildSecretMax != 256 {
		t.Errorf("ChildSecretMin, ChildSecretMax = %d, %d, want 16, 256", workers.ChildSecretMin, workers.ChildSecretMax)
	}
}

// TestUsagePayloads checks Usage and AuxUsage payload construction and key lists.
func TestUsagePayloads(t *testing.T) {
	if got := (workers.Usage{}).Payload(); len(got) != 0 {
		t.Errorf("empty Usage.Payload() = %v, want empty map", got)
	}
	zero := int64(0)
	if got := (workers.Usage{Input: &zero}).Payload(); !reflect.DeepEqual(got, map[string]any{"input_tokens": int64(0)}) {
		t.Errorf("zero-count Usage.Payload() = %v, want input_tokens=0", got)
	}
	count, cost, text, yes := int64(3), 0.25, "x", true
	full := workers.Usage{Input: &count, Output: &count, CacheRead: &count, CacheWrite: &count, Reasoning: &count, Calls: &count,
		Estimated: &cost, Actual: &cost, CostStatus: &text, CostSource: &text, Pricing: &text, Model: &text, Provider: &text,
		BaseURL: &text, Mode: &text, Absolute: &yes, Task: &text, Source: &text, Clock: &text}
	payload := full.Payload()
	if keys := slices.Sorted(maps.Keys(payload)); !slices.Equal(keys, slices.Sorted(slices.Values(workers.UsageKeys))) {
		t.Errorf("full Usage keys = %q, want %q", keys, workers.UsageKeys)
	}
	if len(workers.UsageKeys) != 19 {
		t.Errorf("UsageKeys has %d keys, want 19", len(workers.UsageKeys))
	}
	if payload["absolute"] != true || payload["estimated_cost_usd"] != 0.25 || payload["api_call_count"] != int64(3) ||
		payload["prompt_cache_clock"] != "x" {
		t.Errorf("unexpected full Usage payload: %v", payload)
	}

	if got := (workers.AuxUsage{}).Payload(); !reflect.DeepEqual(got, map[string]any{"task": ""}) {
		t.Errorf("empty AuxUsage.Payload() = %v, want task=\"\"", got)
	}
	aux := workers.AuxUsage{Task: "title", Input: &count, Output: &count, CacheRead: &count, CacheWrite: &count, Reasoning: &count,
		Calls: &count, Estimated: &cost, Model: &text, Provider: &text, BaseURL: &text}
	if keys := slices.Sorted(maps.Keys(aux.Payload())); !slices.Equal(keys, slices.Sorted(slices.Values(workers.AuxUsageKeys))) {
		t.Errorf("full AuxUsage keys = %q, want %q", keys, workers.AuxUsageKeys)
	}
	for _, key := range workers.AuxUsageKeys {
		if !slices.Contains(workers.UsageKeys, key) {
			t.Errorf("AuxUsageKeys entry %q missing from UsageKeys", key)
		}
	}
	if workers.UsageCountMax != 1<<53 || workers.UsageCostMax != 1e12 || workers.UsageTextMax != 4096 {
		t.Errorf("usage bounds = %v, %v, %v", workers.UsageCountMax, workers.UsageCostMax, workers.UsageTextMax)
	}
}

// TestExecutionVerbsSendTheProducerPayload checks canonical payloads and decoded responses for execution verbs.
func TestExecutionVerbsSendTheProducerPayload(t *testing.T) {
	ctx := context.Background()
	calls, tokens := int64(1), int64(3)
	cases := []struct {
		name      string
		answer    string
		run       func(p workers.Producer) (any, error)
		operation string
		payload   string
		want      any
	}{
		{"finish", `{"status":"terminal"}`, func(p workers.Producer) (any, error) { return nil, workers.Finish(ctx, p) },
			"execution.finish", `{}`, nil},
		{"usage", `{"value":null}`, func(p workers.Producer) (any, error) {
			return nil, workers.RecordUsage(ctx, p, workers.Usage{Input: &tokens, Calls: &calls})
		}, "usage.main", `{"api_call_count":1,"input_tokens":3}`, nil},
		{"auxiliary usage", `{"value":null}`, func(p workers.Producer) (any, error) {
			return nil, workers.RecordAuxUsage(ctx, p, workers.AuxUsage{Task: "title", Input: &tokens})
		}, "usage.auxiliary", `{"input_tokens":3,"task":"title"}`, nil},
		{"acquire", `{"value":true}`, func(p workers.Producer) (any, error) {
			return workers.AcquireTurnLease(ctx, p, workers.Lease{Holder: "h"})
		}, "turn.acquire", `{"holder":"h","ttl_seconds":300.0}`, true},
		{"renew", `{"value":false}`, func(p workers.Producer) (any, error) {
			return workers.RenewTurnLease(ctx, p, workers.Lease{Holder: "h", TTL: 5})
		}, "turn.renew", `{"holder":"h","ttl_seconds":5.0}`, false},
		{"cleanup", `{"released":true}`, func(p workers.Producer) (any, error) {
			return nil, workers.CleanupTurnLease(ctx, p, "sess-2", "h")
		}, "turn.cleanup", `{"holder":"h","target":"sess-2"}`, nil},
	}
	for _, c := range cases {
		producer := &executionsProducer{answer: c.answer}
		got, err := c.run(producer)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
		if len(producer.writes) != 1 || producer.writes[0].operation != c.operation || producer.writes[0].payload != c.payload {
			t.Errorf("%s sent %+v, want %s with %s", c.name, producer.writes, c.operation, c.payload)
		}
	}
}

// TestExecutionVerbsRefuseUnreadableAnswers verifies that malformed responses return fault.ErrPermanent and refusals propagate.
func TestExecutionVerbsRefuseUnreadableAnswers(t *testing.T) {
	ctx := context.Background()
	runs := map[string]func(p workers.Producer) error{
		"finish": func(p workers.Producer) error { return workers.Finish(ctx, p) },
		"usage":  func(p workers.Producer) error { return workers.RecordUsage(ctx, p, workers.Usage{}) },
		"acquire": func(p workers.Producer) error {
			_, err := workers.AcquireTurnLease(ctx, p, workers.Lease{Holder: "h"})
			return err
		},
		"cleanup": func(p workers.Producer) error { return workers.CleanupTurnLease(ctx, p, "t", "h") },
	}
	for name, answer := range map[string]string{"finish": `{"status":"running"}`, "usage": `{}`, "acquire": `{"value":"yes"}`,
		"cleanup": `{"value":null}`} {
		if err := runs[name](&executionsProducer{answer: answer}); !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("%s(%s) = %v, want ErrPermanent", name, answer, err)
		}
	}
	if err := runs["finish"](&executionsProducer{answer: `[]`}); !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("finish([]) = %v, want ErrPermanent", err)
	}
	stale := &fault.Stale{Kind: fault.StaleGeneration}
	for name, run := range runs {
		if err := run(&executionsProducer{refusal: stale}); !errors.Is(err, fault.ErrStaleGeneration) {
			t.Errorf("%s with stale refusal = %v, want stale_generation", name, err)
		}
	}
}

// TestOperationTables verifies ExecutionOperations and PersistOperations membership.
func TestOperationTables(t *testing.T) {
	executions := []string{"execution.finish", "usage.main", "usage.auxiliary", "turn.acquire", "turn.renew", "turn.cleanup"}
	if !slices.Equal(workers.ExecutionOperations(), executions) {
		t.Errorf("ExecutionOperations = %q, want %q", workers.ExecutionOperations(), executions)
	}
	if workers.OpChildReserve != "child.reserve" {
		t.Errorf("OpChildReserve = %q, want child.reserve", workers.OpChildReserve)
	}
	table := workers.PersistOperations()
	if len(table) != 43 {
		t.Errorf("PersistOperations has %d operations, want 43", len(table))
	}
	seen := map[string]bool{}
	for _, operation := range table {
		if seen[operation] {
			t.Errorf("PersistOperations contains duplicate %q", operation)
		}
		seen[operation] = true
	}
	for _, family := range [][]string{workers.SessionOperations(), workers.CompressionOperations(), workers.ReadOperations(),
		workers.CompactionOperations(), workers.ExecutionOperations()} {
		for _, operation := range family {
			if !seen[operation] {
				t.Errorf("PersistOperations is missing %q", operation)
			}
		}
	}
	for _, operation := range append(workers.DelegationOperations(), workers.OpChildReserve, "session.context", "turn.release",
		"compression.lock.release") {
		if seen[operation] {
			t.Errorf("PersistOperations should exclude %q", operation)
		}
	}
}

// TestScopeClaimIsAnAdoptionSecret checks that Scope.Claim satisfies SecretDigest and Proves.
func TestScopeClaimIsAnAdoptionSecret(t *testing.T) {
	claim, err := workers.Scope{Session: "sid", Execution: workers.AdmissionExecution("a"), Secret: workers.NewSecret()}.Claim(
		authority.PrincipalAPI.With("k1"))
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	digest, err := workers.SecretDigest(claim)
	if err != nil {
		t.Fatalf("SecretDigest: %v", err)
	}
	if ok, err := workers.Proves(digest, claim); err != nil || !ok {
		t.Errorf("Proves = %v, %v, want true", ok, err)
	}
	if decoded, err := jsonx.DecodeLoose([]byte(`"` + claim + `"`)); err != nil || decoded != claim {
		t.Errorf("claim %q is not valid JSON string: %v", claim, err)
	}
}
