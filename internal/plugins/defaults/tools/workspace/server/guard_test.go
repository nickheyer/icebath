package server

import "testing"

// TestGuardedSeesDoubledSeparators verifies that a guarded file stays guarded when a joined path doubles or trails a separator, as
// renaming through a folder linked to the root once produced.
func TestGuardedSeesDoubledSeparators(t *testing.T) {
	for p, want := range map[string]bool{"//etc/sudoers": true, "/etc//sudoers.d/extra": true, "/home/user-a//.bashrc": true,
		"/etc/sudoers/": true, "/home/user-a/notes.txt": false} {
		if got := guarded(p, "/home/user-a/"); got != want {
			t.Errorf("guarded(%q) = %v, want %v", p, got, want)
		}
	}
}
