//go:build linux || darwin

package term

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Process represents a child process attached to a PTY.
type Process struct {
	cmd  *exec.Cmd
	pty  *os.File
	done chan struct{}
	exit Exit
}

// startProcess launches command c attached to a new PTY of size cols by rows.
func startProcess(c Command, cols, rows int) (*Process, error) {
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
	p := &Process{cmd: cmd, pty: master, done: make(chan struct{})}
	go p.wait()
	return p, nil
}

// wait waits for the child process to exit and records its Exit status.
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

// Cwd returns the child process working directory from /proc, or "" if unavailable.
func (p *Process) Cwd() string {
	dir, err := os.Readlink("/proc/" + strconv.Itoa(p.Pid()) + "/cwd")
	if err != nil {
		return ""
	}
	return dir
}

// Close ends the child's process group: closing the PTY hangs up the session (SIGHUP), a child still running after closeGrace gets
// SIGTERM to save its state, and one still running termGrace later is killed with its process tree. Helpers of the group that
// outlive the leader would keep running detached, so the group is swept after the leader is gone.
func (p *Process) Close() {
	pid := p.Pid()
	select {
	case <-p.done:
		// A leader that ended first never hung up its helpers, so they get SIGHUP before the sweep.
		p.pty.Close()
		sweepGroup(pid, true)
		return
	default:
	}
	p.pty.Close()
	if !p.exited(closeGrace) {
		syscall.Kill(-pid, syscall.SIGTERM)
		if !p.exited(termGrace) {
			killTree(pid)
			<-p.done
		}
	}
	sweepGroup(pid, false)
}

// exited reports whether the child exits within d.
func (p *Process) exited(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-p.done:
		return true
	case <-timer.C:
		return false
	}
}

// sweepGroup ends what is left of the process group pgid once its leader exited: helpers that ignored the hangup get helperGrace to
// save their state, after SIGHUP first when hangup is set, then the group is killed. An empty group is left alone.
func sweepGroup(pgid int, hangup bool) {
	if syscall.Kill(-pgid, 0) != nil {
		return
	}
	if hangup {
		syscall.Kill(-pgid, syscall.SIGHUP)
	}
	timer := time.NewTimer(helperGrace)
	defer timer.Stop()
	<-timer.C
	syscall.Kill(-pgid, syscall.SIGKILL)
}

// defaultShell returns $SHELL if it exists, or the system default shell.
func defaultShell() string {
	if sh := os.Getenv("SHELL"); sh != "" && fsx.Exists(sh) {
		return sh
	}
	return proc.Shell()
}

// setSize applies the window size to the PTY file descriptor, bounded by clampSize.
func setSize(f *os.File, cols, rows int) error {
	cols, rows = clampSize(cols, rows)
	ws := &unix.Winsize{Col: uint16(cols), Row: uint16(rows), Xpixel: uint16(cols * cellPixelW), Ypixel: uint16(rows * cellPixelH)}
	return unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, ws)
}
