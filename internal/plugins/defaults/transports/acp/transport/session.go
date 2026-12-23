package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Process output buffer and shutdown/probe timeout constants.
const (
	tailLines  = 40
	closeGrace = 500 * time.Millisecond
	endGrace   = 2 * time.Second
	helpWait   = 5 * time.Second
)

// process manages a spawned ACP agent subprocess.
type process struct {
	// Stdin and stdout pipes.
	in  io.WriteCloser
	out io.Reader
	// Closed after the process exits and stderr drains.
	done chan struct{}
	// stop closes stdin and terminates the process asynchronously after grace periods.
	stop func()
	// kill immediately terminates the process on icebath shutdown (may be nil in tests).
	kill func()
	mu   sync.Mutex
	// Recent stderr lines and exit code.
	tail []string
	code int
}

// said returns the buffered stderr tail, or the exit code if stderr was empty.
func (p *process) said() string {
	select {
	case <-p.done:
	case <-time.After(time.Second):
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if text := strings.TrimSpace(strings.Join(p.tail, "\n")); text != "" {
		return text
	}
	return fmt.Sprintf("exit code %d", p.code)
}

// launch stores the command, arguments, working directory, and environment for a subprocess.
type launch struct {
	command string
	args    []string
	dir     string
	env     map[string]string
}

// start spawns the ACP subprocess and captures its stdio streams.
func start(_ context.Context, l launch) (*process, error) {
	cmd := exec.Command(l.command, l.args...)
	cmd.Dir, cmd.Env = l.dir, proc.Environ(l.env)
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
	// Starts the external agent process under OS locked-skill protection since it can write files directly.
	stamp := fence.Stamp()
	if err := fence.Start(cmd); err != nil {
		shut()
		return nil, err
	}
	inR.Close()
	outW.Close()
	errW.Close()
	p := &process{in: inW, out: outR, done: make(chan struct{})}
	read := make(chan struct{})
	go func() {
		defer close(read)
		defer errR.Close()
		defer transport.Recovered("reading an ACP provider's error output")
		lines := bufio.NewScanner(errR)
		lines.Buffer(make([]byte, 64<<10), 1<<20)
		for lines.Scan() {
			p.mu.Lock()
			if p.tail = append(p.tail, strings.ToValidUTF8(lines.Text(), "�")); len(p.tail) > tailLines {
				p.tail = p.tail[len(p.tail)-tailLines:]
			}
			p.mu.Unlock()
		}
	}()
	go func() {
		defer close(p.done)
		defer outR.Close()
		defer transport.Recovered("waiting for an ACP provider process to exit")
		err := cmd.Wait()
		// Drain stderr briefly after exit without blocking forever on grandchild processes.
		select {
		case <-read:
		case <-time.After(time.Second):
			errR.Close()
		}
		p.mu.Lock()
		if exited, ok := errors.AsType[*exec.ExitError](err); ok {
			p.code = proc.ExitCode(exited.ProcessState)
		}
		p.mu.Unlock()
	}()
	p.kill = func() { cmd.Process.Kill() }
	// Where the hold cannot reach a running process, a lock change ends the program, and the next request starts it again.
	go func() {
		select {
		case <-p.done:
		case <-fence.Moved(stamp):
			cmd.Process.Kill()
		}
	}()
	var once sync.Once
	p.stop = func() {
		once.Do(func() {
			inW.Close()
			// Terminate asynchronously so the caller does not wait on process exit.
			go func() {
				defer transport.Recovered("stopping an ACP provider process")
				select {
				case <-p.done:
					return
				case <-time.After(closeGrace):
				}
				if runtime.GOOS == "windows" || cmd.Process.Signal(syscall.SIGTERM) != nil {
					cmd.Process.Kill()
				}
				select {
				case <-p.done:
				case <-time.After(endGrace):
					cmd.Process.Kill()
				}
			}()
		})
	}
	return p, nil
}

// protocolFlag matches the --acp option in --help output, compiled on first use.
var protocolFlag = lazyRegexp(`(?m)(?:^|[\s\[])--acp(?:[\s=\],]|$)`)

// speaks probes --help once per binary when --acp is passed to verify the binary supports ACP.
func (r *registrant) speaks(ctx context.Context, l launch) bool {
	if !slices.Contains(l.args, "--acp") {
		return true
	}
	if known, ok := r.probed.Load(l.command); ok {
		return known.(bool)
	}
	asking, cancel := context.WithTimeout(ctx, helpWait)
	defer cancel()
	cmd := exec.CommandContext(asking, l.command, "--help")
	cmd.Dir, cmd.Env = l.dir, proc.Environ(l.env)
	// Bound wait time if a child process leaves stdout open.
	cmd.WaitDelay = time.Second
	proc.HideWindow(cmd)
	help, err := fence.Output(cmd)
	if err != nil {
		return true
	}
	takes := protocolFlag().Match(help)
	r.probed.Store(l.command, takes)
	return takes
}

// openOptions configures an ACP subprocess session opened by registrant.open.
type openOptions struct {
	dir       string
	files     bool
	sessionID string
	source    string
	host      *provider.Session
	fn        provider.StreamFunc
}

// session tracks a single ACP request/response connection to a subprocess.
type session struct {
	r     *registrant
	cfg   *config.Config
	route provider.Route
	// Provider spec describing the binary and auth flow.
	spec      provider.Spec
	label     string
	sessionID string
	source    string
	host      *provider.Session
	turnCtx   context.Context
	l         launch
	proc      *process
	conn      *acp.Conn
	state     acp.SessionState
	// File read/write and terminal capabilities granted to the ACP subprocess.
	reads, writes, terminals bool
	fn                       provider.StreamFunc

	termsMu sync.Mutex
	terms   map[string]*acpTerminal

	mu      sync.Mutex
	text    strings.Builder
	thought strings.Builder
	// Streamed byte offset and completion flag.
	told int
	over bool
	// Panic recovered while handling the provider's updates, which ended the connection and fails the request.
	crash *transport.CrashError
}

// askedEdits lists edit-approval modes that require confirmation through icebath approvals.
var askedEdits = []string{toolsconfig.EditsAsk, toolsconfig.EditsWorkspace, toolsconfig.EditsSession}

// open spawns the ACP subprocess, initializes the protocol handshake, and creates a session in opts.dir.
func (r *registrant) open(ctx context.Context, cfg *config.Config, route provider.Route, instance provider.Instance, opts openOptions) (*session, error) {
	// Route-level command overrides the provider default.
	command, args := route.Command, route.Args
	if command == "" {
		var err error
		if command, args, err = instance.Launch(cfg.LookupEnv); err != nil {
			return nil, err
		}
	}
	s := &session{r: r, cfg: cfg, route: route, spec: instance.Spec, label: instance.Label(), sessionID: opts.sessionID,
		source: opts.source, host: opts.host, turnCtx: ctx, reads: opts.files, fn: opts.fn, terms: map[string]*acpTerminal{},
		l: launch{command: command, args: args, dir: opts.dir, env: cfg.Environ()}}
	s.writes = opts.files && tools.Unusable(cfg, toolsconfig.EditApproval) == nil &&
		(!slices.Contains(askedEdits, cfg.GetString(toolsconfig.EditApproval)) || s.canApprove())
	s.terminals = opts.files && r.terminal != nil && s.canCommand()
	if command == "" {
		return nil, s.failed(provider.ErrInvalidRequest, "%s has no command configured. Set Command in the provider settings in /providers.", s.label)
	}
	found, ok := provider.Locate(command, cfg.LookupEnv)
	if !ok {
		return nil, s.failed(provider.ErrInvalidRequest, "%s could not start: executable %q was not found. %s", s.label,
			command, missing(instance))
	}
	s.l.command = found
	if !r.speaks(ctx, s.l) {
		return nil, s.failed(provider.ErrInvalidRequest, "%s cannot run via %s: its --help output has no --acp option, so it may be an "+
			"older release or a different binary. Install a compatible release or set Command in /providers.", s.label, found)
	}
	var err error
	if s.proc, err = r.started(ctx, s.l); err != nil {
		return nil, s.failed(provider.ErrInvalidRequest, "%s failed to start: %s. %s", s.label, strs.Full(err.Error()), missing(instance))
	}
	s.conn = acp.NewConn(s.proc.out, s.proc.in, s)
	go s.conn.Serve(context.WithoutCancel(ctx))
	var hello acp.InitializeResponse
	if err := s.call(ctx, acp.MethodInitialize, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersion,
		ClientCapabilities: &acp.ClientCapabilities{
			FS:       &acp.FileSystemCapabilities{ReadTextFile: s.reads, WriteTextFile: s.writes},
			Terminal: s.terminals,
		},
		ClientInfo: &acp.Implementation{Name: "icebath", Title: "icebath", Version: provider.Version()}}, &hello); err != nil {
		s.close()
		return nil, err
	}
	if err := s.call(ctx, acp.MethodSessionNew, acp.SessionRequest{Cwd: opts.dir, MCPServers: []acp.MCPServer{}}, &s.state); err != nil {
		s.close()
		return nil, err
	}
	if s.state.SessionID == "" {
		s.close()
		return nil, s.failed(provider.ErrServer, "%s did not return a session ID.", s.label)
	}
	return s, nil
}

