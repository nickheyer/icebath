package bridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Embedded Python bridge script run inside the NeMo Relay environment.
//
//go:embed nemo_relay_bridge.py
var source []byte

// Digest is the SHA-256 hex digest of the embedded bridge script verified during handshake, computed on first use.
var Digest = sync.OnceValue(func() string {
	sum := sha256.Sum256(source)
	return hex.EncodeToString(sum[:])
})

// Protocol is the JSON-RPC bridge protocol version.
const Protocol = 1

// Purpose identifies NeMo Relay child processes in the process ledger.
const Purpose = "nemo-relay"

// Runtime stderr tail buffer size, shutdown grace period, and handshake timeout.
const (
	tailLines  = 40
	closeGrace = 3 * time.Second
	helloWait  = 30 * time.Second
)

// Place returns the bridge script path inside the runtime's Python environment.
func Place(python string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(python)), "share", "icebath", "nemo_relay_bridge.py")
}

// Write writes the embedded bridge script atomically if missing or outdated and returns its path.
func Write(python string) (string, error) {
	path := Place(python)
	if held, err := os.ReadFile(path); err == nil && bytes.Equal(held, source) {
		return path, nil
	}
	return path, fsx.Write(path, source, 0o644)
}

// Launch configures how a NeMo Relay runtime process is started.
type Launch struct {
	Python string
	Dir    string
	Env    map[string]string
	Log    string
	Config *config.Config
}

// Child manages a running NeMo Relay Python bridge subprocess.
type Child struct {
	proc *terminal.HostProc
	conn *acp.Conn
	in   io.WriteCloser
	log  *logx.LineWriter
	// Handshake response from the bridge.
	Hello Hello
	// Closed once the child process exits.
	done chan struct{}
	once sync.Once

	mu   sync.Mutex
	tail []string
}

// Start launches the Python bridge subprocess, attaches logs, and completes the protocol handshake.
func Start(ctx context.Context, tm *terminal.Terminal, l Launch, handler acp.Handler, initialize Initialize) (*Child, error) {
	script, err := Write(l.Python)
	if err != nil {
		return nil, fmt.Errorf("Failed to write NeMo Relay bridge script: %w", err)
	}
	cmd := exec.Command(l.Python, "-I", "-B", script)
	cmd.Dir, cmd.Env = l.Dir, proc.Environ(l.Env)
	terminal.NewSession(cmd)
	proc.HideWindow(cmd)
	var opened []*os.File
	pipe := func() (*os.File, *os.File, error) {
		r, w, err := os.Pipe()
		if err == nil {
			opened = append(opened, r, w)
		}
		return r, w, err
	}
	shut := func() {
		for _, file := range opened {
			file.Close()
		}
	}
	inR, inW, err := pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := pipe()
	if err != nil {
		shut()
		return nil, err
	}
	errR, errW, err := pipe()
	if err != nil {
		shut()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	if err := cmd.Start(); err != nil {
		shut()
		return nil, err
	}
	inR.Close()
	outW.Close()
	errW.Close()
	c := &Child{proc: terminal.Watch(cmd), in: inW, done: make(chan struct{})}
	if tm != nil {
		c.proc.Own(tm.Supervisor)
	}
	terminal.RegisterChild(l.Config, c.proc.Pid(), Purpose)
	if l.Log != "" {
		c.log = logs.Lines(l.Config, l.Log, true)
	}
	read := make(chan struct{})
	go c.listen(errR, read)
	go func() {
		c.proc.Wait(0)
		select {
		case <-read:
		case <-time.After(time.Second):
			errR.Close()
		}
		outR.Close()
		c.proc.Release()
		close(c.done)
	}()
	c.conn = acp.NewConn(outR, inW, handler)
	go c.conn.Serve(context.Background())
	hello, cancel := context.WithTimeout(ctx, helloWait)
	defer cancel()
	initialize.Protocol = Protocol
	if err := c.conn.Call(hello, MethodInitialize, initialize, &c.Hello); err != nil {
		c.Close()
		return nil, c.failed("complete handshake", err)
	}
	switch {
	case c.Hello.Protocol != Protocol:
		c.Close()
		return nil, fmt.Errorf("NeMo Relay bridge protocol mismatch: got %d, want %d.", c.Hello.Protocol, Protocol)
	case c.Hello.Bridge != Digest():
		c.Close()
		return nil, &Stale{Path: script}
	}
	return c, nil
}

// Stale indicates the running bridge script does not match this binary's embedded copy.
type Stale struct{ Path string }

func (e *Stale) Error() string {
	return "NeMo Relay bridge at " + e.Path + " does not match this icebath build."
}

// listen streams runtime stderr to the log file and retains a redacted tail buffer.
func (c *Child) listen(r io.ReadCloser, read chan struct{}) {
	defer close(read)
	defer r.Close()
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 64<<10), 1<<20)
	for lines.Scan() {
		line := strings.ToValidUTF8(lines.Text(), "�")
		if c.log != nil {
			c.log.Write([]byte(line + "\n"))
		}
		// Redact captured tail lines before they appear in status answers or error messages.
		c.mu.Lock()
		if c.tail = append(c.tail, redact.LogLine(redact.Logged(line))); len(c.tail) > tailLines {
			c.tail = c.tail[len(c.tail)-tailLines:]
		}
		c.mu.Unlock()
	}
	if c.log != nil {
		c.log.Close()
	}
}

