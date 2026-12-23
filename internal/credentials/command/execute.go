package command

import (
	"os/exec"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// execute runs cmd in a tracked process tree so cancellation or timeout terminates its children together.
// Background processes spawned before a normal exit stay running, allowing credential helpers to keep vault agents alive.
func execute(cmd *exec.Cmd) error {
	tree := &proc.Tree{Lasting: true}
	cmd.Cancel = tree.Kill
	if err := tree.Start(cmd); err != nil {
		return err
	}
	defer tree.Close()
	if err := tree.Held(); err != nil {
		log.Debug().Err(err).Msg("Key command runs without a job object, so cancelling it ends only the children still traced to it")
	}
	return tree.Wait()
}
