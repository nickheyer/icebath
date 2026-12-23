package sessions

import (
	"errors"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// TestCooldownSnapshotCheck verifies CooldownSnapshot.Check rejects deadlines or errors on missing sessions.
func TestCooldownSnapshotCheck(t *testing.T) {
	until := time.Unix(1767268800, 0)
	for label, snapshot := range map[string]CooldownSnapshot{
		"absent with deadline": {Until: until},
		"absent with error":    {Error: "timed out"},
	} {
		invalidParams(t, snapshot.Check(), "cooldown", label)
	}
	for label, snapshot := range map[string]CooldownSnapshot{
		"absent":             {},
		"present and empty":  {Present: true},
		"present and filled": {Present: true, Until: until, Error: "timed out"},
	} {
		if err := snapshot.Check(); err != nil {
			t.Errorf("%s: %v", label, err)
		}
	}
}

// TestOnceKeys verifies DeliveryKey escaping, collision avoidance, and required ID validation.
func TestOnceKeys(t *testing.T) {
	for _, pair := range [][3]string{
		{"d1", "", "delegation:d1:"},
		{"d1", "progress", "delegation:d1:progress"},
		{"a:b", "", "delegation:a%3Ab:"},
		{"50%", "x", "delegation:50%25:x"},
	} {
		key, err := DeliveryKey(pair[0], pair[1])
		if err != nil || key != pair[2] {
			t.Errorf("DeliveryKey(%q, %q) = %q, %v; want %q", pair[0], pair[1], key, err, pair[2])
		}
	}
	first, _ := DeliveryKey("a:b", "")
	second, _ := DeliveryKey("a", "b:")
	if first == second {
		t.Errorf("keys collided: %q", first)
	}
	_, err := DeliveryKey("", "notice")
	invalidParams(t, err, "delegation_id", "delivery without delegation_id")
	if key, err := CompletionKey("adm-1"); err != nil || key != "completion:adm-1" {
		t.Errorf("CompletionKey = %q, %v", key, err)
	}
	_, err = CompletionKey("")
	invalidParams(t, err, "admission", "completion note without admission")
}

// TestRewindTarget verifies ErrRewindTarget fault classification.
func TestRewindTarget(t *testing.T) {
	invalidParams(t, ErrRewindTarget, "turn", "ErrRewindTarget")
	if !errors.Is(ErrRewindTarget, fault.ErrRefusal) {
		t.Error("ErrRewindTarget is not a refusal")
	}
	if !errors.Is(error(ErrRewindTarget), ErrRewindTarget) {
		t.Error("errors.Is failed to match ErrRewindTarget")
	}
}

// TestBatchError verifies Error(), Unwrap(), and Done preservation on BatchError.
func TestBatchError(t *testing.T) {
	failure := errors.New("disk is full")
	var err error = &BatchError{Done: []Outcome{{ID: 4, Disposition: BatchAppended}}, Err: failure}
	if !errors.Is(err, failure) || err.Error() != failure.Error() {
		t.Fatalf("BatchError hid underlying error: %v", err)
	}
	var batch *BatchError
	if !errors.As(err, &batch) || len(batch.Done) != 1 || batch.Done[0].ID != 4 {
		t.Errorf("BatchError lost outcomes: %+v", batch)
	}
}
