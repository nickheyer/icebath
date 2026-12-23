package server

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	linesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lines/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lines/v1/linesv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// longest caps the trailing character count kept per line in the session shell output file.
// Longer output sets Cut, which tells a client that only the tail was kept.
const longest = 8000

// drain is how long the server keeps reading buffered pipe output after a command exits
// before abandoning backgrounded child processes.
const drain = time.Second

// flush is the maximum wait before sending partial output without a newline (such as a prompt).
const flush = 200 * time.Millisecond

// heldMost caps raw output buffered awaiting secret redaction before flushing.
// sentKept retains a prefix of already-sent output from a line start for line-context redaction.
const (
	heldMost = 64 << 10
	sentKept = 4 << 10
)

// lineLimit bounds a command the user typed, so a stray long-running one cannot hold the session's shell.
const lineLimit = 2 * time.Minute

// lineUsage explains the shell line to a user who sent a bare "!".
const lineUsage = "Usage: !<command>. Runs a shell command in the session's folder without asking the model, for example !git status."

// outputFile defines the per-session filename extension in the shell-output directory.
var outputFile = sessions.Filename{After: ".jsonl"}

// service executes the shell commands a person types after ! in a session.
// Commands run in the session directory on the server host, stream redacted output to the client,
// and persist to the session shell-output file for transcript display without exposing them to the model.
type service struct {
	config   *config.Config
	sessions *sessions.Registry
	terminal *terminal.Terminal
	// Approval gate a typed command passes before it runs, as the terminal tool's commands do.
	approvals *approvals.Approvals
	// mu serializes writes to shell output files.
	mu sync.Mutex
}

func Register(registry *server.Registry, cfg *config.Config, stores *sessions.Registry, host *terminal.Terminal, gate *approvals.Approvals) {
	registry.Register(&service{config: cfg, sessions: stores, terminal: host, approvals: gate})
	stores.Register(leaves{})
}

func (s *service) Mount(services *connect.Server) {
	linesv1connect.RegisterLineServiceHandler(services, s)
}

// chat resolves the profile config, the session (nil without one) and the working directory for a run request, validating that any
// provided session ID belongs to that profile.
func (s *service) chat(ctx context.Context, request *linesv1.RunRequest) (*config.Config, *sessionsv1.Session, string, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, nil, "", err
	}
	folder := request.GetFolder()
	id := request.GetSessionId()
	if id == "" {
		return cfg, nil, folder, nil
	}
	store, err := s.sessions.Of(cfg)
	if err != nil {
		return nil, nil, "", err
	}
	session, err := store.Get(ctx, id)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return nil, nil, "", err
	case err != nil || session.GetProfile() != cfg.Profile():
		return nil, nil, "", connect.NewError(connect.CodeNotFound, "Session "+id+" does not exist in profile "+cfg.Profile()+". Your sessions are in /sessions.")
	}
	if session.GetDirectory() != "" {
		folder = session.GetDirectory()
	}
	return cfg, session, folder, nil
}

// typed reports whether a session of source has a person at a keyboard: a client app or an editor. Chat app, API and scheduled
// sessions have nobody there, so running typed commands for them would be a remote execution route.
func typed(source string) bool {
	return surface.IsTyped(source)
}

