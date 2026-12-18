//go:build !windows

package terminal

import (
	"cmp"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/fence"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Unix processes can be signaled via process groups.
const groups = true

const noFollow = syscall.O_NOFOLLOW

// signalOf returns the terminating signal number, or 0 if the process exited normally.
func signalOf(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return int(status.Signal())
	}
	return 0
}

func brokenPipe(err error) bool { return errors.Is(err, syscall.EPIPE) }

// OutputPipe makes the pipe a process writes its output to. Its read end takes read deadlines, so a reader can wait on it with no timer
// and still be woken.
func OutputPipe() (*os.File, *os.File, error) { return os.Pipe() }

// readUnpolled reads from an output pipe that does not support read deadlines, blocking until output arrives or EOF regardless of timeout.
func readUnpolled(f *os.File, buf []byte, _ time.Duration) (int, bool, error) {
	n, err := f.Read(buf)
	if n > 0 {
		return n, true, nil
	}
	return 0, false, cmp.Or(err, io.EOF)
}

// NewSession configures cmd to start in a new session and process group.
func NewSession(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

// launch starts cmd as its own process group leader under the hold the operating system keeps on the locked skills, so neither cmd nor
// anything it starts can write them, and keeps the session it leads.
func launch(cmd *exec.Cmd) error { return begin(cmd, fence.Start) }

// carry starts cmd like launch, but outside OS skill-lock protection. Used for transport clients targeting remote hosts or containers
// (which do not write locally on the command's behalf) and commands permitted to elevate to root (which unprivileged OS locks cannot bind).
// Where the hold is a file flag every process meets (the BSDs), it is in place before the command starts.
func carry(cmd *exec.Cmd) error {
	fence.Hold()
	return begin(cmd, (*exec.Cmd).Start)
}

// begin starts cmd through start and keeps the session it leads.
func begin(cmd *exec.Cmd, start func(*exec.Cmd) error) error {
	err := start(cmd)
	if err == nil {
		lead(cmd)
	}
	return err
}

// ledMost bounds the sessions kept.
const ledMost = 1 << 16

// led tracks process sessions launched by this process, keyed by session leader PID and start time, oldest first.
// Child processes remain in their session even after their parent exits, distinguishing detached commands from user programs
// unless a command creates a new session. The born map is made by the first session kept.
var led struct {
	sync.Mutex
	born  map[int]int64
	order []int
}

// lead keeps the session a started command leads.
func lead(cmd *exec.Cmd) {
	if cmd.Process == nil || cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		return
	}
	pid := cmd.Process.Pid
	born, _ := proc.Born(pid)
	led.Lock()
	defer led.Unlock()
	if led.born == nil {
		led.born = map[int]int64{}
	}
	if _, kept := led.born[pid]; !kept {
		led.order = append(led.order, pid)
	}
	led.born[pid] = born
	for len(led.order) > ledMost {
		delete(led.born, led.order[0])
		led.order = led.order[1:]
	}
}

// inLed reports whether process pid is in a session this process started a command in. The number of a session is not given to
// another process while any process is left in the session, so a leader that is alive with another birth is a later process that
// took the number once the session was gone, and the session is forgotten.
func inLed(pid int) bool {
	session, ok := proc.Session(pid)
	if !ok {
		return false
	}
	led.Lock()
	defer led.Unlock()
	born, kept := led.born[session]
	if !kept {
		return false
	}
	if now, alive := proc.Born(session); alive && now != born {
		delete(led.born, session)
		return false
	}
	return true
}

// enter is a no-op on Unix because NewSession already assigns the process group.
func enter(*exec.Cmd) {}

func groupOf(pid int) (int, error) { return unix.Getpgid(pid) }

// selfPgrp returns the current process's process group ID across all Unix platforms (including Solaris and AIX,
// where syscall.Getpgrp is absent and unix.Getpgrp signatures differ).
func selfPgrp() int {
	pgrp, _ := unix.Getpgid(0)
	return pgrp
}

func terminate(pid int) { signal(pid, syscall.SIGTERM) }
func kill(pid int)      { signal(pid, syscall.SIGKILL) }

func signal(pid int, sig syscall.Signal) {
	if pid > 0 {
		syscall.Kill(pid, sig)
	}
}

// GroupGone reports whether no processes remain in pgid.
func GroupGone(pgid int) bool {
	if pgid <= 0 || pgid == selfPgrp() {
		return true
	}
	return errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH)
}

// SignalGroup sends SIGTERM (or SIGKILL if force) to pgid, returning ErrGone when empty.
func SignalGroup(pgid int, force bool) error {
	if pgid <= 0 || pgid == selfPgrp() {
		return ErrGone
	}
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	if err := syscall.Kill(-pgid, sig); errors.Is(err, syscall.ESRCH) {
		return ErrGone
	} else {
		return err
	}
}

// ErrGone is returned when the target process or group is no longer running.
var ErrGone = errors.New("The process is no longer running.")

// leadsGroup reports whether pid is the leader of a distinct process group.
func leadsGroup(pid int) bool {
	pgid, err := unix.Getpgid(pid)
	return err == nil && pgid == pid && pgid != selfPgrp()
}

