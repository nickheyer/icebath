package terminal

import (
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// RemoteKillTimeout bounds one remote kill round trip; the kill script's own TERM grace is one second.
const RemoteKillTimeout = 5 * time.Second

// ExecPidfile returns a fresh path under temp for a command's recorded shell pid.
func ExecPidfile(temp string) string {
	return strings.TrimRight(temp, "/") + "/.icebath-exec-" + strs.Random(16) + ".pid"
}

// RecordExecGroup wraps script so its shell records its pid in pidfile for ExecGroupKill. Killing the local client of a spawn-per-call
// backend (ssh, docker exec) does not signal the command it started on the other side, so a timed-out or interrupted command would keep
// running there. A kill can land before the shell recorded its pid: the kill first leaves a .stop marker and then reads the pid, while
// the shell first records its pid and then checks the marker, so whichever runs second sees the other's write. The command runs in a
// subshell, so the record is removed even when it sets its own EXIT trap or execs.
func RecordExecGroup(script, pidfile string) string {
	q := strs.Quote(pidfile)
	return "{ echo $$ > " + q + "; } 2>/dev/null\n" +
		"if [ -e " + q + ".stop ]; then rm -f " + q + " " + q + ".stop; exit 130; fi\n(\n" + script + "\n)\n" +
		"__icebath_exec_rc=$?\nrm -f " + q + "\nexit $__icebath_exec_rc"
}

// ExecGroupKill returns the bash script that kills the process group RecordExecGroup recorded in pidfile: ps resolves the group when the
// shell is not its leader, otherwise the pid's own group, then the pid alone; TERM, up to a second of grace, then KILL. A hard exit uses
// the same TERM first: the kill runs in its own session on the far side, so this computer exiting does not cut its grace.
func ExecGroupKill(pidfile string) string {
	q := strs.Quote(pidfile)
	return ": 2>/dev/null > " + q + ".stop; p=$(cat " + q + ` 2>/dev/null); [ -n "$p" ] || exit 0; rm -f ` + q + " " + q + ".stop; " +
		`g=$(ps -o pgid= -p "$p" 2>/dev/null | tr -d " "); t=-${g:-$p}; ` +
		`kill -TERM -- "$t" 2>/dev/null || { t=$p; kill -TERM "$t" 2>/dev/null; } || exit 0; ` +
		`for _ in 1 2 3 4 5 6 7 8 9 10; do kill -0 -- "$t" 2>/dev/null || exit 0; sleep 0.1; done; ` +
		`kill -KILL -- "$t" 2>/dev/null; exit 0`
}

// RemoteKill is a kill running on the far side of a backend's exec channel.
type RemoteKill struct {
	done chan struct{}
}

// Done is closed when the kill finished or was abandoned.
func (k *RemoteKill) Done() <-chan struct{} { return k.done }

// LaunchRemoteKill starts argv, a kill that runs on the far side (ssh ... bash -c, docker exec ...), and returns at once. A kill that
// waited for its round trip would make timeouts late and serialize shutdown; a goroutine reaps the client instead and kills it after
// timeout so a dead link cannot leave it behind. Its own session lets it finish if this computer exits first.
func LaunchRemoteKill(argv, env []string, timeout time.Duration, label string) *RemoteKill {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	NewSession(cmd)
	proc.HideWindow(cmd)
	if err := cmd.Start(); err != nil {
		log.Debug().Err(err).Str("kill", label).Msg("Remote kill could not start")
		return nil
	}
	k := &RemoteKill{done: make(chan struct{})}
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
	}()
	go func() {
		defer close(k.done)
		select {
		case <-exited:
		case <-time.After(timeout):
			log.Debug().Str("kill", label).Dur("timeout", timeout).Msg("Remote kill did not finish in time, so it was abandoned")
			cmd.Process.Kill()
			select {
			case <-exited:
			case <-time.After(time.Second):
			}
		}
	}()
	return k
}

// RemoteKills tracks the remote kills a backend launched, so a teardown about to close the transport they travel over can let them
// land first.
type RemoteKills struct {
	mu      sync.Mutex
	pending []*RemoteKill
}

// Add records a launched kill, dropping finished ones.
func (r *RemoteKills) Add(k *RemoteKill) {
	if k == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = slices.DeleteFunc(r.pending, func(p *RemoteKill) bool {
		select {
		case <-p.done:
			return true
		default:
			return false
		}
	})
	r.pending = append(r.pending, k)
}

// Wait waits at most budget in total for every pending kill to end, then forgets them.
func (r *RemoteKills) Wait(budget time.Duration) {
	r.mu.Lock()
	pending := r.pending
	r.pending = nil
	r.mu.Unlock()
	deadline := time.NewTimer(budget)
	defer deadline.Stop()
	for _, k := range pending {
		select {
		case <-k.done:
		case <-deadline.C:
			return
		}
	}
}
