package term

import (
	"errors"
	"os"
	"sync"
	"time"
)

// Close escalation: a closing child gets closeGrace to exit after the hangup, then termGrace after SIGTERM before it is killed, and
// helpers that outlive it get helperGrace before the group is killed.
const (
	closeGrace  = 2 * time.Second
	termGrace   = 500 * time.Millisecond
	helperGrace = 1500 * time.Millisecond
)

// readSize is the PTY read buffer size.
const readSize = 32 << 10

// maxWaiting caps queued emulator replies so an unresponsive reader (such as a binary dump) cannot grow the queue unboundedly.
const maxWaiting = 64 << 10

// Command describes a program to execute in a terminal session.
type Command struct {
	Path string
	Args []string
	Dir  string
	Env  []string
}

// Exit records the exit code, signal, or error from an ended process.
type Exit struct {
	Code   int
	Signal string
	Err    error
}

// Session runs a process on a PTY connected to an Emulator and notifies callers on output via Wake.
type Session struct {
	Emu  *Emulator
	proc *Process
	cmd  Command
	wake chan struct{}
	done chan struct{}
	// Pending input queue, byte count, and writer notification channel.
	queue   [][]byte
	waiting int
	kick    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	exit    Exit
	// Total output bytes read from the process.
	bytes int64
}

// Open starts command c in a cols-by-rows terminal session with options o.
func Open(c Command, cols, rows int, o Options) (*Session, error) {
	if c.Path == "" {
		return nil, errors.New("term: command path is required")
	}
	s := &Session{cmd: c, wake: make(chan struct{}, 1), done: make(chan struct{}), kick: make(chan struct{}, 1)}
	o.Reply = s
	cols, rows = clampSize(cols, rows)
	s.Emu = New(cols, rows, o)
	p, err := startProcess(c, cols, rows)
	if err != nil {
		return nil, err
	}
	s.proc = p
	go s.read()
	go s.write()
	return s, nil
}

// Command returns the session's launch Command.
func (s *Session) Command() Command { return s.cmd }

// Pid returns the child process ID.
func (s *Session) Pid() int { return s.proc.Pid() }

// Busy reports whether the shell is executing a command or child process.
// Because it inspects the process table, callers should invoke it outside the UI loop.
func (s *Session) Busy() bool {
	return s.Emu.AltScreen() || s.Emu.Running() || len(Descendants(s.Pid())) > 0
}

// Cwd returns the working directory from OSC 7, or falls back to the OS process directory.
func (s *Session) Cwd() string {
	if dir := s.Emu.Cwd(); dir != "" {
		return dir
	}
	return s.proc.Cwd()
}

// Bytes returns the total output bytes read from the process.
func (s *Session) Bytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytes
}

// Wake returns a channel signaled when new output arrives or the session exits.
func (s *Session) Wake() <-chan struct{} { return s.wake }

// Done returns a channel closed when the process has exited.
func (s *Session) Done() <-chan struct{} { return s.done }

// Exit returns the process exit status once Done is closed.
func (s *Session) Exit() Exit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exit
}

// Exited reports whether the process has exited.
func (s *Session) Exited() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// Input queues bytes for the process without blocking, dropping them after exit.
func (s *Session) Input(b []byte) { s.enqueue(b, false) }

// Write queues an emulator reply for the process, dropping it if the reply buffer exceeds maxWaiting.
func (s *Session) Write(b []byte) (int, error) {
	s.enqueue(b, true)
	return len(b), nil
}

// enqueue queues bytes for the writer goroutine and wakes it if space permits.
func (s *Session) enqueue(b []byte, answer bool) {
	if len(b) == 0 || s.Exited() {
		return
	}
	s.mu.Lock()
	if answer && s.waiting+len(b) > maxWaiting {
		s.mu.Unlock()
		return
	}
	s.queue = append(s.queue, append([]byte(nil), b...))
	s.waiting += len(b)
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Resize updates the terminal and PTY dimensions to cols by rows.
func (s *Session) Resize(cols, rows int) {
	cols, rows = clampSize(cols, rows)
	s.Emu.Resize(cols, rows)
	if !s.Exited() {
		s.proc.Resize(cols, rows)
	}
}

// Close terminates the child process and waits for I/O goroutines to finish.
func (s *Session) Close() {
	s.once.Do(func() {
		s.proc.Close()
		<-s.done
	})
}

// read streams process output into the emulator until EOF.
func (s *Session) read() {
	buf := make([]byte, readSize)
	for {
		n, err := s.proc.Read(buf)
		if n > 0 {
			s.Emu.Write(buf[:n])
			s.mu.Lock()
			s.bytes += int64(n)
			s.mu.Unlock()
			s.signal()
		}
		if err != nil {
			break
		}
	}
	<-s.proc.done
	s.mu.Lock()
	s.exit = s.proc.exit
	s.mu.Unlock()
	close(s.done)
	s.signal()
}

// write flushes queued input to the process in order.
func (s *Session) write() {
	for {
		select {
		case <-s.kick:
		case <-s.done:
			return
		}
		for {
			s.mu.Lock()
			if len(s.queue) == 0 {
				s.mu.Unlock()
				break
			}
			b := s.queue[0]
			s.queue[0] = nil
			s.queue = s.queue[1:]
			s.waiting -= len(b)
			s.mu.Unlock()
			if _, err := s.proc.Write(b); err != nil && (errors.Is(err, os.ErrClosed) || s.Exited()) {
				return
			}
		}
	}
}

// signal sends a non-blocking wakeup on Wake.
func (s *Session) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