// missing formats installation or configuration instructions for a missing ACP binary.
func missing(instance provider.Instance) string {
	spec := instance.Spec
	names := slices.DeleteFunc(slices.Clone(spec.ProcessCommandEnvVars), func(name string) bool { return strings.TrimSpace(name) == "" })
	hint := "Install it"
	if install := spec.AccountCard["install"]; install != "" {
		hint = "Install it with " + install
	}
	if len(names) > 0 {
		return hint + ", or set " + strs.Or(names) + " to its path."
	}
	return hint + ", or set Command in the provider settings in /providers."
}

// failed constructs an APIError attributed to icebath.
func (s *session) failed(kind provider.ErrorKind, format string, args ...any) error {
	return &provider.APIError{Provider: s.route.Provider, Model: s.route.Model, Kind: kind, Message: fmt.Sprintf(format, args...), Own: true}
}

// retired matches stderr output from the deprecated gh-copilot extension.
var retired = [][]string{{"gh-copilot"}, {"has been deprecated", "no commands will be executed"}}

// call sends an ACP RPC request and translates timeouts, auth errors, and early exits into APIErrors.
func (s *session) call(ctx context.Context, method string, params, result any) error {
	err := s.conn.Call(ctx, method, params, result)
	if err == nil {
		// Drain pending notifications before acting on the response.
		s.conn.Settle(ctx)
		return nil
	}
	if crash := s.crashed(err); crash != nil {
		return transport.Refused{Route: s.route, Model: s.route.Model}.Transport(ctx, crash)
	}
	if ended := ctx.Err(); ended != nil {
		if errors.Is(ended, context.DeadlineExceeded) {
			return s.failed(provider.ErrNetwork, "%s timed out waiting for %s.", s.label, method)
		}
		return ended
	}
	if refused, ok := errors.AsType[*acp.Error](err); ok {
		if refused.Code == acp.CodeAuthRequired {
			hint := "Sign in to the CLI, then resend your message."
			if command := s.spec.AccountCard["cli_command"]; command != "" {
				hint = "Run " + command + " in a terminal to sign in, then resend your message."
			}
			return s.failed(provider.ErrAuth, "%s is not signed in. %s", s.label, hint)
		}
		var kinds *provider.Registry
		if s.r != nil {
			kinds = s.r.providers
		}
		classified, _ := transport.Refused{Route: s.route, Model: s.route.Model, Spec: s.spec, Kinds: kinds}.Transport(
			context.Background(), errors.New(refused.Error())).(*provider.APIError)
		if classified == nil {
			classified = &provider.APIError{Provider: s.route.Provider, Model: s.route.Model}
		}
		if classified.Kind == "" || classified.Kind == provider.ErrUnknown {
			classified.Kind, classified.Reason, classified.Hints = provider.ErrServer, provider.ReasonServerError, provider.Hints{Retry: true}
		}
		classified.Own = false
		classified.Message = fmt.Sprintf("%s rejected %s: %s", s.label, method, strs.Full(refused.Error()))
		return classified
	}
	// Process exited before replying; inspect stderr for details.
	said := s.proc.said()
	lower := strings.ToLower(said)
	old := true
	for _, marks := range retired {
		old = old && slices.ContainsFunc(marks, func(mark string) bool { return strings.Contains(lower, mark) })
	}
	if old {
		return s.failed(provider.ErrInvalidRequest, "%s requires the GitHub Copilot CLI, but the deprecated gh-copilot extension ran instead. "+
			"Install the CLI with npm install -g @github/copilot, or switch to the GitHub Copilot provider in /providers. Output: %s", s.label, said)
	}
	return s.failed(provider.ErrServer, "%s exited before answering %s. Output: %s", s.label, method, said)
}

