package sessions

import (
	"errors"
	"os"
	"testing"
)

// The rescue failures keep their family: each kind is a kind of ErrRecovery, a failure made with a kind matches it and the kinds above
// it, and the error it wraps stays in its chain
func TestRecoveryKinds(t *testing.T) {
	for _, kind := range []*RecoveryKind{ErrRecoverySafety, ErrRecoverySource} {
		if !errors.Is(kind, ErrRecovery) || errors.Is(ErrRecovery, kind) {
			t.Fatalf("%v and ErrRecovery do not match in one direction only", kind)
		}
	}
	if errors.Is(ErrRecoverySafety, ErrRecoverySource) || errors.Is(ErrRecoverySource, ErrRecoverySafety) {
		t.Fatal("the two kinds match each other")
	}
	cause := os.ErrNotExist
	failed := ErrRecoverySafety.With("The rescue output already exists.", cause)
	if failed.Error() != "The rescue output already exists." {
		t.Fatalf("the failure says %q", failed.Error())
	}
	if !errors.Is(failed, ErrRecoverySafety) || !errors.Is(failed, ErrRecovery) || errors.Is(failed, ErrRecoverySource) {
		t.Fatalf("the failure matches the wrong kinds: %v", failed)
	}
	if !errors.Is(failed, cause) {
		t.Fatal("the failure lost the error it wraps")
	}
	if bare := ErrRecovery.With("The rescue stopped.", nil); !errors.Is(bare, ErrRecovery) || errors.Unwrap(bare) != nil {
		t.Fatalf("a failure with no cause is %v", bare)
	}
}

// A probe that could not run is neither healthy nor damage, and a passed probe is healthy
func TestVerdict(t *testing.T) {
	if !(Verdict{}).Healthy() {
		t.Fatal("a passed probe is not healthy")
	}
	if (Verdict{Reason: "The database disk image is malformed."}).Healthy() {
		t.Fatal("a damaged store is healthy")
	}
	if (Verdict{Reason: "The probe copy could not be made.", Unavailable: true}).Healthy() {
		t.Fatal("a probe that could not run is healthy")
	}
}
