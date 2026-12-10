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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// The program the interpreter of the runtime's environment runs: the bridge between icebath and nemo_relay, carried by icebath and written
// into the environment
//
//go:embed nemo_relay_bridge.py
var source []byte

// sha256 of the bridge this build carries, which the bridge reports of itself at the handshake
var Digest = func() string {
	sum := sha256.Sum256(source)
	return hex.EncodeToString(sum[:])
}()

// Version of the protocol between icebath and the bridge
const Protocol = 1

// Purpose the ledger of the profile records a runtime under
const Purpose = "nemo-relay"

// Lines of what the runtime wrote to its standard error last that are kept to say why it ended, how long it is given to end on its own once
// nothing more is written to it, and how long its handshake may take
const (
	tailLines  = 40
	closeGrace = 3 * time.Second
	helloWait  = 30 * time.Second
)

// Where the bridge is written into the environment of the interpreter: share/icebath of the environment
func Place(python string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(python)), "share", "icebath", "nemo_relay_bridge.py")
}

// Writes the bridge of this build into the environment of the interpreter unless the file there is it already, whole or not at all, so a
// runtime starting meanwhile reads the old one or the new one: the file's path
func Write(python string) (string, error) {
	path := Place(python)
	if held, err := os.ReadFile(path); err == nil && bytes.Equal(held, source) {
		return path, nil
	}
	return path, fsx.Write(path, source, 0o644)
}

// What starts a runtime: the interpreter of the environment, the folder it runs in, its environment, the log its standard error goes to,
// and the settings of the profile it runs for
type Launch struct {
	Python string
	Dir    string
	Env    map[string]string
	Log    string
	Config *config.Config
}

// A runtime icebath started, through the terminal host so it dies with icebath however icebath ends: the interpreter running the bridge,
// the connection to it, and what it last wrote to its standard error
type Child struct {
	proc *terminal.HostProc
	conn *acp.Conn
	in   io.WriteCloser
	log  *logx.LineWriter
	// What it answered the handshake with
	Hello Hello
	// Closed once the interpreter ended
	done chan struct{}
	once sync.Once

	mu   sync.Mutex
	tail []string
}

// Starts the interpreter on the bridge written into its environment, with its standard streams held by icebath, has it answer the handshake
// and serves what it asks through the handler until it ends
func Start(ctx context.Context, tm *terminal.Terminal, l Launch, handler acp.Handler, initialize Initialize) (*Child, error) {
	script, err := Write(l.Python)
	if err != nil {
		return nil, fmt.Errorf("The bridge of NeMo Relay could not be written into its environment: %w", err)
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
		return nil, c.failed("answer its handshake", err)
	}
	switch {
	case c.Hello.Protocol != Protocol:
		c.Close()
		return nil, fmt.Errorf("The bridge of NeMo Relay speaks protocol %d and icebath speaks %d.", c.Hello.Protocol, Protocol)
	case c.Hello.Bridge != Digest:
		c.Close()
		return nil, &Stale{Path: script}
	}
	return c, nil
}

// The bridge the runtime ran is not the one this build carries, such as one another icebath wrote meanwhile
type Stale struct{ Path string }

func (e *Stale) Error() string {
	return "The bridge of NeMo Relay at " + e.Path + " is not the one this icebath carries."
}

// Keeps the last lines the runtime wrote to its standard error, each written to its log too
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
		// What is kept to say why it ended is shown on screens and in failures, masked as its log line is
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

// Asks the runtime and waits for its answer, read into result unless that is nil. A refusal is an *acp.Error
func (c *Child) Call(ctx context.Context, method string, params, result any) error {
	err := c.conn.Call(ctx, method, params, result)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, refused := errors.AsType[*acp.Error](err); refused {
		return err
	}
	return c.failed("answer "+method, err)
}

// Closed once the runtime ended
func (c *Child) Done() <-chan struct{} {
	return c.done
}

// Whether the runtime still runs
func (c *Child) Alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// Process id of the runtime
func (c *Child) PID() int {
	return c.proc.Pid()
}

// Why the runtime ended, as far as it said: the end of what it wrote to its standard error, otherwise the code it ended with. Empty while
// it runs and said nothing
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
		return fmt.Sprintf("it ended with exit code %d", code)
	}
	return ""
}

// The end of what the runtime wrote to its standard error, every line of it for zero
func (c *Child) Tail(lines int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.tail
	if lines > 0 && len(kept) > lines {
		kept = kept[len(kept)-lines:]
	}
	return strings.Join(kept, "\n")
}

// A failure of the runtime to do what it was asked, with what it said
func (c *Child) failed(doing string, err error) error {
	if !errors.Is(err, acp.ErrClosed) && c.Alive() {
		return fmt.Errorf("The NeMo Relay runtime did not %s: %v.", doing, strings.TrimRight(err.Error(), "."))
	}
	said := c.Said()
	if said == "" {
		return fmt.Errorf("The NeMo Relay runtime ended before it could %s.", doing)
	}
	return &Ended{Doing: doing, Said: said}
}

// The runtime ended before it answered
type Ended struct {
	Doing string
	// The end of what it wrote to its standard error, otherwise how it ended
	Said string
}

func (e *Ended) Error() string {
	return fmt.Sprintf("The NeMo Relay runtime ended before it could %s. It said: %s", e.Doing, e.Said)
}

// Ends the conversation and the runtime: nothing more is written to it, which it ends on, and one that goes on is ended with everything it
// started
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
