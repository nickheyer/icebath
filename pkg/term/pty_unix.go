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

// Close closes the PTY and kills the process tree if it does not exit within closeGrace.
func (p *Process) Close() {
	p.pty.Close()
	select {
	case <-p.done:
		return
	case <-time.After(closeGrace):
	}
	killTree(p.Pid())
	<-p.done
}

// defaultShell returns $SHELL if it exists, or the system default shell.
func defaultShell() string {
	if sh := os.Getenv("SHELL"); sh != "" && fsx.Exists(sh) {
		return sh
	}
	return proc.Shell()
}

// setSize applies the window size to the PTY file descriptor.
func setSize(f *os.File, cols, rows int) error {
	ws := &unix.Winsize{Col: uint16(cols), Row: uint16(rows), Xpixel: uint16(cols * cellPixelW), Ypixel: uint16(rows * cellPixelH)}
	return unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, ws)
}
