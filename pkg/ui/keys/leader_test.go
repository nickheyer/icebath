package keys

import (
	"runtime"
	"slices"
	"testing"
)

// Suspending to the shell has no direct key because ctrl+z means undo wherever the user types text. It is ctrl+z after the leader, the same
// key that Emacs uses after its own ctrl+x. Windows has no job control, so suspending has no keys there.
func TestSuspendIsCtrlZAfterTheLeader(t *testing.T) {
	m := Default()
	if got := m.Keys(SuspendID); len(got) != 0 {
		t.Errorf("suspending has its own keys %v", got)
	}
	second := m.After(Press("ctrl+z"))
	after := LeaderID + "." + SuspendID
	if runtime.GOOS == "windows" {
		if !second.Unknown() || m.Sequence(after) != "" {
			t.Errorf("ctrl+z after the leader asks for %+v on Windows, spelled %q", second, m.Sequence(after))
		}
		return
	}
	if !slices.Equal(second.Targets, []string{SuspendID}) {
		t.Errorf("ctrl+z after the leader asks for %+v, want %s", second, SuspendID)
	}
	if got := m.Sequence(after); got != "ctrl+x ctrl+z" {
		t.Errorf("suspending is spelled %q, want ctrl+x ctrl+z", got)
	}
}