// descendant records a child PID and its start timestamp to guard against PID reuse.
type descendant struct {
	pid   int
	start int64
	known bool
}

func snapshot(pid int) []descendant {
	var out []descendant
	for _, d := range term.Descendants(pid) {
		start, ok := StartTime(d)
		out = append(out, descendant{pid: d, start: start, known: ok})
	}
	return out
}

func (d descendant) running() bool {
	if !Running(d.pid) {
		return false
	}
	if !d.known {
		return true
	}
	current, ok := StartTime(d.pid)
	return !ok || SameStart(d.start, current)
}

// waitGroupExit polls pgid until it empties or timeout expires.
func waitGroupExit(p *HostProc, pgid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		p.Poll()
		if GroupGone(pgid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sweep sends SIGKILL to recorded descendants that moved to another process group.
func sweep(descendants []descendant, pgid int) {
	for _, d := range descendants {
		if !d.running() {
			continue
		}
		if g, err := unix.Getpgid(d.pid); err == nil && g == pgid {
			continue
		}
		kill(d.pid)
	}
}

// leaderIsOurs reports whether pgid still belongs to the original leader process.
func leaderIsOurs(pgid int, start int64) bool {
	if pgid <= 0 {
		return false
	}
	if start == 0 {
		return true
	}
	current, ok := StartTime(pgid)
	return !ok || SameStart(start, current)
}

// signalGroup sends SIGTERM to pgid, escalating to SIGKILL after 1s while the leader matches.
func signalGroup(p *HostProc, pgid int) error {
	switch err := syscall.Kill(-pgid, syscall.SIGTERM); {
	case err == nil:
		if !waitGroupExit(p, pgid, time.Second) && leaderIsOurs(pgid, p.pgidStart) {
			syscall.Kill(-pgid, syscall.SIGKILL)
			waitGroupExit(p, pgid, 2*time.Second)
			p.Wait(200 * time.Millisecond)
		}
		return nil
	case errors.Is(err, syscall.ESRCH):
		return nil
	default:
		return err
	}
}

func killKnown(p *HostProc, descendants []descendant) {
	p.Kill()
	for _, d := range descendants {
		if d.running() {
			kill(d.pid)
		}
	}
}

// killTree terminates the process group (SIGTERM then SIGKILL) and sweeps setsid escapees without signaling reused PIDs.
func killTree(p *HostProc) error {
	pid := p.Pid()
	if _, exited := p.Poll(); exited {
		// Once reaped, pid may be reused; only signal the recorded group if its leader start time still matches.
		if p.pgid > 0 && p.pgidStart != 0 && p.pgid != selfPgrp() && leaderIsOurs(p.pgid, p.pgidStart) {
			signalGroup(p, p.pgid)
		}
		return nil
	}
	pgid, err := unix.Getpgid(pid)
	if err != nil {
		if p.pgid == 0 {
			return err
		}
		pgid = p.pgid
	}
	// Process is still running, so its PID and children belong to us.
	descendants := snapshot(pid)
	if !leaderIsOurs(pgid, p.pgidStart) {
		// Never signal a group led by an unrelated process; kill tracked processes individually.
		killKnown(p, descendants)
		return nil
	}
	if pgid == selfPgrp() {
		killKnown(p, descendants)
	} else {
		switch err := signalGroup(p, pgid); {
		case errors.Is(err, syscall.EPERM):
			killKnown(p, descendants)
		case err != nil:
			return err
		}
	}
	sweep(descendants, pgid)
	return nil
}

// forceKillTree immediately sends SIGKILL to the process group and process.
func forceKillTree(p *HostProc) {
	pgid := p.pgid
	if pgid == 0 {
		if g, err := unix.Getpgid(p.Pid()); err == nil {
			pgid = g
		}
	}
	if pgid != 0 && pgid != selfPgrp() && leaderIsOurs(pgid, p.pgidStart) {
		syscall.Kill(-pgid, syscall.SIGKILL)
	}
	p.Kill()
}

// lockedDir reports whether st is a directory this user cannot empty: another user owns it and leaves it closed to writes by others, so
// nothing inside can be deleted (root-owned output a container left in a bind mount). Root itself can empty anything.
func lockedDir(st os.FileInfo) bool {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.IsDir() {
		return false
	}
	uid := os.Geteuid()
	return uid != 0 && int(sys.Uid) != uid && st.Mode().Perm()&0o002 == 0
}

func linkCount(st os.FileInfo) uint64 {
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		return uint64(sys.Nlink)
	}
	return 1
}

// Searchable reports whether the directory at path has execute permission.
func Searchable(path string) bool { return unix.Access(path, unix.X_OK) == nil }

// Writable reports whether the directory at path has write and execute permissions.
func Writable(path string) bool { return unix.Access(path, unix.W_OK|unix.X_OK) == nil }

// ptyAvailable reports whether a PTY master clone device is present on this host.
func ptyAvailable() bool {
	if _, err := os.Stat("/dev/ptmx"); err == nil {
		return true
	}
	if runtime.GOOS == "aix" {
		_, err := os.Stat("/dev/ptc")
		return err == nil
	}
	return false
}
