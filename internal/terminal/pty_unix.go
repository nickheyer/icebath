//go:build !windows

package terminal

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// ptyEnter is the carriage return sequence expected by PTY programs.
const ptyEnter = "\r"

// ptyPause is the delay after sending termination signals or closing the PTY master.
const ptyPause = 100 * time.Millisecond

var errNotTerminated = errors.New("The process could not be stopped.")

// ptyProc manages a background process attached to a pseudo-terminal.
type ptyProc struct {
	cmd    *exec.Cmd
	master *os.File
	done   chan struct{}
	code   *int
	mu     sync.Mutex
	closed bool
	eof    byte
	// What was typed into the PTY, replayed through its line discipline to know how many end-of-file characters end the input.
	input ptyInput
}

// startPty launches argv in a new session attached to a PTY with the given dimensions.
func startPty(argv []string, dir string, env []string, rows, cols int) (*ptyProc, error) {
	master, slave, err := term.OpenPty()
	if err != nil {
		return nil, err
	}
	if err := unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: uint16(rows), Col: uint16(cols)}); err != nil {
		master.Close()
		slave.Close()
		return nil, err
	}
	eof := byte(4)
	if tio, err := unix.IoctlGetTermios(int(slave.Fd()), termiosRequest); err == nil {
		eof = tio.Cc[unix.VEOF]
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		return nil, err
	}
	slave.Close()
	p := &ptyProc{cmd: cmd, master: master, done: make(chan struct{}), eof: eof, input: ptyInput{known: true}}
	go func() {
		cmd.Wait()
		if state := cmd.ProcessState; state != nil && signalOf(state) == 0 {
			code := state.ExitCode()
			p.code = &code
		}
		close(p.done)
	}()
	return p, nil
}

func (p *ptyProc) Pid() int { return p.cmd.Process.Pid }

// Read reads output from the PTY master, returning io.EOF when the PTY closes.
func (p *ptyProc) Read(buf []byte) (int, error) {
	n, err := p.master.Read(buf)
	if err != nil && (errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrClosed)) {
		return n, io.EOF
	}
	return n, err
}

// ReadWithin reads from the PTY master, blocking indefinitely when timeout <= 0 or waiting at most timeout before reporting ready=false.
func (p *ptyProc) ReadWithin(buf []byte, timeout time.Duration) (int, bool, error) {
	if timeout <= 0 {
		n, err := p.Read(buf)
		return n, n > 0, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, false, io.EOF
	}
	fd := int(p.master.Fd())
	p.mu.Unlock()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, false, nil
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		ready, err := unix.Poll(fds, max(int(remaining.Milliseconds()), 1))
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return 0, false, err
		}
		if ready == 0 {
			return 0, false, nil
		}
		n, rerr := p.Read(buf)
		return n, n > 0, rerr
	}
}

// Write sends data to the PTY and replays it through the line discipline, so a later end-of-file knows whether a line is pending.
func (p *ptyProc) Write(data []byte) error {
	p.input.mu.Lock()
	defer p.input.mu.Unlock()
	if _, err := p.master.Write(data); err != nil {
		return err
	}
	p.record(data)
	return nil
}

func (p *ptyProc) Alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *ptyProc) Wait() { <-p.done }

// ExitStatus returns the exit code if the process exited normally, or nil if still running or killed by a signal.
func (p *ptyProc) ExitStatus() *int {
	if p.Alive() {
		return nil
	}
	return p.code
}

// signal sends sig to the process group, falling back to the process PID.
func (p *ptyProc) signal(sig syscall.Signal) {
	if !p.Alive() {
		return
	}
	if pid := p.cmd.Process.Pid; syscall.Kill(-pid, sig) != nil {
		syscall.Kill(pid, sig)
	}
}

// Terminate sends HUP/CONT/INT, then TERM, and optionally KILL, returning true once the process exits.
func (p *ptyProc) Terminate(force bool) bool {
	for _, step := range [][]syscall.Signal{{syscall.SIGHUP, syscall.SIGCONT, syscall.SIGINT}, {syscall.SIGTERM}} {
		if !p.Alive() {
			return true
		}
		for _, sig := range step {
			p.signal(sig)
		}
		time.Sleep(ptyPause)
	}
	if !p.Alive() {
		return true
	}
	if force {
		p.signal(syscall.SIGKILL)
		time.Sleep(ptyPause)
		return !p.Alive()
	}
	return false
}

// SendEOF ends the reader's input with as many EOF characters as the pending edit buffer needs. In raw mode the EOF character is plain
// data and is sent once.
func (p *ptyProc) SendEOF() error {
	p.input.mu.Lock()
	defer p.input.mu.Unlock()
	for range p.eofsNeeded() {
		if _, err := p.master.Write([]byte{p.eof}); err != nil {
			return err
		}
	}
	if p.input.known {
		// The end-of-file characters handed everything over.
		p.input.line, p.input.lnext = p.input.line[:0], false
	}
	return nil
}

// Close closes the PTY master and terminates the process if still running.
func (p *ptyProc) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.master.Close()
	time.Sleep(ptyPause)
	if p.Alive() && !p.Terminate(true) {
		return errNotTerminated
	}
	p.closed = true
	return nil
}
