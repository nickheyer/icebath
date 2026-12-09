package authority

import (
	"errors"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// TestExpected checks the input rule the runtime contract pins before the store: a negative expected revision or expected generation is
// an invalid_params refusal for its field, while zero and above pass, because a session with no turn yet is at generation 0.
func TestExpected(t *testing.T) {
	for _, revision := range []Revision{0, 1, 42} {
		if err := revision.Expected(); err != nil {
			t.Errorf("Revision(%d).Expected() = %v, want nil", revision, err)
		}
	}
	for _, generation := range []Generation{0, 1, 42} {
		if err := generation.Expected(); err != nil {
			t.Errorf("Generation(%d).Expected() = %v, want nil", generation, err)
		}
	}
	if err := Revision(-1).Expected(); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "expected_revision", "")) {
		t.Errorf("Revision(-1).Expected() = %v, want an invalid_params refusal for expected_revision", err)
	}
	if err := Generation(-1).Expected(); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "expected_generation", "")) {
		t.Errorf("Generation(-1).Expected() = %v, want an invalid_params refusal for expected_generation", err)
	}
}

// TestFenceValues checks that the counters print in decimal and that fences compare by value.
func TestFenceValues(t *testing.T) {
	if Epoch(7).String() != "7" || Revision(-2).String() != "-2" || Generation(0).String() != "0" {
		t.Errorf("the counters print as %s, %s and %s, want 7, -2 and 0", Epoch(7), Revision(-2), Generation(0))
	}
	if (Fence{Epoch: 3, Generation: 9}) != (Fence{3, 9}) || (Fence{Epoch: 3, Generation: 9}) == (Fence{Epoch: 3, Generation: 10}) {
		t.Error("fences do not compare by their epoch and generation")
	}
}
