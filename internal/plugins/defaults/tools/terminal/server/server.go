package server

import (
	"bufio"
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	linesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lines/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lines/v1/linesv1connect"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// longest caps the trailing character count kept per line in the session shell output file.
// Longer output sets Cut so the UI notes that only the tail was kept.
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

// outputFile defines the per-session filename extension in the shell-output directory.
var outputFile = sessions.Filename{After: ".jsonl"}

// service executes user shell commands entered after ! in the UI.
// Commands run in the session directory on the server host, stream redacted output to the client,
// and persist to the session shell-output file for transcript display without exposing them to the model.
type service struct {
	config   *config.Config
	sessions *sessions.Registry
	terminal *terminal.Terminal
	// mu serializes writes to shell output files.
	mu sync.Mutex
}

func Register(registry *server.Registry, cfg *config.Config, stores *sessions.Registry, host *terminal.Terminal) {
	registry.Register(&service{config: cfg, sessions: stores, terminal: host})
	stores.Register(leaves{})
}

func (s *service) Mount(services *connect.Server) {
	linesv1connect.RegisterLineServiceHandler(services, s)
}

// chat resolves the profile config and working directory for a run request,
// validating that any provided session ID belongs to that profile.
func (s *service) chat(ctx context.Context, request *linesv1.RunRequest) (*config.Config, string, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, "", err
	}
	folder := request.GetFolder()
	if id := request.GetSessionId(); id != "" {
		store, err := s.sessions.Of(cfg)
		if err != nil {
			return nil, "", err
		}
		session, err := store.Get(ctx, id)
		switch {
		case err != nil && !errors.Is(err, sessions.ErrNotFound):
			return nil, "", err
		case err != nil || session.GetProfile() != cfg.Profile():
			return nil, "", connect.NewError(connect.CodeNotFound, "Session "+id+" does not exist in profile "+cfg.Profile()+". Your sessions are in /sessions.")
		}
		if session.GetDirectory() != "" {
			folder = session.GetDirectory()
		}
	}
	return cfg, folder, nil
}

func (s *service) Run(ctx context.Context, request *linesv1.RunRequest, stream linesv1connect.LineServiceRunServerStream) error {
	cfg, folder, err := s.chat(ctx, request)
	if err != nil {
		return err
	}
	line := &linesv1.Line{Time: timestamppb.Now(), Command: request.GetLine(), Folder: folder}
	if folder == "" || !fsx.IsDir(folder) {
		line.Error = "The session directory does not exist on this machine, so the command did not run."
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	// Propagate the session profile so nested icebath invocations target the same profile.
	env := s.terminal.PersonEnv(cfg, map[string]string{"TERM": "dumb", "NO_COLOR": "1", "PAGER": "cat", "GIT_PAGER": "cat"})
	cmd := shellCommand(request.GetShell(), request.GetLine(), env)
	cmd.Dir = folder
	cmd.Env = proc.Environ(env)
	terminal.NewSession(cmd)
	p, err := terminal.Start(cmd, nil)
	if err != nil {
		line.Error = "Failed to start shell; command did not run: " + strs.Sentence(err.Error())
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	p.Own(s.terminal.Supervisor)
	defer p.Release()
	terminal.RegisterChild(cfg, p.Pid(), "a line the user ran in a window")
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
	select {
	case <-ctx.Done():
		line.Stopped = true
		p.ForceKill()
	case <-wait(p):
	}
	code, _ := p.Wait(0)
	select {
	case <-read:
	case <-time.After(drain):
		p.Output().Close()
		<-read
	}
	line.Code = int32(code)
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

// wait returns a channel that closes when the process exits.
func wait(p *terminal.HostProc) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		p.Wait(0)
		close(done)
	}()
	return done
}

// shellCommand builds the exec.Cmd for the requested shell, falling back to SHELL or sh on Unix, or cmd on Windows.
func shellCommand(shell, line string, env map[string]string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command(packages.Lookup("cmd", env), "/C", line)
	}
	key, _ := terminal.PathKey(env)
	for _, candidate := range []string{shell, env["SHELL"], proc.Shell()} {
		if candidate == "" {
			continue
		}
		if path := packages.Which(candidate, env[key]); path != "" {
			return exec.Command(path, "-c", line)
		}
	}
	return exec.Command(packages.Lookup("sh", env), "-c", line)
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
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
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
	cfg, _, err := s.chat(ctx, &linesv1.RunRequest{SessionId: request.GetSessionId(), Profile: request.GetProfile()})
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
