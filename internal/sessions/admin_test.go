package sessions

import (
	"errors"
	"os"
	"testing"
)

// TestRecoveryKinds verifies parent-child matching and error wrapping for RecoveryKind.
func TestRecoveryKinds(t *testing.T) {
	for _, kind := range []*RecoveryKind{ErrRecoverySafety, ErrRecoverySource} {
		if !errors.Is(kind, ErrRecovery) || errors.Is(ErrRecovery, kind) {
			t.Fatalf("%v and ErrRecovery should match in one direction only", kind)
		}
	}
	if errors.Is(ErrRecoverySafety, ErrRecoverySource) || errors.Is(ErrRecoverySource, ErrRecoverySafety) {
		t.Fatal("ErrRecoverySafety and ErrRecoverySource must be distinct")
	}
	cause := os.ErrNotExist
	failed := ErrRecoverySafety.With("The rescue output already exists.", cause)
	if failed.Error() != "The rescue output already exists." {
		t.Fatalf("failed.Error() = %q, want %q", failed.Error(), "The rescue output already exists.")
	}
	if !errors.Is(failed, ErrRecoverySafety) || !errors.Is(failed, ErrRecovery) || errors.Is(failed, ErrRecoverySource) {
		t.Fatalf("unexpected kind match for %v", failed)
	}
	if !errors.Is(failed, cause) {
		t.Fatal("failed error did not wrap cause")
	}
	if bare := ErrRecovery.With("The rescue stopped.", nil); !errors.Is(bare, ErrRecovery) || errors.Unwrap(bare) != nil {
		t.Fatalf("unexpected wrapped error for nil cause: %v", bare)
	}
}

// TestVerdict verifies Verdict.Healthy behavior.
func TestVerdict(t *testing.T) {
	if !(Verdict{}).Healthy() {
		t.Fatal("empty Verdict should be healthy")
	}
	if (Verdict{Reason: "The database disk image is malformed."}).Healthy() {
		t.Fatal("Verdict with Reason should not be healthy")
	}
	if (Verdict{Reason: "The probe copy could not be made.", Unavailable: true}).Healthy() {
		t.Fatal("unavailable Verdict should not be healthy")
	}
}
