package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum single line size accepted from a stdio server.
	maxLineBytes = 64 << 20
	// Time to drain output after the server exits, even if a descendant inherited a pipe.
	stdioDrain = 500 * time.Millisecond
)

// Owner tracks child process groups that should exit with icebath.
type Owner interface {
	Own(pgids ...int)
	Release(pgids ...int)
}

// StdioParams configures a child-process stdio transport.
type StdioParams struct {
	Command string
	Args    []string
	// Full child environment built from the profile environment, or the host environment if nil.
	Env map[string]string
	Cwd string
	// Writer receiving child stderr, or discarded if nil.
	Stderr io.Writer
	// Optional process group tracker.
	Owner Owner
}

// StreamParams configures a stdio transport over a process something else started and owns, such as a long-lived process inside the
// profile's command sandbox.
type StreamParams struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	// Closed when the process exits.
	Done <-chan struct{}
	// Stops the process and its tree when it does not exit after its stdin closes.
	Stop func()
}

// StdioTransport runs an MCP server as a child process over newline-delimited JSON-RPC on stdin/stdout, or talks to one over the pipes
// of a process started elsewhere.
type StdioTransport struct {
	// Supervised local child process, or nil when wrapping external stream pipes.
	proc *terminal.HostProc
	// Stops a stream transport's process and closes its stdout, nil for a local child.
	stop   func()
	stdout io.Closer
	stdin  io.WriteCloser
	recv   chan *Message
	done   chan struct{}
	exited chan struct{}
	pumped chan struct{}
	owner  Owner

	writeMu sync.Mutex
	errMu   sync.Mutex
	err     error
	closed  bool
}

func StartStdio(p StdioParams) (*StdioTransport, error) {
	if p.Command == "" {
		return nil, errors.New("local MCP server requires a command")
	}
	env := p.Env
	if env == nil {
		env = proc.Machine()
	}
	cmd := exec.Command(packages.Lookup(p.Command, env), p.Args...)
	cmd.Dir = p.Cwd
	cmd.Env = proc.Environ(env)
	cmd.Stderr = p.Stderr
	// Watch calls cmd.Wait, which also waits for os/exec's stderr copier when Stderr is a writer.
	cmd.WaitDelay = stdioDrain
	terminal.NewSession(cmd)
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, err
	}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	proc.HideWindow(cmd)
	// A tool server writes files at the agent's word, so it starts under the hold the operating system keeps on the locked skills.
	stamp := fence.Stamp()
	err = fence.Start(cmd)
	stdinR.Close()
	stdoutW.Close()
	if err != nil {
		stdinW.Close()
		stdoutR.Close()
		return nil, err
	}
	watched := terminal.Watch(cmd)
	t := &StdioTransport{proc: watched, stdout: stdoutR, stdin: stdinW, recv: make(chan *Message, 64), done: make(chan struct{}),
		exited: make(chan struct{}), pumped: make(chan struct{}), owner: p.Owner}
	if sup, ok := p.Owner.(*terminal.Supervisor); ok && sup != nil {
		watched.Own(sup)
	} else if t.owner != nil {
		t.owner.Own(watched.Pid())
	}
	go t.pump(stdoutR)
	// Where the hold cannot reach a running process, a lock change ends the server, and whoever uses it connects again.
	watched.Follow(stamp)
	go func() {
		<-watched.Done()
		close(t.exited)
	}()
	return t, nil
}

// StartStream returns a transport over the pipes of a process started elsewhere. Closing the transport closes stdin, waits for the
// process to exit, and stops it when it does not.
func StartStream(p StreamParams) *StdioTransport {
	t := &StdioTransport{stop: p.Stop, stdout: p.Stdout, stdin: p.Stdin, recv: make(chan *Message, 64), done: make(chan struct{}),
		exited: make(chan struct{}), pumped: make(chan struct{})}
	go t.pump(p.Stdout)
	go func() {
		<-p.Done
		close(t.exited)
	}()
	return t
}