// Call sends an RPC request to the bridge and returns an *acp.Error on remote refusal.
func (c *Child) Call(ctx context.Context, method string, params, result any) error {
	err := c.conn.Call(ctx, method, params, result)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, refused := errors.AsType[*acp.Error](err); refused {
		return err
	}
	return c.failed("handle "+method, err)
}

// Done returns a channel closed when the child process exits.
func (c *Child) Done() <-chan struct{} {
	return c.done
}

// Alive reports whether the child process is still running.
func (c *Child) Alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// PID returns the child process ID.
func (c *Child) PID() int {
	return c.proc.Pid()
}

// Said returns the buffered stderr tail or exit code after the process exits.
func (c *Child) Said() string {
	select {
	case <-c.done:
	case <-time.After(time.Second):
	}
	c.mu.Lock()
	text := strings.TrimSpace(strings.Join(c.tail, "\n"))
	c.mu.Unlock()
	if text != "" {
		return text
	}
	if code, ended := c.proc.Poll(); ended {
		return fmt.Sprintf("exited with code %d", code)
	}
	return ""
}

// Tail returns the last lines of buffered stderr, or all lines if lines <= 0.
func (c *Child) Tail(lines int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.tail
	if lines > 0 && len(kept) > lines {
		kept = kept[len(kept)-lines:]
	}
	return strings.Join(kept, "\n")
}

// failed enriches an RPC or transport error with process exit diagnostics.
func (c *Child) failed(doing string, err error) error {
	if !errors.Is(err, acp.ErrClosed) && c.Alive() {
		return fmt.Errorf("NeMo Relay runtime failed to %s: %v.", doing, strings.TrimRight(err.Error(), "."))
	}
	said := c.Said()
	if said == "" {
		return fmt.Errorf("NeMo Relay runtime exited before it could %s.", doing)
	}
	return &Ended{Doing: doing, Said: said}
}

// Ended indicates the NeMo Relay runtime exited unexpectedly.
type Ended struct {
	Doing string
	// Buffered stderr tail or exit code description.
	Said string
}

func (e *Ended) Error() string {
	return fmt.Sprintf("NeMo Relay runtime exited before it could %s: %s", e.Doing, e.Said)
}

// Close closes the bridge connection and terminates the subprocess tree after a grace period.
func (c *Child) Close() {
	c.once.Do(func() {
		if c.conn != nil {
			c.conn.Close()
		}
		c.in.Close()
		select {
		case <-c.done:
			return
		case <-time.After(closeGrace):
		}
		c.proc.KillTree()
		select {
		case <-c.done:
		case <-time.After(closeGrace):
			c.proc.ForceKill()
		}
	})
}
