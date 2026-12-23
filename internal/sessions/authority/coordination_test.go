package authority

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// refusedField reports whether err is an invalid_params refusal for field.
func refusedField(err error, field string) bool {
	return errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, field, ""))
}

// TestDelegationRecordCheck verifies validation of Delegation ID and non-negative Attempts.
func TestDelegationRecordCheck(t *testing.T) {
	if err := (&Delegation{ID: "", State: DelegationRunning}).Check(); !refusedField(err, "delegation_id") {
		t.Fatalf("empty id = %v, want invalid_params for delegation_id", err)
	}
	if err := (&Delegation{ID: "d", State: DelegationRunning, Attempts: -1}).Check(); !refusedField(err, "delivery_attempts") {
		t.Fatalf("negative attempts = %v, want invalid_params for delivery_attempts", err)
	}
	if err := (&Delegation{ID: "d", State: DelegationRunning, Delivery: DeliveryPending}).Check(); err != nil {
		t.Fatalf("valid row Check() = %v", err)
	}
}

// TestDelegationInputChecks verifies validation of dispatch, completion, and recovery inputs.
func TestDelegationInputChecks(t *testing.T) {
	long := strings.Repeat("d", IdentityMax+1)
	for _, id := range []string{"", long, "bad \xff"} {
		if err := (DelegationDispatch{ID: id}).Check(); !refusedField(err, "delegation_id") {
			t.Errorf("dispatch id %.20q = %v, want invalid_params for delegation_id", id, err)
		}
		if err := (DelegationCompletion{ID: id, State: DelegationCompleted}).Check(); !refusedField(err, "delegation_id") {
			t.Errorf("completion id %.20q = %v, want invalid_params for delegation_id", id, err)
		}
		if err := (DelegationRecovery{ID: id}).Check(); !refusedField(err, "delegation_id") {
			t.Errorf("recovery id %.20q = %v, want invalid_params for delegation_id", id, err)
		}
	}
	if err := (DelegationDispatch{ID: "d-1"}).Check(); err != nil {
		t.Fatalf("valid dispatch Check() = %v", err)
	}
	for _, delivery := range []DeliveryState{"", DeliveryPending, DeliveryDelivered} {
		completion := DelegationCompletion{ID: "d-1", State: DelegationCompleted, Delivery: delivery}
		recovery := DelegationRecovery{ID: "d-1", ExpectedState: DelegationRunning, Delivery: delivery}
		if err := completion.Check(); err != nil {
			t.Errorf("completion delivery %q Check() = %v", delivery, err)
		}
		if err := recovery.Check(); err != nil {
			t.Errorf("recovery delivery %q Check() = %v", delivery, err)
		}
		want := delivery
		if want == "" {
			want = DeliveryPending
		}
		if completion.Deliver() != want || recovery.Deliver() != want {
			t.Errorf("Deliver(%q) = %q, %q; want %q", delivery, completion.Deliver(), recovery.Deliver(), want)
		}
	}
	for _, delivery := range []DeliveryState{DeliveryDropped, "bogus"} {
		if err := (DelegationCompletion{ID: "d-1", State: DelegationCompleted, Delivery: delivery}).Check(); !refusedField(err, "delivery") {
			t.Errorf("completion delivery %q = %v, want invalid_params for delivery", delivery, err)
		}
		if err := (DelegationRecovery{ID: "d-1", Delivery: delivery}).Check(); !refusedField(err, "delivery") {
			t.Errorf("recovery delivery %q = %v, want invalid_params for delivery", delivery, err)
		}
	}
	for _, state := range []DelegationState{"", "finalizing"} {
		if err := (DelegationCompletion{ID: "d-1", State: state}).Check(); !refusedField(err, "state") {
			t.Errorf("completion state %q = %v, want invalid_params for state", state, err)
		}
	}
}

// TestDelegationVocabulary pins delegation and delivery state sets and completion helpers.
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
			t.Errorf("%s: Valid=%v Finished=%v Completion=%v", state, state.Valid(), state.Finished(), state.Completion())
		}
	}
	if DelegationState("finalizing").Valid() || !refusedField(DelegationState("finalizing").Check("state"), "state") {
		t.Fatal("invalid delegation state unexpectedly accepted")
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
			t.Errorf("delivery %s validation failed", delivery)
		}
	}
	if DeliveryState("sent").Valid() || !refusedField(DeliveryState("sent").Check("delivery"), "delivery") {
		t.Fatal("invalid delivery state unexpectedly accepted")
	}
}

// TestDelegationLimits pins delegation ledger count and duration constants.
func TestDelegationLimits(t *testing.T) {
	if DelegationMaxDeliveries != 8 || DelegationMaxTerminal != 50 || DelegationMaxPending != 1000 || DelegationFinishedLimit != 20 {
		t.Fatalf("counts=%d,%d,%d,%d; want 8,50,1000,20", DelegationMaxDeliveries, DelegationMaxTerminal, DelegationMaxPending,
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

// TestDelegationKeys pins allowed task, route, and event keys for delegation dispatches and completions.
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
			t.Errorf("DelegationEventKeys missing %q", key)
		}
	}
	if sorted := slices.Sorted(slices.Values(events)); len(slices.Compact(sorted)) != len(events) || len(events) != 30 {
		t.Fatalf("got %d event keys, want 30 unique keys", len(events))
	}
}

// TestHandoffVocabulary pins handoff states, Requestable transitions, and HandoffError truncation.
func TestHandoffVocabulary(t *testing.T) {
	if want := []HandoffStatus{"pending", "running", "completed", "failed"}; !slices.Equal(HandoffStatuses(), want) {
		t.Fatalf("HandoffStatuses() = %v, want %v", HandoffStatuses(), want)
	}
	requestable := map[HandoffStatus]bool{"": true, HandoffPending: false, HandoffRunning: false, HandoffCompleted: true,
		HandoffFailed: true}
	for state, want := range requestable {
		if state.Requestable() != want {
			t.Errorf("%q Requestable() = %v, want %v", state, state.Requestable(), want)
		}
	}
	for _, state := range HandoffStatuses() {
		if !state.Valid() || state.Check("only") != nil {
			t.Errorf("state %s validation failed", state)
		}
	}
	if HandoffStatus("moving").Valid() || !refusedField(HandoffStatus("moving").Check("only"), "only") {
		t.Fatal("invalid handoff state unexpectedly accepted")
	}
	if got := HandoffError(strings.Repeat("e", 600)); got != strings.Repeat("e", 500) || HandoffErrorMax != 500 {
		t.Fatalf("HandoffError length = %d, want 500", len(got))
	}
	if got := HandoffError(strings.Repeat("ü", 501)); got != strings.Repeat("ü", 500) {
		t.Fatalf("multi-byte HandoffError bytes = %d, want 500 runes", len(got))
	}
	if got := HandoffError("lost \xff"); got != "lost �" {
		t.Fatalf("HandoffError of a bad byte = %q", got)
	}
}

// TestOrphanSweepSelected verifies OrphanSweep.Selected selection rules for Lost, Exclude, and Dead owners.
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
		t.Fatal("empty OrphanSweep selected unowned row")
	}
}

// TestFinishedQueryMost verifies FinishedQuery.Most default and explicit limits.
func TestFinishedQueryMost(t *testing.T) {
	for limit, want := range map[int]int{0: 20, -1: 20, 1: 1, 5: 5, 200: 200} {
		if got := (FinishedQuery{Limit: limit}).Most(); got != want {
			t.Errorf("Most(%d) = %d, want %d", limit, got, want)
		}
	}
}