// pump reads stdout lines and decodes JSON-RPC messages until stdout closes.
func (t *StdioTransport) pump(stdout io.ReadCloser) {
	defer close(t.pumped)
	defer close(t.recv)
	defer stdout.Close()
	reader := bufio.NewReaderSize(stdout, 1<<20)
	for {
		line, err := longLine(reader)
		if len(bytes.TrimSpace(line)) > 0 {
			msgs, derr := DecodeMessages(bytes.ToValidUTF8(line, []byte("�")))
			if derr != nil {
				t.setErr(fmt.Errorf("invalid MCP message from server: %w", derr))
			}
			for _, m := range msgs {
				select {
				case t.recv <- m:
				case <-t.done:
					return
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				err = errors.New("connection closed")
			}
			t.setErr(err)
			return
		}
	}
}

func longLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if err != bufio.ErrBufferFull {
			return buf, err
		}
		if len(buf) > maxLineBytes {
			return nil, fmt.Errorf("server sent a line exceeding %s", strs.Size(float64(maxLineBytes)))
		}
	}
}

func (t *StdioTransport) setErr(err error) {
	t.errMu.Lock()
	defer t.errMu.Unlock()
	if t.err == nil && !t.closed {
		t.err = err
	}
}

// Send writes msg as one line to the server's input. Every error it returns is an UnsentError: a line the pipe did not take whole cannot
// be read as a message, so the server never acted on it.
func (t *StdioTransport) Send(_ context.Context, msg *Message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return &UnsentError{Err: err}
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	select {
	case <-t.done:
		return &UnsentError{Err: errors.New("connection closed")}
	case <-t.exited:
		return &UnsentError{Err: errors.New("connection closed")}
	default:
	}
	if _, err := t.stdin.Write(append(data, '\n')); err != nil {
		return &UnsentError{Err: fmt.Errorf("connection closed (broken pipe): %w", err)}
	}
	return nil
}

func (t *StdioTransport) Receive() <-chan *Message { return t.recv }

func (t *StdioTransport) Err() error {
	t.errMu.Lock()
	defer t.errMu.Unlock()
	return t.err
}

func (t *StdioTransport) Label() string { return "stdio" }

func (t *StdioTransport) PID() int {
	if t.proc == nil {
		return 0
	}
	return t.proc.Pid()
}

func (t *StdioTransport) Alive() bool {
	select {
	case <-t.exited:
		return false
	default:
		return true
	}
}

// Close closes stdin, waits 2 seconds for exit, then terminates the process tree.
func (t *StdioTransport) Close() error {
	// A sender may hold writeMu indefinitely while the child ignores stdin. Closing the pipe interrupts that write.
	t.errMu.Lock()
	if t.closed {
		t.errMu.Unlock()
		return nil
	}
	t.closed = true
	close(t.done)
	t.errMu.Unlock()
	t.stdin.Close()
	if t.proc == nil {
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-t.exited:
			timer.Stop()
		case <-timer.C:
			if t.stop != nil {
				t.stop()
			}
		}
		// The reader may still block on a pipe the stopped process left open.
		t.stdout.Close()
		<-t.pumped
		return nil
	}
	pid := t.PID()
	if _, exited := t.proc.Poll(); !exited {
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-t.exited:
			timer.Stop()
		case <-timer.C:
			t.proc.KillTree()
			<-t.exited
		}
	}
	t.proc.KillTree()
	drainTimer := time.NewTimer(stdioDrain)
	select {
	case <-t.pumped:
		drainTimer.Stop()
	case <-drainTimer.C:
		t.stdout.Close()
		<-t.pumped
	}
	t.proc.Release()
	if _, sup := t.owner.(*terminal.Supervisor); !sup && t.owner != nil && pid != 0 {
		t.owner.Release(pid)
	}
	return nil
}
