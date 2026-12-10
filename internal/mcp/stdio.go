package mcp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Maximum single line size accepted from a stdio server.
const maxLineBytes = 64 << 20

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

// StdioTransport runs an MCP server as a child process over newline-delimited JSON-RPC on stdin/stdout.
type StdioTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	recv   chan *Message
	done   chan struct{}
	exited chan struct{}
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
	cmd.Stderr = cmp.Or(p.Stderr, io.Discard)
	terminal.NewSession(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	t := &StdioTransport{cmd: cmd, stdin: stdin, recv: make(chan *Message, 64), done: make(chan struct{}), exited: make(chan struct{}), owner: p.Owner}
	if t.owner != nil {
		t.owner.Own(cmd.Process.Pid)
	}
	go t.pump(stdout)
	go func() {
		cmd.Wait()
		close(t.exited)
	}()
	return t, nil
}

// pump reads stdout lines and decodes JSON-RPC messages until stdout closes.
func (t *StdioTransport) pump(stdout io.Reader) {
	defer close(t.recv)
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

func (t *StdioTransport) Send(_ context.Context, msg *Message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.closed {
		return errors.New("connection closed")
	}
	if !t.Alive() {
		return errors.New("connection closed")
	}
	if _, err := t.stdin.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("connection closed (broken pipe): %w", err)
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

func (t *StdioTransport) PID() int { return t.cmd.Process.Pid }

func (t *StdioTransport) Alive() bool {
	select {
	case <-t.exited:
		return false
	default:
		return true
	}
}

// Close closes stdin, waits 2 seconds for exit, then terminates the process group.
func (t *StdioTransport) Close() error {
	t.writeMu.Lock()
	if t.closed {
		t.writeMu.Unlock()
		return nil
	}
	t.errMu.Lock()
	t.closed = true
	t.errMu.Unlock()
	close(t.done)
	t.stdin.Close()
	t.writeMu.Unlock()
	pid := t.PID()
	select {
	case <-t.exited:
	case <-time.After(2 * time.Second):
		terminal.SignalGroup(pid, false)
		select {
		case <-t.exited:
		case <-time.After(2 * time.Second):
			terminal.SignalGroup(pid, true)
			<-t.exited
		}
	}
	if !terminal.GroupGone(pid) {
		terminal.SignalGroup(pid, true)
	}
	if t.owner != nil {
		t.owner.Release(pid)
	}
	return nil
}
