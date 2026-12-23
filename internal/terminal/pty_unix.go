//go:build !windows

package terminal

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/internal/terminal/pty"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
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
	// Serializes exit signaling with reader deadlines on polled PTY masters so an expired deadline stays in place before new deadlines apply.
	wake sync.Mutex
	// Wake pipe for unpolled PTY masters: closing its write end interrupts blocking reads when the process exits or the PTY closes.
	// Nil when the master uses the Go runtime poller.
	wakeR, wakeW *os.File
	// Held by an unpolled master reader while waiting on descriptors, and by Close while closing them.
	live sync.Mutex
	// Set before an unpolled master closes, so its reader never touches a descriptor that is gone.
	shut atomic.Bool
}

// ptyOn wraps master in a process record, creating a wake pipe if the Go runtime poller cannot poll master directly.
func ptyOn(master *os.File) (*ptyProc, error) {
	p := &ptyProc{master: master, done: make(chan struct{}), eof: 4, input: ptyInput{known: true}}
	if master.SetReadDeadline(time.Time{}) == nil {
		return p, nil
	}
	var err error
	if p.wakeR, p.wakeW, err = os.Pipe(); err != nil {
		return nil, err
	}
	return p, nil
}

// exited marks the process as finished and wakes any reader blocked in ReadLive.
func (p *ptyProc) exited() {
	p.wake.Lock()
	defer p.wake.Unlock()
	close(p.done)
	if p.wakeW != nil {
		p.wakeW.Close()
		return
	}
	// Setting an already-expired deadline interrupts any active blocking read and fails immediate follow-up reads.
	_ = p.master.SetReadDeadline(time.Unix(1, 0))
}

// startPty launches argv in a new session attached to a PTY with the given dimensions.
func startPty(argv []string, dir string, env []string, rows, cols int) (*ptyProc, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	// The master's descriptor is used through pty.Control and never through Fd, which would put it into blocking mode, where closing
	// it waits for the read on it and so hangs nothing up.
	size := &unix.Winsize{Row: uint16(rows), Col: uint16(cols)}
	if err := pty.Control(master, func(fd int) error { return unix.IoctlSetWinsize(fd, ptyWinsizeSet, size) }); err != nil {
		master.Close()
		slave.Close()
		return nil, err
	}
	p, err := ptyOn(master)
	if err != nil {
		master.Close()
		slave.Close()
		return nil, err
	}
	if tio, err := unix.IoctlGetTermios(int(slave.Fd()), termiosRequest); err == nil {
		p.eof = tio.Cc[unix.VEOF]
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := fence.Start(cmd); err != nil {
		p.hangup()
		slave.Close()
		return nil, err
	}
	lead(cmd)
	slave.Close()
	p.cmd = cmd
	go func() {
		cmd.Wait()
		if state := cmd.ProcessState; state != nil && signalOf(state) == 0 {
			code := state.ExitCode()
			p.code = &code
		}
		p.exited()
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

// ReadLive waits for output for as long as the process lives, with no time limit and without waking in between: the wait ends when
// output arrives, when the process exits, and when the PTY closes. It reports ready=false with no error once the process has exited,
// and io.EOF when the PTY is closed or hung up. A job has one reader, and only that reader calls ReadLive and ReadWithin.
func (p *ptyProc) ReadLive(buf []byte) (int, bool, error) {
	if !p.Alive() {
		return 0, false, nil
	}
	if p.wakeR != nil {
		return p.await(buf, -1)
	}
	// The reader waits through the runtime's poller, so the master stays a file that Close and the exit can interrupt.
	n, err := p.Read(buf)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return n, n > 0, nil
	}
	return n, n > 0, err
}

// ReadWithin reads from the PTY master, waiting up to timeout before returning ready=false.
// Bounds post-exit draining when a surviving descendant keeps the PTY slave open.
func (p *ptyProc) ReadWithin(buf []byte, timeout time.Duration) (int, bool, error) {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return 0, false, io.EOF
	}
	if timeout <= 0 {
		return 0, false, nil
	}
	if p.wakeR != nil {
		return p.await(buf, timeout)
	}
	p.wake.Lock()
	err := p.master.SetReadDeadline(time.Now().Add(timeout))
	p.wake.Unlock()
	if err != nil {
		return 0, false, io.EOF
	}
	n, err := p.Read(buf)
	// The read deadline is cleared only while the process is alive. After exit, the expired deadline prevents unbounded blocking until
	// the next bounded read sets its own timeout.
	p.wake.Lock()
	if p.Alive() {
		_ = p.master.SetReadDeadline(time.Time{})
	}
	p.wake.Unlock()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return n, n > 0, nil
	}
	return n, n > 0, err
}

// await waits on a blocking unpolled PTY master for output or hangup. A negative timeout waits indefinitely until output arrives or the
// wake pipe closes (returning ready=false), while a non-negative timeout returns after that duration.
func (p *ptyProc) await(buf []byte, limit time.Duration) (int, bool, error) {
	p.live.Lock()
	defer p.live.Unlock()
	if p.shut.Load() {
		return 0, false, io.EOF
	}
	fds := []unix.PollFd{{Fd: int32(p.master.Fd()), Events: unix.POLLIN}}
	if limit < 0 {
		fds = append(fds, unix.PollFd{Fd: int32(p.wakeR.Fd()), Events: unix.POLLIN})
	}
	deadline := time.Now().Add(limit)
	for {
		wait := -1
		if limit >= 0 {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return 0, false, nil
			}
			wait = max(int(remaining.Milliseconds()), 1)
		}
		_, err := unix.Poll(fds, wait)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case err != nil:
			return 0, false, err
		case p.shut.Load():
			return 0, false, io.EOF
		case fds[0].Revents == 0:
			// The time ran out, or the wake pipe fired with nothing to read.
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
	p.hangup()
	time.Sleep(ptyPause)
	if p.Alive() && !p.Terminate(true) {
		return errNotTerminated
	}
	p.closed = true
	return nil
}

// hangup closes the PTY master to deliver SIGHUP to its session. For unpolled masters, readers are woken and drained before closing
// the file descriptors.
func (p *ptyProc) hangup() {
	if p.wakeR == nil {
		p.master.Close()
		return
	}
	p.shut.Store(true)
	p.wakeW.Close()
	p.live.Lock()
	defer p.live.Unlock()
	p.master.Close()
	p.wakeR.Close()
}
