package sessions

import (
	"errors"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// A snapshot of a session that did not exist carries nothing, and any snapshot of a session that existed passes
func TestCooldownSnapshotCheck(t *testing.T) {
	until := time.Unix(1767268800, 0)
	for label, snapshot := range map[string]CooldownSnapshot{
		"absent with a deadline": {Until: until},
		"absent with a failure":  {Error: "timed out"},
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

// A delivery is keyed by its delegation id and notice, never its text, an id that holds the separator can't meet another key, and a key
// needs its id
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
		t.Errorf("two deliveries share the key %q", first)
	}
	_, err := DeliveryKey("", "notice")
	invalidParams(t, err, "delegation_id", "a delivery without its delegation id")
	if key, err := CompletionKey("adm-1"); err != nil || key != "completion:adm-1" {
		t.Errorf("CompletionKey = %q, %v", key, err)
	}
	_, err = CompletionKey("")
	invalidParams(t, err, "admission", "a completion note without its input")
}

// A rewind with no turn to take back is an invalid_params refusal that callers find with errors.Is
func TestRewindTarget(t *testing.T) {
	invalidParams(t, ErrRewindTarget, "turn", "ErrRewindTarget")
	if !errors.Is(ErrRewindTarget, fault.ErrRefusal) {
		t.Error("ErrRewindTarget is not a refusal")
	}
	if !errors.Is(error(ErrRewindTarget), ErrRewindTarget) {
		t.Error("errors.Is does not find ErrRewindTarget")
	}
}

// A failed batch reads as its failure and keeps the outcomes that committed
func TestBatchError(t *testing.T) {
	failure := errors.New("disk is full")
	var err error = &BatchError{Done: []Outcome{{ID: 4, Disposition: BatchAppended}}, Err: failure}
	if !errors.Is(err, failure) || err.Error() != failure.Error() {
		t.Fatalf("the batch error hides its failure: %v", err)
	}
	var batch *BatchError
	if !errors.As(err, &batch) || len(batch.Done) != 1 || batch.Done[0].ID != 4 {
		t.Errorf("the batch error lost its outcomes: %+v", batch)
	}
}
