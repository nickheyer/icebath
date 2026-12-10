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

// Lines of what the program wrote to its standard error last that are kept to say why it failed, how long it is given to end on its own
// once nothing more is written to it, and how long its handshake may take
const (
	tailLines  = 40
	closeGrace = 3 * time.Second
	helloWait  = 30 * time.Second
)

// Purpose the ledger of the profile records an app server under
const Purpose = "codex-app-server"

// What starts an app server: the program, the folder it runs in, its environment, the log its standard error goes to, and the settings
// of the profile it runs for
type Launch struct {
	Command string
	Dir     string
	Env     map[string]string
	Log     string
	Config  *config.Config
}

// An app server icebath started, through the terminal host so it dies with icebath however icebath ends: the program, the connection to it
// and what it last wrote to its standard error
type Program struct {
	proc *terminal.HostProc
	conn *acp.Conn
	in   io.WriteCloser
	log  *logx.LineWriter
	// What it answered the handshake with
	Hello InitializeResponse
	// Closed once the program ended
	done chan struct{}
	once sync.Once

	mu   sync.Mutex
	tail []string
}

// Starts `codex app-server` with its standard streams held by icebath, has it answer the handshake as a client that takes the experimental
// part of the protocol, and serves what it asks and tells through the handler until it ends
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
		// What it wrote last is read before it is said to have ended, and a program it started that holds its standard error open is not
		// waited for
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
		// A refusal is Codex's words, which reach the screens and may quote the settings it read
		if refusal, refused := errors.AsType[*acp.Error](err); refused && l.Config != nil {
			err = errors.New(redact.Text(l.Config.Profile(), refusal.Error(), redact.Mode{Force: true}))
		}
		return nil, p.failed("answer its handshake", err)
	}
	return p, nil
}

// Keeps the last lines of the program's standard error, each written to its log too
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
		// What is kept to say why it failed reaches a session's failure and the screens, masked as its log line is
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

// Asks the program and waits for its answer, read into result unless that is nil. A refusal is an *acp.Error
func (p *Program) Call(ctx context.Context, method string, params, result any) error {
	err := p.conn.Call(ctx, method, params, result)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, refused := errors.AsType[*acp.Error](err); refused {
		return err
	}
	return p.failed("answer "+method, err)
}

// Tells the program something it sends no answer to
func (p *Program) Notify(method string, params any) error {
	return p.conn.Notify(method, params)
}

// Waits until what the program told before now was taken in
func (p *Program) Settle(ctx context.Context) error {
	return p.conn.Settle(ctx)
}

// Closed once the program ended
func (p *Program) Done() <-chan struct{} {
	return p.done
}

// Whether the program still runs
func (p *Program) Alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// Process id of the program
func (p *Program) PID() int {
	return p.proc.Pid()
}

// Why the program ended, as far as it said: the end of what it wrote to its standard error, otherwise the code it ended with. Empty while
// it runs and said nothing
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
		return fmt.Sprintf("it ended with exit code %d", code)
	}
	return ""
}

// The end of what the program wrote to its standard error, every line of it for zero
func (p *Program) Tail(lines int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.tail
	if lines > 0 && len(kept) > lines {
		kept = kept[len(kept)-lines:]
	}
	return strings.Join(kept, "\n")
}

// A failure of the program to do what it was asked, with what it said
func (p *Program) failed(doing string, err error) error {
	if !errors.Is(err, acp.ErrClosed) && p.Alive() {
		return fmt.Errorf("The Codex app server did not %s: %v.", doing, strings.TrimRight(err.Error(), "."))
	}
	said := p.Said()
	if said == "" {
		return fmt.Errorf("The Codex app server ended before it could %s.", doing)
	}
	return &Ended{Doing: doing, Said: said}
}

// The program ended before it answered
type Ended struct {
	Doing string
	// The end of what it wrote to its standard error, otherwise how it ended
	Said string
}

func (e *Ended) Error() string {
	return fmt.Sprintf("The Codex app server ended before it could %s. It said: %s", e.Doing, e.Said)
}

// Ends the conversation and the program: nothing more is written to it, which it ends on, and one that goes on is ended with everything it
// started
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
