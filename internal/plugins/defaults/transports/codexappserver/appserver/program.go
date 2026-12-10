package appserver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Stderr ring buffer size, shutdown grace period, and initialize handshake timeout.
const (
	tailLines  = 40
	closeGrace = 3 * time.Second
	helloWait  = 30 * time.Second
)

// Purpose recorded in the profile child-process ledger for Codex app server processes.
const Purpose = "codex-app-server"

// Launch configures how a Codex app server subprocess is started.
type Launch struct {
	Command string
	Dir     string
	Env     map[string]string
	Log     string
	Config  *config.Config
}

// Program manages a supervised Codex app server subprocess and its ACP connection.
type Program struct {
	proc *terminal.HostProc
	conn *acp.Conn
	in   io.WriteCloser
	log  *logx.LineWriter
	// Initialize handshake response from the app server.
	Hello InitializeResponse
	// Closed after the process exits and stderr draining completes.
	done chan struct{}
	once sync.Once

	mu   sync.Mutex
	tail []string
}

// Start launches `codex app-server`, performs the initialize handshake with experimental APIs enabled, and serves ACP messages via handler.
func Start(ctx context.Context, tm *terminal.Terminal, l Launch, handler acp.Handler, version string) (*Program, error) {
	cmd := exec.Command(l.Command, "app-server")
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
	p := &Program{proc: terminal.Watch(cmd), in: inW, done: make(chan struct{})}
	if tm != nil {
		p.proc.Own(tm.Supervisor)
	}
	terminal.RegisterChild(l.Config, p.proc.Pid(), Purpose)
	if l.Log != "" {
		p.log = logs.Lines(l.Config, l.Log, true)
	}
	read := make(chan struct{})
	go p.listen(errR, read)
	go func() {
		p.proc.Wait(0)
		// Drain buffered stderr before marking done, without blocking on descendant processes holding stderr open.
		select {
		case <-read:
		case <-time.After(time.Second):
			errR.Close()
		}
		outR.Close()
		p.proc.Release()
		close(p.done)
	}()
	p.conn = acp.NewConn(outR, inW, handler)
	go p.conn.Serve(context.Background())
	hello, cancel := context.WithTimeout(ctx, helloWait)
	defer cancel()
	err = p.conn.Call(hello, MethodInitialize, InitializeParams{ClientInfo: ClientInfo{Name: "icebath", Title: "icebath", Version: version},
		Capabilities: &Capabilities{ExperimentalAPI: true}}, &p.Hello)
	if err == nil {
		err = p.conn.Notify(NoticeInitialized, nil)
	}
	if err != nil {
		p.Close()
		// Redact handshake errors from Codex because they may quote user configuration values.
		if refusal, refused := errors.AsType[*acp.Error](err); refused && l.Config != nil {
			err = errors.New(redact.Text(l.Config.Profile(), refusal.Error(), redact.Mode{Force: true}))
		}
		return nil, p.failed("complete handshake", err)
	}
	return p, nil
}

// listen copies stderr lines to the log file and retains a redacted ring buffer for failure diagnostics.
func (p *Program) listen(r io.ReadCloser, read chan struct{}) {
	defer close(read)
	defer r.Close()
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 64<<10), 1<<20)
	for lines.Scan() {
		line := strings.ToValidUTF8(lines.Text(), "�")
		if p.log != nil {
			p.log.Write([]byte(line + "\n"))
		}
		// Redact buffered stderr lines because they may appear in session error messages.
		p.mu.Lock()
		if p.tail = append(p.tail, redact.LogLine(redact.Logged(line))); len(p.tail) > tailLines {
			p.tail = p.tail[len(p.tail)-tailLines:]
		}
		p.mu.Unlock()
	}
	if p.log != nil {
		p.log.Close()
	}
}

// Call sends an RPC request and decodes the response into result, preserving *acp.Error refusals.
func (p *Program) Call(ctx context.Context, method string, params, result any) error {
	err := p.conn.Call(ctx, method, params, result)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, refused := errors.AsType[*acp.Error](err); refused {
		return err
	}
	return p.failed("handle "+method, err)
}

// Notify sends a one-way JSON-RPC notification.
func (p *Program) Notify(method string, params any) error {
	return p.conn.Notify(method, params)
}

// Settle blocks until prior notifications from the app server have been processed.
func (p *Program) Settle(ctx context.Context) error {
	return p.conn.Settle(ctx)
}

// Done returns a channel that closes when the app server exits.
func (p *Program) Done() <-chan struct{} {
	return p.done
}

// Alive reports whether the app server process is still running.
func (p *Program) Alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// PID returns the OS process ID of the app server.
func (p *Program) PID() int {
	return p.proc.Pid()
}

// Said returns buffered stderr output or the exit code if the process terminated, or empty if still running silently.
func (p *Program) Said() string {
	select {
	case <-p.done:
	case <-time.After(time.Second):
	}
	p.mu.Lock()
	text := strings.TrimSpace(strings.Join(p.tail, "\n"))
	p.mu.Unlock()
	if text != "" {
		return text
	}
	if code, ended := p.proc.Poll(); ended {
		return fmt.Sprintf("exited with code %d", code)
	}
	return ""
}

// Tail returns up to the last lines of buffered stderr output (all buffered lines if lines <= 0).
func (p *Program) Tail(lines int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.tail
	if lines > 0 && len(kept) > lines {
		kept = kept[len(kept)-lines:]
	}
	return strings.Join(kept, "\n")
}

// failed formats an RPC failure, reporting process exit details if the app server terminated.
func (p *Program) failed(doing string, err error) error {
	if !errors.Is(err, acp.ErrClosed) && p.Alive() {
		return fmt.Errorf("Codex app server failed to %s: %v.", doing, strings.TrimRight(err.Error(), "."))
	}
	said := p.Said()
	if said == "" {
		return fmt.Errorf("Codex app server exited before it could %s.", doing)
	}
	return &Ended{Doing: doing, Said: said}
}

// Ended indicates the app server process exited before completing a request.
type Ended struct {
	Doing string
	// Trailing stderr output or process exit code description.
	Said string
}

func (e *Ended) Error() string {
	return fmt.Sprintf("Codex app server exited before it could %s. Output: %s", e.Doing, e.Said)
}

// Close closes the ACP connection and stdin, then terminates the process tree if it does not exit within closeGrace.
func (p *Program) Close() {
	p.once.Do(func() {
		if p.conn != nil {
			p.conn.Close()
		}
		p.in.Close()
		select {
		case <-p.done:
			return
		case <-time.After(closeGrace):
		}
		p.proc.KillTree()
		select {
		case <-p.done:
		case <-time.After(closeGrace):
			p.proc.ForceKill()
		}
	})
}
