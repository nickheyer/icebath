package proc

import "os/exec"

// Tree manages a command and all of its descendants as a single killable unit.
// A zero Tree starts its command with cmd.Start and terminates any surviving descendants when
// Wait or Close finishes.
//
// On Unix, the command leads its own process group. On Windows, the command starts suspended
// inside a Job Object so every descendant belongs to the job from the start.
//
// Each Tree manages a single command lifecycle: Start, Wait, and Close.
type Tree struct {
	// Begin overrides cmd.Start (for example fence.Start). A nil Begin calls cmd.Start directly.
	Begin func(cmd *exec.Cmd) error
	// Lasting leaves surviving descendants running after Wait or Close completes. Kill still terminates everything.
	Lasting bool
	treeState
}

// begin starts cmd using t.Begin if set, or cmd.Start otherwise.
func (t *Tree) begin(cmd *exec.Cmd) error {
	if t.Begin != nil {
		return t.Begin(cmd)
	}
	return cmd.Start()
}
