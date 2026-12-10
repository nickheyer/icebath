package keys

import (
	"runtime"
	"slices"
	"testing"
)

// Verify suspend uses leader+ctrl+z (since ctrl+z is bound to undo) and is unbound on Windows.
func TestSuspendIsCtrlZAfterTheLeader(t *testing.T) {
	m := Default()
	if got := m.Keys(SuspendID); len(got) != 0 {
		t.Errorf("SuspendID direct keys = %v, want empty", got)
	}
	second := m.After(Press("ctrl+z"))
	after := LeaderID + "." + SuspendID
	if runtime.GOOS == "windows" {
		if !second.Unknown() || m.Sequence(after) != "" {
			t.Errorf("After(ctrl+z) on Windows = %+v, Sequence = %q, want unknown/empty", second, m.Sequence(after))
		}
		return
	}
	if !slices.Equal(second.Targets, []string{SuspendID}) {
		t.Errorf("After(ctrl+z) targets = %v, want [%s]", second.Targets, SuspendID)
	}
	if got := m.Sequence(after); got != "ctrl+x ctrl+z" {
		t.Errorf("Sequence(%s) = %q, want %q", after, got, "ctrl+x ctrl+z")
	}
}
