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
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Lines of what a program wrote to its standard error that are kept to say why it ended, how long a program is given to end on its
// own once nothing more is written to it, how long one asked to end is given before it is killed, and how long its help is waited for
const (
	tailLines  = 40
	closeGrace = 500 * time.Millisecond
	endGrace   = 2 * time.Second
	helpWait   = 5 * time.Second
)

// A program started for one request
type process struct {
	// What it reads and what it writes
	in  io.WriteCloser
	out io.Reader
	// Closed once it ended
	done chan struct{}
	// Ends it without waiting for it: nothing more is written to it, which a program that speaks the protocol ends on. One that
	// goes on is asked to end, and killed when it still has not
	stop func()
	// kill kills it immediately. icebath does this on exit for a program that is still running. It is nil when the program does not need
	// to be killed.
	kill func()
	mu   sync.Mutex
	// The last lines it wrote to its standard error, and how it ended
	tail []string
	code int
}

// Why the program ended, as far as it said: the end of what it wrote to its standard error, otherwise the code it ended with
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

// What starts a program: its name and arguments, the folder it runs in and the variables it is given
type launch struct {
	command string
	args    []string
	dir     string
	env     map[string]string
}

// Starts the program with its standard streams held by icebath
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
	if err := cmd.Start(); err != nil {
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
		err := cmd.Wait()
		// What it wrote last is read before it is said to have ended, and a program it started that holds its standard error open is
		// not waited for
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
		outR.Close()
		close(p.done)
	}()
	p.kill = func() { cmd.Process.Kill() }
	var once sync.Once
	p.stop = func() {
		once.Do(func() {
			inW.Close()
			// The answer is not held up by how long the program takes to go
			go func() {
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

// Where the help of a program names the flag that has it speak the protocol
var protocolFlag = regexp.MustCompile(`(?m)(?:^|[\s\[])--acp(?:[\s=\],]|$)`)

// Whether the program takes the flag it is about to be started with, as far as its help tells: a program whose help was read and
// names no such flag does not, which is said before a start that could only fail in ways nobody could read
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
	// A program it starts that holds the output open is not waited for past the end of the wait
	cmd.WaitDelay = time.Second
	proc.HideWindow(cmd)
	help, err := cmd.Output()
	if err != nil {
		return true
	}
	takes := protocolFlag.Match(help)
	r.probed.Store(l.command, takes)
	return takes
}

// One conversation with a program over the protocol: the program, what it said of the session it made, and what it wrote so far
type session struct {
	r     *registrant
	cfg   *config.Config
	route provider.Route
	// Kind of the provider, which says what the program is called and how it signs in
	spec  provider.Spec
	label string
	l     launch
	proc  *process
	conn  *acp.Conn
	state acp.SessionState
	// Whether the program is handed the files of the session's folder, which listing its models needs none of, and whether it may
	// write them, which a session that asks before its files change keeps to the tools that ask
	reads, writes bool
	fn            provider.StreamFunc

	mu      sync.Mutex
	text    strings.Builder
	thought strings.Builder
	// How much of the text was told on as it came, and whether the answer to the prompt is in, after which nothing more is told
	told int
	over bool
}

// Ways of changing files that ask a person before a file changes, which a program can't ask through the protocol
var askedEdits = []string{toolsconfig.EditsAsk, toolsconfig.EditsWorkspace, toolsconfig.EditsSession}

// Starts the program of the provider and has it make a session in the folder, handing it the files there where files is set
func (r *registrant) open(ctx context.Context, cfg *config.Config, route provider.Route, instance provider.Instance, dir string, files bool,
	fn provider.StreamFunc) (*session, error) {
	// A route that names its own program runs that, whatever its provider would
	command, args := route.Command, route.Args
	if command == "" {
		var err error
		if command, args, err = instance.Launch(cfg.LookupEnv); err != nil {
			return nil, err
		}
	}
	s := &session{r: r, cfg: cfg, route: route, spec: instance.Spec, label: instance.Label(), reads: files,
		writes: files && !slices.Contains(askedEdits, cfg.GetString(toolsconfig.EditApproval)), fn: fn,
		l: launch{command: command, args: args, dir: dir, env: cfg.Environ()}}
	if command == "" {
		return nil, s.failed(provider.ErrInvalidRequest, "%s names no program to run. Set Command in the settings of the provider in /providers.", s.label)
	}
	found, ok := provider.Locate(command, cfg.LookupEnv)
	if !ok {
		return nil, s.failed(provider.ErrInvalidRequest, "%s could not be started: there is no program named %s on this computer. %s", s.label,
			command, missing(instance))
	}
	s.l.command = found
	if !r.speaks(ctx, s.l) {
		return nil, s.failed(provider.ErrInvalidRequest, "%s can't be reached through %s: the help of the program names no --acp option, so it is an "+
			"older release or another program of the same name. Install a release that has it, or name the right program in the settings of "+
			"the provider in /providers.", s.label, found)
	}
	var err error
	if s.proc, err = r.started(ctx, s.l); err != nil {
		return nil, s.failed(provider.ErrInvalidRequest, "%s could not be started: %s. %s", s.label, strs.Full(err.Error()), missing(instance))
	}
	s.conn = acp.NewConn(s.proc.out, s.proc.in, s)
	go s.conn.Serve(context.WithoutCancel(ctx))
	var hello acp.InitializeResponse
	if err := s.call(ctx, acp.MethodInitialize, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersion,
		ClientCapabilities: &acp.ClientCapabilities{FS: &acp.FileSystemCapabilities{ReadTextFile: s.reads, WriteTextFile: s.writes}},
		ClientInfo:         &acp.Implementation{Name: "icebath", Title: "icebath", Version: provider.Version()}}, &hello); err != nil {
		s.close()
		return nil, err
	}
	if err := s.call(ctx, acp.MethodSessionNew, acp.SessionRequest{Cwd: dir, MCPServers: []acp.MCPServer{}}, &s.state); err != nil {
		s.close()
		return nil, err
	}
	if s.state.SessionID == "" {
		s.close()
		return nil, s.failed(provider.ErrServer, "%s made no session to answer in.", s.label)
	}
	return s, nil
}

// What to do about a program that is not there, as far as its kind says
func missing(instance provider.Instance) string {
	spec := instance.Spec
	names := slices.DeleteFunc(slices.Clone(spec.ProcessCommandEnvVars), func(name string) bool { return strings.TrimSpace(name) == "" })
	hint := "Install it"
	if install := spec.AccountCard["install"]; install != "" {
		hint = "Install it with " + install
	}
	if len(names) > 0 {
		return hint + ", or set " + strs.Or(names) + " to where it is."
	}
	return hint + ", or name where it is under Command in the settings of the provider in /providers."
}

// A failure of the request in icebath's own words
func (s *session) failed(kind provider.ErrorKind, format string, args ...any) error {
	return &provider.APIError{Provider: s.route.Provider, Model: s.route.Model, Kind: kind, Message: fmt.Sprintf(format, args...), Own: true}
}

// What the old GitHub CLI extension says when it is the program that was started in place of the Copilot CLI: its name, with one of the
// words it says it is gone in
var retired = [][]string{{"gh-copilot"}, {"has been deprecated", "no commands will be executed"}}

// Asks the program and waits for its answer, saying in icebath's words what went wrong when it gives none
func (s *session) call(ctx context.Context, method string, params, result any) error {
	err := s.conn.Call(ctx, method, params, result)
	if err == nil {
		// What the program told before it answered is taken in before the answer is acted on
		s.conn.Settle(ctx)
		return nil
	}
	if ended := ctx.Err(); ended != nil {
		if errors.Is(ended, context.DeadlineExceeded) {
			return s.failed(provider.ErrNetwork, "%s did not answer %s in time.", s.label, method)
		}
		return ended
	}
	if refused, ok := errors.AsType[*acp.Error](err); ok {
		if refused.Code == acp.CodeAuthRequired {
			hint := "Sign in to the program, then send the message again."
			if command := s.spec.AccountCard["cli_command"]; command != "" {
				hint = "Run " + command + " in a terminal to sign in, then send the message again."
			}
			return s.failed(provider.ErrAuth, "%s is not signed in. %s", s.label, hint)
		}
		return s.failed(provider.ErrServer, "%s refused %s: %s", s.label, method, strs.Full(refused.Error()))
	}
	// The stream closed under the request: the program ended, which what it wrote last explains
	said := s.proc.said()
	lower := strings.ToLower(said)
	old := true
	for _, marks := range retired {
		old = old && slices.ContainsFunc(marks, func(mark string) bool { return strings.Contains(lower, mark) })
	}
	if old {
		return s.failed(provider.ErrInvalidRequest, "%s needs the GitHub Copilot CLI, and the program that was started is the old gh copilot "+
			"extension, which GitHub retired. Install the CLI with npm install -g @github/copilot, or use the GitHub Copilot provider in "+
			"/providers, which does not need a program. The program said: %s", s.label, said)
	}
	return s.failed(provider.ErrServer, "%s ended before it answered %s. The program said: %s", s.label, method, said)
}

// Ends the conversation and the program
func (s *session) close() {
	if s.conn != nil {
		s.conn.Close()
	}
	if s.proc != nil {
		s.proc.stop()
	}
}

// Takes what the program tells of the session until its answer to the prompt is in: the text and the thoughts it writes are kept, and
// told on as they come
func (s *session) Notification(_ context.Context, method string, params json.RawMessage) {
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

// Answers what the program asks of icebath. The program is the model of the request and nothing more: the tools it would run itself
// are refused, as the agent runs the tools it asks for, and of the files it is handed only those of the session's folder
func (s *session) Request(_ context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case acp.MethodSessionRequestPermission:
		return acp.RequestPermissionResponse{Outcome: acp.PermissionOutcome{Cancelled: true}}, nil
	case acp.MethodFSReadTextFile:
		if !s.reads {
			return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "Files can't be reached while the models are listed."}
		}
		var request acp.ReadTextFileRequest
		if err := json.Unmarshal(params, &request); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
		return readFile(s.cfg, s.r.tools, s.l.dir, request)
	case acp.MethodFSWriteTextFile:
		switch {
		case !s.reads:
			return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "Files can't be reached while the models are listed."}
		case !s.writes:
			return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "This session asks before its files change, so a file changes only " +
				"through a call of one of the tools on offer, which asks."}
		}
		var request acp.WriteTextFileRequest
		if err := json.Unmarshal(params, &request); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
		return struct{}{}, writeFile(s.cfg, s.r.tools, s.l.dir, request)
	}
	return nil, acp.MethodNotFound(method)
}

