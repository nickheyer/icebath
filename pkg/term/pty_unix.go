//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package term

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Process represents a child process attached to a PTY.
type Process struct {
	cmd       *exec.Cmd
	pty       *os.File
	reaped    chan struct{}
	done      chan struct{}
	exit      Exit
	closing   atomic.Bool
	closeOnce sync.Once
	sweepOnce sync.Once
}

// StartProcess launches command c attached to a new PTY of size cols by rows.
func StartProcess(c Command, cols, rows int) (*Process, error) {
	master, slave, err := OpenPty()
	if err != nil {
		return nil, err
	}
	if err := setSize(master, cols, rows); err != nil {
		master.Close()
		slave.Close()
		return nil, err
	}
	cmd := exec.Command(c.Path, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		return nil, err
	}
	slave.Close()
	p := &Process{cmd: cmd, pty: master, reaped: make(chan struct{}), done: make(chan struct{})}
	go p.wait()
	return p, nil
}

// wait waits for the child process to exit, records its Exit status, and sweeps surviving group helpers immediately before PID aging.
func (p *Process) wait() {
	err := p.cmd.Wait()
	var exit Exit
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		exit.Code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			exit.Code = 128 + int(ws.Signal())
			exit.Signal = ws.Signal().String()
		}
	default:
		exit.Code, exit.Err = 1, err
	}
	p.exit = exit
	close(p.reaped)
	pid := p.Pid()
	p.sweepOnce.Do(func() {
		sweepGroup(pid, !p.closing.Load())
	})
	close(p.done)
}

// Read reads output from the PTY.
func (p *Process) Read(b []byte) (int, error) { return p.pty.Read(b) }

// Write writes input to the PTY.
func (p *Process) Write(b []byte) (int, error) { return p.pty.Write(b) }

// Resize updates the PTY window size to cols by rows.
func (p *Process) Resize(cols, rows int) error { return setSize(p.pty, cols, rows) }

// Pid returns the child process ID.
func (p *Process) Pid() int { return p.cmd.Process.Pid }

// Done returns a channel closed when the child process exits.
func (p *Process) Done() <-chan struct{} { return p.done }

// Exit returns the child process exit status once Done is closed.
func (p *Process) Exit() Exit { return p.exit }

// Close ends the child's process group idempotently: closing the PTY hangs up the session (SIGHUP), a child still running after
// closeGrace gets SIGTERM to save its state, and one still running termGrace later is killed with its process tree. Surviving
// group helpers are swept immediately upon leader exit in wait() so aged PIDs are never signaled later.
func (p *Process) Close() {
	p.closeOnce.Do(func() {
		p.closing.Store(true)
		pid := p.Pid()
		select {
		case <-p.reaped:
			p.pty.Close()
			return
		default:
		}
		p.pty.Close()
		if !p.leaderExited(closeGrace) {
			syscall.Kill(-pid, syscall.SIGTERM)
			if !p.leaderExited(termGrace) {
				killTree(pid)
			}
		}
	})
	<-p.done
}

// leaderExited reports whether the leader process is reaped within d.
func (p *Process) leaderExited(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-p.reaped:
		return true
	case <-timer.C:
		return false
	}
}

// sweepGroup ends what is left of process group pgid once its leader exited, polling every 25ms up to helperGrace before SIGKILL.
func sweepGroup(pgid int, hangup bool) {
	if pgid <= 0 || syscall.Kill(-pgid, 0) != nil {
		return
	}
	if hangup {
		syscall.Kill(-pgid, syscall.SIGHUP)
		if syscall.Kill(-pgid, 0) != nil {
			return
		}
	}
	deadline := time.Now().Add(helperGrace)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		<-ticker.C
		if syscall.Kill(-pgid, 0) != nil {
			return
		}
		if !time.Now().Before(deadline) {
			syscall.Kill(-pgid, syscall.SIGKILL)
			return
		}
	}
}

// defaultShell returns $SHELL if it exists, or the system default shell.
func defaultShell() string {
	if sh := os.Getenv("SHELL"); sh != "" && fsx.Exists(sh) {
		return sh
	}
	return proc.Shell()
}

// setSize applies the window size to the PTY file descriptor, bounded by ClampSize.
func setSize(f *os.File, cols, rows int) error {
	cols, rows = ClampSize(cols, rows)
	ws := &unix.Winsize{Col: uint16(cols), Row: uint16(rows), Xpixel: uint16(cols * cellPixelW), Ypixel: uint16(rows * cellPixelH)}
	return unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, ws)
}