func (s *service) Run(ctx context.Context, request *linesv1.RunRequest, stream linesv1connect.LineServiceRunServerStream) error {
	if strings.TrimSpace(request.GetLine()) == "" {
		return connect.NewError(connect.CodeInvalidArgument, lineUsage)
	}
	cfg, session, folder, err := s.chat(ctx, request)
	if err != nil {
		return err
	}
	if session != nil {
		if err := s.sessions.Guard(ctx, session.GetId()); err != nil {
			return err
		}
		if !typed(session.GetSource()) {
			return connect.NewError(connect.CodePermissionDenied, "Shell lines run only in sessions a person types in, opened from a "+
				"client app or an editor.")
		}
	}
	settings := cfg
	if session != nil {
		settings = sessions.Settings(cfg, session)
	}
	_, hosted := terminal.Hosted(settings)
	// A line of a session whose commands run in a container, on another machine or in a hosted sandbox runs there too, never on this
	// machine behind the session's back.
	if session != nil && (hosted || s.elsewhere(ctx, settings, session.GetId())) {
		return s.runThere(ctx, stream, cfg, settings, session, request, folder)
	}
	// A hosted profile acts only inside its sandbox, and a line of no session runs on this machine, so not even its folder is looked at.
	if hosted {
		return connect.NewError(connect.CodePermissionDenied, "A shell line with no session runs on this machine, and a hosted profile "+
			"runs commands only in its sandbox. Run the line in one of the profile's sessions.")
	}
	line := &linesv1.Line{Time: timestamppb.Now(), Command: request.GetLine(), Folder: folder}
	if folder == "" || !fsx.IsDir(folder) {
		line.Error = "The session directory does not exist on this machine, so the command did not run."
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	// A typed command passes the same floor rules, deny rules and dangerous-command prompt as the terminal tool's commands.
	verdict := s.approvals.Command(ctx, approvals.Context{Session: request.GetSessionId(), Config: settings, Source: session.GetSource(),
		Viewer: true}, request.GetLine(), folder, false)
	if verdict.Refusal != nil {
		line.Code, line.Error = 126, strs.Full(cmp.Or(verdict.Refusal.Summary, verdict.Refusal.Message))
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	env := s.terminal.PersonEnv(cfg, map[string]string{"TERM": "dumb", "NO_COLOR": "1", "PAGER": "cat", "GIT_PAGER": "cat"})
	cmd := shellCommand(lineShell(settings, request.GetShell()), request.GetLine(), env)
	cmd.Dir = folder
	cmd.Env = proc.Environ(env)
	terminal.NewSession(cmd)
	p, err := terminal.Start(cmd, nil)
	if err != nil {
		line.Code, line.Error = 127, "Failed to start shell; command did not run: "+strs.Sentence(err.Error())
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	p.Own(s.terminal.Supervisor)
	defer p.Release()
	terminal.RegisterChild(cfg, p.Pid(), "a line the user typed in a session")
	var output strings.Builder
	var sent error
	// Redact output using the command context so secret values in env dumps or printed files are masked.
	shown := &window{scrub: func(text string) string { return terminal.Redact(cfg, text, request.GetLine(), false) },
		send: func(text string) {
			output.WriteString(text)
			if sent == nil {
				sent = stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Output{Output: text}})
			}
		}}
	read := make(chan struct{})
	go func() {
		defer close(read)
		pieces(p.Output(), shown.add)
		shown.settle(true)
	}()
	limit := time.NewTimer(lineLimit)
	defer limit.Stop()
	timedOut := false
	select {
	case <-ctx.Done():
		line.Stopped = true
		p.ForceKill()
	case <-limit.C:
		timedOut = true
		p.ForceKill()
	case <-p.Done():
	}
	code, _ := p.Wait(0)
	select {
	case <-read:
	case <-time.After(drain):
		p.Output().Close()
		<-read
	}
	line.Code = int32(code)
	// A stopped command reports the shell's interrupted status, whatever the killed process returned.
	if line.Stopped {
		line.Code = 130
	}
	if timedOut {
		line.Code, line.Error = 124, "The command ran longer than "+strs.Span(lineLimit)+" and was stopped."
	}
	line.Output, line.Cut = tail(output.String())
	if id := request.GetSessionId(); id != "" {
		// Persist output even if the user cancelled the command.
		if err := s.keep(context.WithoutCancel(ctx), cfg, id, line); err != nil {
			line.Error = "The command ran, but saving it to the session failed: " + strs.Sentence(err.Error())
		}
	}
	if sent != nil || ctx.Err() != nil {
		return sent
	}
	return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
}

// elsewhere reports whether the commands of session run somewhere other than this machine's own shell: on a backend a client bound
// the session to, or on a configured backend that is a container or another machine. A backend that cannot be resolved counts too, so a
// typed line never falls back to this machine; Acquire then says why the session's environment cannot start.
func (s *service) elsewhere(ctx context.Context, settings *config.Config, session string) bool {
	if _, _, bound := s.terminal.Binding(ctx, settings, session); bound {
		return true
	}
	backend, err := s.terminal.Configured(settings)
	return err != nil || backend.Container || backend.Remote
}

// thereKept caps the output a line run in a session's command environment hands back, keeping its head and tail.
const thereKept = 256 << 10

// runThere runs a typed line of session in the environment the session's commands run in, as the person who typed it expects: it starts
// where those commands start, passes the same approvals as a line on this machine, and sends and keeps the redacted output once the
// command ends. Nothing reaches the transcript.
func (s *service) runThere(ctx context.Context, stream linesv1connect.LineServiceRunServerStream, cfg, settings *config.Config,
	session *sessionsv1.Session, request *linesv1.RunRequest, folder string) error {
	id := session.GetId()
	line := &linesv1.Line{Time: timestamppb.Now(), Command: request.GetLine(), Folder: folder}
	// A session whose profile moved its commands to another backend leaves the old environment and its folder behind first.
	s.terminal.Switched(ctx, settings, id)
	lease, err := s.terminal.Acquire(ctx, settings, id, folder)
	if err != nil {
		line.Code, line.Error = 127, "The session's command environment could not start, so the command did not run: "+strs.Sentence(err.Error())
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	defer lease.Release()
	line.Folder = lease.Folder("")
	// Read carried shell state from earlier commands in this environment so approval rules evaluate the full context.
	carried, err := terminal.Carried(ctx, lease.Env, "")
	if err != nil {
		line.Code, line.Error = 126, "The command did not run because "+err.Error()+". Try again, or start a new session if this keeps happening."
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	verdict := s.approvals.Command(ctx, approvals.Context{Session: id, Config: settings, Source: session.GetSource(), Viewer: true,
		Carried: shell.ReadCarried(carried)}, request.GetLine(), line.Folder, lease.Backend.Isolated)
	// Re-read shell state right before execution and re-run floor rules if it changed while waiting for approval.
	if verdict.Refusal == nil {
		now, err := terminal.Carried(ctx, lease.Env, "")
		switch {
		case err != nil:
			line.Code, line.Error = 126, "The command did not run because "+err.Error()+". Try again, or start a new session if this keeps happening."
			return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
		case now != carried:
			verdict = s.approvals.Preconfirmed(ctx, approvals.Context{Config: settings, Carried: shell.ReadCarried(now)}, request.GetLine(),
				line.Folder, lease.Backend.Isolated)
		}
	}
	if verdict.Refusal != nil {
		line.Code, line.Error = 126, strs.Full(cmp.Or(verdict.Refusal.Summary, verdict.Refusal.Message))
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	vars := tools.SessionVars(&tools.Call{SessionID: id, Env: &tools.Env{Config: settings}})
	result, err := lease.Env.Execute(ctx, request.GetLine(), terminal.Exec{Cwd: line.Folder, Timeout: lineLimit, Limit: thereKept, Env: vars,
		Profile: cfg.Profile()})
	switch {
	case ctx.Err() != nil:
		// A stopped command reports the shell's interrupted status, whatever the environment returned.
		line.Stopped, line.Code = true, 130
	case err != nil:
		line.Code, line.Error = 127, "The command could not run in the session's command environment: "+strs.Sentence(err.Error())
	case result.TimedOut:
		line.Code, line.Error = 124, "The command ran longer than "+strs.Span(lineLimit)+" and was stopped."
	default:
		line.Code = int32(result.Code)
	}
	text := ""
	if result != nil {
		// Redact with the command as context, so secret values an env dump or a printed file shows are masked.
		text = terminal.Redact(cfg, result.Output, request.GetLine(), false)
	}
	line.Output, line.Cut = tail(text)
	var sent error
	if text != "" && ctx.Err() == nil {
		sent = stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Output{Output: text}})
	}
	// Output is kept even when the person stopped the command.
	if err := s.keep(context.WithoutCancel(ctx), cfg, id, line); err != nil {
		line.Error = "The command ran, but saving it to the session failed: " + strs.Sentence(err.Error())
	}
	if sent != nil || ctx.Err() != nil {
		return sent
	}
	return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
}

// lineShell returns the shell a typed line runs in: the one asked names, else the one settings chose for typed lines, else "" for
// this computer's login shell.
func lineShell(settings *config.Config, asked string) string {
	return cmp.Or(strings.TrimSpace(asked), strings.TrimSpace(settings.GetString(terminalconfig.LineShell)))
}

// shellCommand builds the command that runs line in shell, a path or a name on this computer, falling back to SHELL and then sh on
// Unix, or to ComSpec and then cmd on Windows. Each shell gets the arguments of its kind (proc.ShellArgs), so a chosen PowerShell or Git
// bash runs the line as well as cmd does.
func shellCommand(shell, line string, env map[string]string) *exec.Cmd {
	key, _ := terminal.PathKey(env)
	candidates := []string{shell, valueOf(env, "SHELL"), proc.Shell()}
	fallback := "sh"
	if runtime.GOOS == "windows" {
		candidates, fallback = []string{shell, valueOf(env, "ComSpec")}, "cmd"
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if path := packages.Which(candidate, env[key]); path != "" {
			return exec.Command(path, proc.ShellArgs(path, line)...)
		}
	}
	path := packages.Lookup(fallback, env)
	return exec.Command(path, proc.ShellArgs(path, line)...)
}

// valueOf returns the variable name of env, matched without case on Windows, where variable names are not case sensitive.
func valueOf(env map[string]string, name string) string {
	if value, ok := env[name]; ok || runtime.GOOS != "windows" {
		return value
	}
	for key, value := range env {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

// pieces reads process output and invokes each per completed line, or after flush elapses for partial lines.
func pieces(out *os.File, each func(piece string)) {
	reader := bufio.NewReaderSize(out, 64<<10)
	var pending strings.Builder
	for {
		out.SetReadDeadline(time.Now().Add(flush))
		chunk, err := reader.ReadString('\n')
		pending.WriteString(chunk)
		if strings.HasSuffix(chunk, "\n") || (errors.Is(err, os.ErrDeadlineExceeded) && pending.Len() > 0) {
			each(strings.ToValidUTF8(strings.ReplaceAll(pending.String(), "\r\n", "\n"), "�"))
			pending.Reset()
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			if pending.Len() > 0 {
				each(strings.ToValidUTF8(pending.String(), "�"))
			}
			return
		}
	}
}

// window buffers arriving output and emits scrubbed chunks once redact.Settled confirms
// subsequent reads cannot alter secret boundaries (split tokens, password labels, or private keys).
type window struct {
	scrub func(text string) string
	send  func(text string)
	// Redacted output already sent (from a line start) followed by buffered raw output.
	text string
	// Byte offset in text where the already-sent prefix ends.
	sent int
}

// add appends an output chunk and flushes settled bytes, forcing a flush above heldMost.
func (w *window) add(piece string) {
	w.text += piece
	w.settle(len(w.text)-w.sent > heldMost)
}

// settle flushes settled bytes, or all remaining bytes when done is true.
func (w *window) settle(done bool) {
	if w.sent == len(w.text) {
		return
	}
	before := w.text[:w.sent]
	text, end := redact.Settled(w.text, before, done, w.scrub)
	// Final redaction may alter a previously sent prefix; resend from the first differing rune.
	from := w.sent
	if !strings.HasPrefix(text, before) {
		from = parted(text, before)
	}
	if end > from {
		w.send(text[from:end])
	}
	w.text, w.sent = text, end
	// Trim older sent output at a line boundary to keep per-chunk processing bounded.
	if w.sent > 2*sentKept {
		cut := w.sent - sentKept
		if line := strings.IndexByte(w.text[cut:w.sent], '\n'); line >= 0 {
			cut += line + 1
		}
		for cut < w.sent && !utf8.RuneStart(w.text[cut]) {
			cut++
		}
		w.text, w.sent = w.text[cut:], w.sent-cut
	}
}

// parted returns the common prefix byte length of a and b, aligned to a UTF-8 rune boundary.
func parted(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	for n > 0 && n < len(a) && !utf8.RuneStart(a[n]) {
		n--
	}
	return n
}

// tail returns the retained trailing portion of output and whether earlier characters were truncated.
func tail(output string) (string, bool) {
	kept := strs.Tail(output, longest)
	return kept, len(kept) < len(output)
}

// outputs returns the profile's shell-output directory.
func outputs(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "shell-output")
}

// file returns the session's shell output path, or false if the session ID would escape the shell-output directory.
func file(cfg *config.Config, session string) (string, bool) {
	name, ok := outputFile.For(session)
	return filepath.Join(outputs(cfg), name), ok
}

// leaves registers per-session shell output files for cleanup during session deletion or pruning while preserving them on archive.
type leaves struct{}

// Stores returns nil because this plugin does not manage session stores.
func (leaves) Stores() map[string]sessions.Store { return nil }

// Leaves returns the shell output artifact layout for cfg's profile.
func (leaves) Leaves(cfg *config.Config) []sessions.Artifacts {
	return []sessions.Artifacts{{Dir: outputs(cfg), Files: []sessions.Filename{outputFile}}}
}

// keep appends the command record to the session's current profile shell output file,
// rejecting invalid session IDs or deleted sessions.
func (s *service) keep(ctx context.Context, cfg *config.Config, session string, line *linesv1.Line) error {
	if _, ok := file(cfg, session); !ok {
		return errors.New("Session ID resolves outside the shell-output directory.")
	}
	data, err := json.Marshal(entryOf(line))
	if err != nil {
		return err
	}
	// Synchronize with profile moves so the record lands in the session's current profile.
	defer s.sessions.Writing()()
	switch current, err := s.sessions.Profile(ctx, cfg, session); {
	case errors.Is(err, sessions.ErrNotFound):
		return errors.New("The session was deleted while the command ran.")
	case err == nil:
		cfg = current
	}
	path, _ := file(cfg, session)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// A record a process died partway through writing is closed off first, so this one is listed on its own.
	f, err := fsx.OpenRecords(path, 0o600, '\n')
	if err != nil {
		return err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// entry is a single JSONL record in a shell output file.
type entry struct {
	At      time.Time `json:"at"`
	Command string    `json:"command"`
	Output  string    `json:"output"`
	Cut     bool      `json:"cut,omitempty"`
	Code    int32     `json:"code"`
	Stopped bool      `json:"stopped,omitempty"`
	Folder  string    `json:"folder,omitempty"`
}

func entryOf(line *linesv1.Line) entry {
	return entry{At: line.GetTime().AsTime(), Command: line.GetCommand(), Output: line.GetOutput(), Cut: line.GetCut(), Code: line.GetCode(),
		Stopped: line.GetStopped(), Folder: line.GetFolder()}
}

func (s *service) List(ctx context.Context, request *linesv1.ListRequest) (*linesv1.ListResponse, error) {
	cfg, _, _, err := s.chat(ctx, &linesv1.RunRequest{SessionId: request.GetSessionId(), Profile: request.GetProfile()})
	if err != nil {
		return nil, err
	}
	response := &linesv1.ListResponse{}
	path, ok := file(cfg, request.GetSessionId())
	if !ok {
		return response, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return response, nil
	}
	if err != nil {
		return nil, err
	}
	for _, raw := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var k entry
		if json.Unmarshal([]byte(raw), &k) != nil {
			continue
		}
		response.Lines = append(response.Lines, &linesv1.Line{Time: timestamppb.New(k.At), Command: k.Command, Output: k.Output, Cut: k.Cut,
			Code: k.Code, Stopped: k.Stopped, Folder: k.Folder})
	}
	return response, nil
}
