//go:build !windows

package terminal

import (
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Shell script that terminates registered process groups when the control pipe closes on icebath exit.
//
//go:embed supervisor.sh
var supervisorScript string

const supervisorName = "icebath-process-supervisor"

// Minimum uptime before assuming a supervisor restart loop is failing.
const supervisorMinUptime = 5 * time.Second

// Delay before closing an idle supervisor after its last process group is released.
const supervisorIdle = 30 * time.Second

// Supervisor ensures spawned process groups terminate when icebath exits by tracking them in a child shell.
type Supervisor struct {
	mu     sync.Mutex
	shell  *supervisorShell
	groups map[int]bool
	idle   *time.Timer
	// Set when the running shell was immediately restarted after a signal to prevent tight restart loops.
	youngRestart bool
	// Optional test hook that intercepts register/unregister updates instead of spawning the helper shell.
	observe func(verb string, pgids []int)
}

func NewSupervisor() *Supervisor {
	return &Supervisor{groups: map[int]bool{}}
}

type supervisorShell struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	done   chan struct{}
	code   int
	mu     sync.Mutex
	closed bool
}

func (s *supervisorShell) write(payload string) error {
	if payload == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	_, err := io.WriteString(s.stdin, payload)
	return err
}

func (s *supervisorShell) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.stdin.Close()
	}
}

func (s *supervisorShell) exited() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// startSupervisorShell launches the supervisor shell in its own session connected via stdin pipe.
func startSupervisorShell() (*supervisorShell, error) {
	cmd := exec.Command(proc.Shell(), "-c", supervisorScript, supervisorName, strconv.Itoa(selfPgrp()))
	cmd.Env = proc.Environ(proc.Machine())
	NewSession(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s := &supervisorShell{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go func() {
		s.code = exitCode(cmd, cmd.Wait())
		close(s.done)
	}()
	return s, nil
}

// Own registers process groups to be terminated if icebath exits.
func (s *Supervisor) Own(pgids ...int) { s.update("register", pgids) }

// Release unregisters process groups after icebath stops them.
func (s *Supervisor) Release(pgids ...int) { s.update("unregister", pgids) }

// update sends register/unregister commands to the supervisor shell, starting it on demand.
func (s *Supervisor) update(verb string, pgids []int) {
	if len(pgids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pgid := range pgids {
		if verb == "register" {
			s.groups[pgid] = true
		} else {
			delete(s.groups, pgid)
		}
	}
	if s.observe != nil {
		s.observe(verb, pgids)
		return
	}
	stale := s.pruneLocked()
	if s.shell == nil || s.shell.exited() {
		if len(s.groups) > 0 {
			s.startLocked()
		}
		return
	}
	if len(s.groups) > 0 {
		s.stopIdleLocked()
	}
	var payload strings.Builder
	for _, pgid := range sorted(pgids) {
		fmt.Fprintf(&payload, "%s %d\n", verb, pgid)
	}
	for _, pgid := range stale {
		fmt.Fprintf(&payload, "unregister %d\n", pgid)
	}
	if err := s.shell.write(payload.String()); err != nil {
		s.shell = nil
		return
	}
	if len(s.groups) == 0 {
		s.releaseWhenIdleLocked(s.shell)
	}
}

// pruneLocked removes dead process groups and returns their IDs.
func (s *Supervisor) pruneLocked() []int {
	var stale []int
	for pgid := range s.groups {
		if GroupGone(pgid) {
			stale = append(stale, pgid)
		}
	}
	for _, pgid := range stale {
		delete(s.groups, pgid)
	}
	slices.Sort(stale)
	return stale
}

// startLocked starts the supervisor shell and registers all active process groups.
func (s *Supervisor) startLocked() {
	shell, err := startSupervisorShell()
	if err != nil {
		log.Debug().Err(err).Msg("Could not start the owner-death supervisor")
		s.shell = nil
		return
	}
	s.shell = shell
	s.watch(shell)
	var payload strings.Builder
	for _, pgid := range sorted(mapKeys(s.groups)) {
		fmt.Fprintf(&payload, "register %d\n", pgid)
	}
	if err := shell.write(payload.String()); err != nil {
		s.shell = nil
	}
}

// watch restarts the supervisor shell if it exits unexpectedly while groups remain registered.
func (s *Supervisor) watch(shell *supervisorShell) {
	started, young := time.Now(), s.youngRestart
	go func() {
		<-shell.done
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.shell != shell {
			return
		}
		s.shell = nil
		s.pruneLocked()
		if len(s.groups) == 0 {
			return
		}
		old := time.Since(started) >= supervisorMinUptime
		youngSignal := !old && shell.code < 0 && !young
		restart := old || youngSignal
		what := "It could not stay up and will retry at the next registration."
		if restart {
			what = "Restarting."
		}
		log.Warn().
			Msgf("owner-death supervisor exited (status %d) with %d process group(s) registered. %s", shell.code, len(s.groups), what)
		if restart {
			s.youngRestart = youngSignal
			s.startLocked()
			s.youngRestart = false
		}
	}()
}

// releaseWhenIdleLocked closes the supervisor shell pipe after supervisorIdle with no registered groups.
func (s *Supervisor) releaseWhenIdleLocked(shell *supervisorShell) {
	s.stopIdleLocked()
	s.idle = time.AfterFunc(supervisorIdle, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.shell == shell && len(s.groups) == 0 {
			shell.close()
			s.shell = nil
		}
	})
}

func (s *Supervisor) stopIdleLocked() {
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
}

func sorted(values []int) []int {
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}

func mapKeys(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	return out
}
