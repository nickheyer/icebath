//go:build windows

package terminal

import (
	"os"

	"github.com/rs/zerolog/log"
)

// Supervisor makes the tracked process trees (trees_windows.go) end with the last handle on their job objects, so they terminate when
// icebath exits.
type Supervisor struct {
	// Optional test hook that intercepts register/unregister updates.
	observe func(verb string, pids []int)
}

func NewSupervisor() *Supervisor { return &Supervisor{} }

// Own attaches each process tree to a job configured to terminate on close.
func (s *Supervisor) Own(pids ...int) {
	if s.observe != nil {
		s.observe("register", pids)
		return
	}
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
		if !t.Lasting {
			continue
		}
		if err := t.Last(false); err != nil {
			log.Warn().Int("pid", pid).Err(err).Msg("Failed to configure process tree to terminate on exit")
		}
	}
}

// Release clears KILL_ON_JOB_CLOSE on each tracked process tree and prunes finished trees.
func (s *Supervisor) Release(pids ...int) {
	if s.observe != nil {
		s.observe("unregister", pids)
		return
	}
	trees.Lock()
	defer trees.Unlock()
	for _, pid := range pids {
		t := trees.held[pid]
		if t == nil || t.Lasting {
			continue
		}
		if err := t.Last(true); err != nil {
			log.Warn().Int("pid", pid).Err(err).Msg("Released process tree may still terminate on exit")
		}
	}
	pruneTreesLocked()
}
