package authority

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// refusedField reports whether err is an invalid_params refusal for field
func refusedField(err error, field string) bool {
	return errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, field, ""))
}

// TestDelegationRecordCheck checks the upstream record validation: an empty id and attempts below zero are refused, and a row with both
// in range passes.
func TestDelegationRecordCheck(t *testing.T) {
	if err := (&Delegation{ID: "", State: DelegationRunning}).Check(); !refusedField(err, "delegation_id") {
		t.Fatalf("a row with an empty id: %v, want invalid_params for delegation_id", err)
	}
	if err := (&Delegation{ID: "d", State: DelegationRunning, Attempts: -1}).Check(); !refusedField(err, "delivery_attempts") {
		t.Fatalf("a row with attempts below zero: %v, want invalid_params for delivery_attempts", err)
	}
	if err := (&Delegation{ID: "d", State: DelegationRunning, Delivery: DeliveryPending}).Check(); err != nil {
		t.Fatalf("a valid row: %v", err)
	}
}

// TestDelegationInputChecks checks the refusals that the ledger verbs give before their write: the identity of the unit, a state outside
// the vocabulary, and a delivery a completion or a recovery may not record, where an empty delivery is pending.
func TestDelegationInputChecks(t *testing.T) {
	long := strings.Repeat("d", IdentityMax+1)
	for _, id := range []string{"", long, "bad \xff"} {
		if err := (DelegationDispatch{ID: id}).Check(); !refusedField(err, "delegation_id") {
			t.Errorf("a dispatch with the id %.20q: %v, want invalid_params for delegation_id", id, err)
		}
		if err := (DelegationCompletion{ID: id, State: DelegationCompleted}).Check(); !refusedField(err, "delegation_id") {
			t.Errorf("a completion with the id %.20q: %v, want invalid_params for delegation_id", id, err)
		}
		if err := (DelegationRecovery{ID: id}).Check(); !refusedField(err, "delegation_id") {
			t.Errorf("a recovery with the id %.20q: %v, want invalid_params for delegation_id", id, err)
		}
	}
	if err := (DelegationDispatch{ID: "d-1"}).Check(); err != nil {
		t.Fatalf("a valid dispatch: %v", err)
	}
	for _, delivery := range []DeliveryState{"", DeliveryPending, DeliveryDelivered} {
		completion := DelegationCompletion{ID: "d-1", State: DelegationCompleted, Delivery: delivery}
		recovery := DelegationRecovery{ID: "d-1", ExpectedState: DelegationRunning, Delivery: delivery}
		if err := completion.Check(); err != nil {
			t.Errorf("a completion recorded as %q: %v", delivery, err)
		}
		if err := recovery.Check(); err != nil {
			t.Errorf("a recovery recorded as %q: %v", delivery, err)
		}
		want := delivery
		if want == "" {
			want = DeliveryPending
		}
		if completion.Deliver() != want || recovery.Deliver() != want {
			t.Errorf("a delivery of %q records %q and %q, want %q", delivery, completion.Deliver(), recovery.Deliver(), want)
		}
	}
	for _, delivery := range []DeliveryState{DeliveryDropped, "bogus"} {
		if err := (DelegationCompletion{ID: "d-1", State: DelegationCompleted, Delivery: delivery}).Check(); !refusedField(err, "delivery") {
			t.Errorf("a completion recorded as %q: %v, want invalid_params for delivery", delivery, err)
		}
		if err := (DelegationRecovery{ID: "d-1", Delivery: delivery}).Check(); !refusedField(err, "delivery") {
			t.Errorf("a recovery recorded as %q: %v, want invalid_params for delivery", delivery, err)
		}
	}
	for _, state := range []DelegationState{"", "finalizing"} {
		if err := (DelegationCompletion{ID: "d-1", State: state}).Check(); !refusedField(err, "state") {
			t.Errorf("a completion in the state %q: %v, want invalid_params for state", state, err)
		}
	}
}