// crashed returns the panic that ended the connection to the provider, whether reading its messages or handling one, or nil.
func (s *session) crashed(err error) *transport.CrashError {
	if panicked, ok := errors.AsType[*acp.Panic](err); ok {
		return &transport.CrashError{Doing: "reading " + s.label + "'s reply", Value: panicked.Value}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.crash
}

// close shuts down active client terminals, the ACP connection, and the subprocess.
func (s *session) close() {
	s.closeTerminals()
	if s.conn != nil {
		s.conn.Close()
	}
	if s.proc != nil {
		s.proc.stop()
	}
}

// requestContext derives a context canceled when either the ACP request ctx or the active turn ctx ends.
func (s *session) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.turnCtx == nil {
		return ctx, func() {}
	}
	derived, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.turnCtx, cancel)
	return derived, func() {
		stop()
		cancel()
	}
}

// Notification handles streaming message and thought chunks until the prompt completes.
func (s *session) Notification(_ context.Context, method string, params json.RawMessage) {
	// A panic while handling the provider's update, such as in the consumer's stream callback, closes the connection so the waiting
	// prompt fails with a *transport.CrashError instead of the process ending.
	defer func() {
		if p := recover(); p != nil {
			crash := transport.Crashed("reading "+s.label+"'s reply", p)
			s.mu.Lock()
			s.crash = crash
			s.mu.Unlock()
			s.conn.Close()
		}
	}()
	if method != acp.MethodSessionUpdate {
		return
	}
	var told acp.SessionNotification
	if json.Unmarshal(params, &told) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return
	}
	switch update := told.Update; {
	case update.AgentMessage != nil && update.AgentMessage.Content.Text != nil:
		s.text.WriteString(update.AgentMessage.Content.Text.Text)
		whole := s.text.String()
		if upto := shown(whole); upto > s.told && s.fn != nil {
			s.fn(provider.StreamEvent{Kind: provider.EventTextDelta, Text: whole[s.told:upto]})
			s.told = upto
		}
	case update.AgentThought != nil && update.AgentThought.Content.Text != nil:
		piece := update.AgentThought.Content.Text.Text
		s.thought.WriteString(piece)
		if piece != "" && s.fn != nil {
			s.fn(provider.StreamEvent{Kind: provider.EventReasoningDelta, Text: piece})
		}
	}
}

