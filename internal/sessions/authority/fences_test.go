package authority

import (
	"errors"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// TestExpected verifies that negative revisions and generations return invalid_params while zero and positive values pass.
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
		t.Errorf("Revision(-1).Expected() = %v, want invalid_params for expected_revision", err)
	}
	if err := Generation(-1).Expected(); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "expected_generation", "")) {
		t.Errorf("Generation(-1).Expected() = %v, want invalid_params for expected_generation", err)
	}
}

// TestFenceValues checks base-10 counter formatting and Fence value equality.
func TestFenceValues(t *testing.T) {
	if Epoch(7).String() != "7" || Revision(-2).String() != "-2" || Generation(0).String() != "0" {
		t.Errorf("String() = %s, %s, %s; want 7, -2, 0", Epoch(7), Revision(-2), Generation(0))
	}
	if (Fence{Epoch: 3, Generation: 9}) != (Fence{3, 9}) || (Fence{Epoch: 3, Generation: 9}) == (Fence{Epoch: 3, Generation: 10}) {
		t.Error("Fence equality mismatch")
	}
}