// TestDelegationVocabulary pins the ledger states and deliveries in the order of the schema, the states a completion may carry, the one
// state in flight, and the refusals for a value outside each vocabulary.
func TestDelegationVocabulary(t *testing.T) {
	states := []DelegationState{"running", "stalling", "completed", "error", "failed", "failure", "timeout", "interrupted", "stalled",
		"unknown"}
	if !slices.Equal(DelegationStates(), states) {
		t.Fatalf("DelegationStates() = %v, want %v", DelegationStates(), states)
	}
	completions := []DelegationState{"completed", "error", "interrupted", "stalled", "unknown"}
	if !slices.Equal(CompletionStates(), completions) {
		t.Fatalf("CompletionStates() = %v, want %v", CompletionStates(), completions)
	}
	for _, state := range states {
		if !state.Valid() || state.Check("state") != nil || state.Finished() != (state != "running") ||
			state.Completion() != slices.Contains(completions, state) {
			t.Errorf("%s: valid %v, finished %v, completion %v", state, state.Valid(), state.Finished(), state.Completion())
		}
	}
	if DelegationState("finalizing").Valid() || !refusedField(DelegationState("finalizing").Check("state"), "state") {
		t.Fatal("a state outside the vocabulary passes")
	}
	deliveries := []DeliveryState{"pending", "delivered", "dropped"}
	if !slices.Equal(DeliveryStates(), deliveries) {
		t.Fatalf("DeliveryStates() = %v, want %v", DeliveryStates(), deliveries)
	}
	if want := []DeliveryState{"pending", "delivered"}; !slices.Equal(CompletionDeliveries(), want) {
		t.Fatalf("CompletionDeliveries() = %v, want %v", CompletionDeliveries(), want)
	}
	for _, delivery := range deliveries {
		if !delivery.Valid() || delivery.Check("delivery") != nil {
			t.Errorf("the delivery %s does not pass", delivery)
		}
	}
	if DeliveryState("sent").Valid() || !refusedField(DeliveryState("sent").Check("delivery"), "delivery") {
		t.Fatal("a delivery outside the vocabulary passes")
	}
}

// TestDelegationLimits pins the limits of the delegation ledger to the upstream values.
func TestDelegationLimits(t *testing.T) {
	if DelegationMaxDeliveries != 8 || DelegationMaxTerminal != 50 || DelegationMaxPending != 1000 || DelegationFinishedLimit != 20 {
		t.Fatalf("counts %d, %d, %d, %d; want 8, 50, 1000 and 20", DelegationMaxDeliveries, DelegationMaxTerminal, DelegationMaxPending,
			DelegationFinishedLimit)
	}
	durations := map[string][2]time.Duration{
		"claim stale":    {DelegationClaimStale, 300 * time.Second},
		"replay age":     {DelegationReplayMaxAge, 48 * 3600 * time.Second},
		"orphan stale":   {DelegationOrphanStale, 60 * time.Second},
		"retention":      {DelegationRetention, 7 * 24 * 3600 * time.Second},
		"failure window": {DelegationFailureWindow, 24 * 3600 * time.Second},
		"ledger wait":    {LedgerPatience, 10 * time.Second},
	}
	for name, pair := range durations {
		if pair[0] != pair[1] {
			t.Errorf("%s = %v, want %v", name, pair[0], pair[1])
		}
	}
}