// Request handles ACP callbacks from the subprocess for tool permissions, session-scoped file access, and client terminals.
func (s *session) Request(ctx context.Context, method string, params json.RawMessage) (any, error) {
	reqCtx, cancel := s.requestContext(ctx)
	defer cancel()
	switch method {
	case acp.MethodSessionRequestPermission:
		return s.requestPermission(reqCtx, params)
	case acp.MethodFSReadTextFile:
		if !s.reads {
			return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "File access is disabled while listing models."}
		}
		var request acp.ReadTextFileRequest
		if err := json.Unmarshal(params, &request); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
		return readFile(s.cfg, s.r.tools, s.l.dir, request)
	case acp.MethodFSWriteTextFile:
		switch {
		case !s.reads:
			return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "File access is disabled while listing models."}
		case !s.writes:
			return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "File writes require approval, which is not available in this session."}
		}
		var request acp.WriteTextFileRequest
		if err := json.Unmarshal(params, &request); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
		return struct{}{}, s.writeFile(reqCtx, request)
	case acp.MethodTerminalCreate:
		if !s.terminals {
			return nil, acp.MethodNotFound(method)
		}
		return s.terminalCreate(reqCtx, params)
	case acp.MethodTerminalOutput:
		if !s.terminals {
			return nil, acp.MethodNotFound(method)
		}
		return s.terminalOutput(reqCtx, params)
	case acp.MethodTerminalWaitForExit:
		if !s.terminals {
			return nil, acp.MethodNotFound(method)
		}
		return s.terminalWaitForExit(reqCtx, params)
	case acp.MethodTerminalKill:
		if !s.terminals {
			return nil, acp.MethodNotFound(method)
		}
		return s.terminalKill(reqCtx, params)
	case acp.MethodTerminalRelease:
		if !s.terminals {
			return nil, acp.MethodNotFound(method)
		}
		return s.terminalRelease(reqCtx, params)
	}
	return nil, acp.MethodNotFound(method)
}