// Whether the program says a model of its list is turned off for the account, as the Copilot CLI marks them
func off(meta acp.Meta) bool {
	enablement, _ := meta["copilotEnablement"].(string)
	return strings.EqualFold(strings.TrimSpace(enablement), "disabled")
}

// The option of the session that picks its model, when the program offers one
func (s *session) modelOption() (acp.SessionConfigOption, bool) {
	for _, option := range s.state.ConfigOptions {
		if !option.Boolean && (option.Category == "model" || option.ID == "model") {
			return option, true
		}
	}
	return acp.SessionConfigOption{}, false
}

// listed returns the models the program offers the account it is signed in with, in its order, those turned off for it left out: each with
// the name the program shows and whether it is the one the session starts with.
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

// The ids of the models the program offers the account it is signed in with, those turned off for it left out
func (s *session) models() []string {
	var ids []string
	for _, row := range s.listed() {
		ids = append(ids, row.ID)
	}
	return ids
}

// Has the session answer with the model, where the program offers it. A model the program does not offer, and a choice it refuses,
// leave the program at the model it picks itself, which the user is told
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
		err = fmt.Errorf("it offers %s", strs.Filled(strs.And(offered), "no models"))
	}
	if err != nil && ctx.Err() == nil && s.fn != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.fn(provider.StreamEvent{Kind: provider.EventStatus, Text: fmt.Sprintf("%s could not be set to the model %s, so it answers with the "+
			"model it picks itself: %s.", s.label, model, strings.TrimRight(err.Error(), "."))})
	}
}