// TestDelegationKeys pins the task, route and event keys a worker's dispatch and completion may carry.
func TestDelegationKeys(t *testing.T) {
	task := []string{"goal", "goals", "context", "toolsets", "role", "model", "is_batch", "task_indexes"}
	if !slices.Equal(DelegationTaskKeys(), task) {
		t.Fatalf("DelegationTaskKeys() = %v, want %v", DelegationTaskKeys(), task)
	}
	route := map[string]string{"session_key": "origin_session", "parent_session_id": "parent_session_id",
		"origin_ui_session_id": "origin_ui_session_id", "origin_session_id": "origin_session_id"}
	if !maps.Equal(DelegationRouteKeys(), route) {
		t.Fatalf("DelegationRouteKeys() = %v, want %v", DelegationRouteKeys(), route)
	}
	events := DelegationEventKeys()
	own := []string{"type", "delegation_id", "status", "completed_at", "dispatched_at", "summary", "error", "api_calls",
		"duration_seconds", "total_duration_seconds", "results", "live_transcripts", "group", "exit_reason",
		"stalled_after_quiet_seconds", "stall_threshold_seconds", "stall_phase", "stall_grace_seconds"}
	for _, key := range slices.Concat(task, slices.Collect(maps.Keys(route)), own) {
		if !slices.Contains(events, key) {
			t.Errorf("the event keys lack %q", key)
		}
	}
	if sorted := slices.Sorted(slices.Values(events)); len(slices.Compact(sorted)) != len(events) || len(events) != 30 {
		t.Fatalf("%d event keys, want 30 keys with none twice", len(events))
	}
}

// TestHandoffVocabulary pins the handoff states, which of them may request a new handoff, and the cut of a handoff error.
func TestHandoffVocabulary(t *testing.T) {
	if want := []HandoffStatus{"pending", "running", "completed", "failed"}; !slices.Equal(HandoffStatuses(), want) {
		t.Fatalf("HandoffStatuses() = %v, want %v", HandoffStatuses(), want)
	}
	requestable := map[HandoffStatus]bool{"": true, HandoffPending: false, HandoffRunning: false, HandoffCompleted: true,
		HandoffFailed: true}
	for state, want := range requestable {
		if state.Requestable() != want {
			t.Errorf("%q requestable %v, want %v", state, state.Requestable(), want)
		}
	}
	for _, state := range HandoffStatuses() {
		if !state.Valid() || state.Check("only") != nil {
			t.Errorf("the state %s does not pass", state)
		}
	}
	if HandoffStatus("moving").Valid() || !refusedField(HandoffStatus("moving").Check("only"), "only") {
		t.Fatal("a handoff state outside the vocabulary passes")
	}
	if got := HandoffError(strings.Repeat("e", 600)); got != strings.Repeat("e", 500) || HandoffErrorMax != 500 {
		t.Fatalf("a long handoff error kept %d characters, want 500", len(got))
	}
	if got := HandoffError(strings.Repeat("ü", 501)); got != strings.Repeat("ü", 500) {
		t.Fatalf("a long handoff error of two-byte characters kept %d bytes, want 500 characters", len(got))
	}
	if got := HandoffError("lost \xff"); got != "lost �" {
		t.Fatalf("HandoffError of a bad byte = %q", got)
	}
}

// TestOrphanSweepSelected checks the upstream rule of the orphan sweep: a lost unit is taken up whoever owns it, an excluded unit is
// skipped, and any other unit is taken up when its owner is gone, an empty owner standing for a row that no process owns.
func TestOrphanSweepSelected(t *testing.T) {
	sweep := OrphanSweep{Exclude: []string{"d-mine", "d-lost"}, Dead: []string{"gone", ""}, Lost: []string{"d-lost"}}
	cases := []struct {
		id, owner string
		want      bool
	}{
		{"d-lost", "live", true},
		{"d-mine", "gone", false},
		{"d-other", "gone", true},
		{"d-other", "", true},
		{"d-other", "live", false},
	}
	for _, c := range cases {
		if got := sweep.Selected(c.id, c.owner); got != c.want {
			t.Errorf("Selected(%q, %q) = %v, want %v", c.id, c.owner, got, c.want)
		}
	}
	if (OrphanSweep{}).Selected("d", "") {
		t.Fatal("a sweep with no dead owner takes up a row")
	}
}

// TestFinishedQueryMost checks the limit of a finished read: the query's own, and 20 when it sets none.
func TestFinishedQueryMost(t *testing.T) {
	for limit, want := range map[int]int{0: 20, -1: 20, 1: 1, 5: 5, 200: 200} {
		if got := (FinishedQuery{Limit: limit}).Most(); got != want {
			t.Errorf("a limit of %d reads %d rows, want %d", limit, got, want)
		}
	}
}