// off reports whether an ACP model entry is marked disabled (e.g., via copilotEnablement).
func off(meta acp.Meta) bool {
	enablement, _ := meta["copilotEnablement"].(string)
	return strings.EqualFold(strings.TrimSpace(enablement), "disabled")
}

// modelOption returns the ACP config option that selects the model, if present.
func (s *session) modelOption() (acp.SessionConfigOption, bool) {
	for _, option := range s.state.ConfigOptions {
		if !option.Boolean && (option.Category == "model" || option.ID == "model") {
			return option, true
		}
	}
	return acp.SessionConfigOption{}, false
}

// listed returns enabled models offered by the ACP session in display order, marking the active default.
func (s *session) listed() []provider.Facts {
	var rows []provider.Facts
	current := ""
	add := func(id, name string, meta acp.Meta) {
		id = strings.TrimSpace(id)
		if id == "" || off(meta) || slices.ContainsFunc(rows, func(row provider.Facts) bool { return row.ID == id }) {
			return
		}
		rows = append(rows, provider.Facts{ID: id, Title: strings.TrimSpace(name), Kind: "chat", Rank: len(rows) + 1, Default: id == current})
	}
	if option, ok := s.modelOption(); ok {
		current = strings.TrimSpace(option.Value)
		for _, choice := range option.Choices {
			add(choice.Value, choice.Name, choice.Meta)
		}
		for _, group := range option.Groups {
			for _, choice := range group.Options {
				add(choice.Value, choice.Name, choice.Meta)
			}
		}
		return rows
	}
	if s.state.Models != nil {
		current = strings.TrimSpace(s.state.Models.CurrentModelID)
		for _, model := range s.state.Models.AvailableModels {
			add(model.ModelID, model.Name, model.Meta)
		}
	}
	return rows
}

// models returns the IDs of enabled models from the ACP session.
func (s *session) models() []string {
	var ids []string
	for _, row := range s.listed() {
		ids = append(ids, row.ID)
	}
	return ids
}

// pick selects model on the ACP session when offered, emitting a status event if the agent rejects it.
func (s *session) pick(ctx context.Context, model string) {
	offered := s.models()
	var err error
	switch option, ok := s.modelOption(); {
	case ok && slices.Contains(offered, model):
		err = s.conn.Call(ctx, acp.MethodSessionSetConfigOption, acp.SetSessionConfigOptionRequest{SessionID: s.state.SessionID,
			ConfigID: strs.Filled(option.ID, "model"), Value: model}, nil)
	case !ok && (len(offered) == 0 || slices.Contains(offered, model)):
		err = s.conn.Call(ctx, acp.MethodSessionSetModel, acp.SetSessionModelRequest{SessionID: s.state.SessionID, ModelID: model}, nil)
	default:
		err = fmt.Errorf("available models: %s", strs.Filled(strs.And(offered), "none"))
	}
	if err != nil && ctx.Err() == nil && s.fn != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.fn(provider.StreamEvent{Kind: provider.EventStatus, Text: fmt.Sprintf("%s could not switch to model %s, using its default instead: %s.",
			s.label, model, strings.TrimRight(err.Error(), "."))})
	}
}
