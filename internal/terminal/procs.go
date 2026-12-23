package terminal

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Alive reports whether pid is running and not a zombie.
func Alive(pid int) bool { return alive(pid) }

// Cmdline returns the command-line arguments of pid, or nil if unavailable.
func Cmdline(pid int) []string { return cmdline(pid) }

// Pids returns a sorted list of all running process IDs.
func Pids() []int {
	table := proc.Processes()
	pids := make([]int, 0, len(table))
	for pid := range table {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids
}

// Terminate stops pid and its tree after verifying start time (0 skips check), sending SIGTERM (to leader first if leaderFirst),
// waiting for the grace period, then SIGKILL.
func (t *Terminal) Terminate(cfg *config.Config, pid int, start int64, leaderFirst bool) {
	t.Jobs.terminate(cfg, pid, start, leaderFirst)
}
