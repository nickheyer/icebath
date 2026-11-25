//go:build windows

package terminal

import (
	"os"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"
)

// Keeps the processes icebath started dying with it, however it ends, as the process groups do on the other systems: the job that holds an
// owned process's tree (trees_windows.go) ends every process in it once its last handle closes, which Windows does as icebath exits or is
// killed. The kernel does the watching, so nothing more is kept here; a tree let go keeps running
type Supervisor struct{}

func NewSupervisor() *Supervisor { return &Supervisor{} }

// Has the tree of each process end with icebath, a process no job holds yet taken into one with the descendants it has; one that ended, or
// that Windows does not let a job take, is left as it is, the second said in the log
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
					log.Warn().Int("pid", pid).Err(err).Msg("A process icebath started could not be made to end with it")
				}
				continue
			}
		}
		if t.owned {
			continue
		}
		if err := limitJob(t.job, jobLimits|windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE); err != nil {
			log.Warn().Int("pid", pid).Err(err).Msg("A process icebath started could not be made to end with it")
			continue
		}
		t.owned = true
	}
}

// Lets the trees go, ended or taken by another owner: each job stops ending what it holds with icebath, and a tree no process is left in
// is closed
func (*Supervisor) Release(pids ...int) {
	trees.Lock()
	defer trees.Unlock()
	for _, pid := range pids {
		t := trees.held[pid]
		if t == nil || !t.owned {
			continue
		}
		if err := limitJob(t.job, jobLimits); err != nil {
			log.Warn().Int("pid", pid).Err(err).Msg("A process icebath let go may still end with it")
			continue
		}
		t.owned = false
	}
	pruneTreesLocked()
}
