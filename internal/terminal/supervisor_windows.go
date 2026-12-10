//go:build windows

package terminal

import (
	"os"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"
)

// Supervisor configures Windows job objects (trees_windows.go) with KILL_ON_JOB_CLOSE so tracked process trees terminate when icebath exits.
type Supervisor struct{}

func NewSupervisor() *Supervisor { return &Supervisor{} }

// Own attaches each process tree to a job configured to terminate on close.
func (*Supervisor) Own(pids ...int) {
	trees.Lock()
	defer trees.Unlock()
	pruneTreesLocked()
	for _, pid := range pids {
		if pid <= 0 || pid == os.Getpid() {
			continue
		}
		t := trees.held[pid]
		if t == nil {
			var err error
			if t, err = adoptLocked(pid); err != nil {
				if Running(pid) {
					log.Warn().Int("pid", pid).Err(err).Msg("Failed to configure process tree to terminate on exit")
				}
				continue
			}
		}
		if t.owned {
			continue
		}
		if err := limitJob(t.job, jobLimits|windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE); err != nil {
			log.Warn().Int("pid", pid).Err(err).Msg("Failed to configure process tree to terminate on exit")
			continue
		}
		t.owned = true
	}
}

// Release clears KILL_ON_JOB_CLOSE on each tracked process tree and prunes finished trees.
func (*Supervisor) Release(pids ...int) {
	trees.Lock()
	defer trees.Unlock()
	for _, pid := range pids {
		t := trees.held[pid]
		if t == nil || !t.owned {
			continue
		}
		if err := limitJob(t.job, jobLimits); err != nil {
			log.Warn().Int("pid", pid).Err(err).Msg("Released process tree may still terminate on exit")
			continue
		}
		t.owned = false
	}
	pruneTreesLocked()
}
