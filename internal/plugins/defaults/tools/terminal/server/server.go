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

// longest is the character limit for the end of a line's output that the session keeps in its shell output file, which every session
// window reads back whole. A longer output is marked Cut, and the window says in one plain line that icebath kept only its end
const longest = 8000

// drain is how long the server keeps reading the pipe after a line ends, for output still in it, before it stops waiting for a process
// that the line left running
const drain = time.Second

// flush is how long a piece of output without a line break waits before the window receives it, for example a prompt
const flush = 200 * time.Millisecond

// heldMost is how much raw output the window holds back while it may still become part of a secret, past which all it holds is masked
// and sent at once. sentKept is how much of the output already sent stays before what is held, from a line start, so the masking of what
// follows reads the line it is on
const (
	heldMost = 64 << 10
	sentKept = 4 << 10
)

// outputFile is the shell output file name that each session keeps in the shell-output folder
var outputFile = sessions.Filename{After: ".jsonl"}

// service runs the lines that a user types after ! in a window. Each line runs in the user's shell, in the session folder on the
// machine that runs the server. The window receives the output while it arrives, masked the way the profile masks the output of a
// command, and the session keeps each line and its output, as the window received it, in its shell output file for the transcript. The
// model never reads them.
type service struct {
	config   *config.Config
	sessions *sessions.Registry
	terminal *terminal.Terminal
	// mu serializes the writes to the shell output files
	mu sync.Mutex
}

func Register(registry *server.Registry, cfg *config.Config, stores *sessions.Registry, host *terminal.Terminal) {
	registry.Register(&service{config: cfg, sessions: stores, terminal: host})
	stores.Register(leaves{})
}

func (s *service) Mount(services *connect.Server) {
	linesv1connect.RegisterLineServiceHandler(services, s)
}

// chat returns the window's settings and folder: the requested profile, otherwise the terminal's profile, and the session's folder
// when the request gives a session, which must belong to that profile, otherwise the requested folder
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
			return nil, "", connect.NewError(connect.CodeNotFound, "There is no session "+id+" of "+cfg.Profile()+". Your sessions are in /sessions.")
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
		line.Error = "This session's folder is not on this computer, so the line was not run."
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	// The profile environment for its commands carries the session profile, so an icebath that the line starts works on that profile
	env := s.terminal.PersonEnv(cfg, map[string]string{"TERM": "dumb", "NO_COLOR": "1", "PAGER": "cat", "GIT_PAGER": "cat"})
	cmd := shellCommand(request.GetShell(), request.GetLine(), env)
	cmd.Dir = folder
	cmd.Env = proc.Environ(env)
	terminal.NewSession(cmd)
	p, err := terminal.Start(cmd, nil)
	if err != nil {
		line.Error = "Your shell did not start, so the line was not run. The error was: " + strs.Sentence(err.Error())
		return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
	}
	p.Own(s.terminal.Supervisor)
	defer p.Release()
	terminal.RegisterChild(cfg, p.Pid(), "a line the user ran in a window")
	var output strings.Builder
	var sent error
	// The output is masked as the output of the line's command: the values of secret assignments too when the line dumps the
	// environment or prints a file that holds secrets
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
		// A line that the user stopped still keeps its output
		if err := s.keep(context.WithoutCancel(ctx), cfg, id, line); err != nil {
			line.Error = "The line ran, but it was not kept with the session. The error was: " + strs.Sentence(err.Error())
		}
	}
	if sent != nil || ctx.Err() != nil {
		return sent
	}
	return stream.Send(&linesv1.RunEvent{Kind: &linesv1.RunEvent_Done{Done: line}})
}

// wait returns a channel that closes once the process ends
func wait(p *terminal.HostProc) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		p.Wait(0)
		close(done)
	}()
	return done
}

// shellCommand returns the command that runs the line in the user's shell: the given shell when the search path in the profile
// environment has it, otherwise the shell that the environment sets in SHELL, otherwise sh. On Windows the line runs in cmd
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

// pieces reads the process output and calls each with every line, and with a piece that has no line break once that piece waited for
// flush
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

// window takes the output of a line as it arrives and sends it on masked by scrub, but only as far as nothing after it can still make it
// part of a secret (redact.Settled): a key that two reads split never shows its head, a label such as password: waits for its value, and
// a private key printed line by line is held to its END line and masked whole. What it sent it can't take back
type window struct {
	scrub func(text string) string
	send  func(text string)
	// The masked output already sent, from a line start, then the raw output held back
	text string
	// Where the part of text already sent ends
	sent int
}

// add takes the next piece of output and sends what of it is settled, all it holds once that is more than heldMost
func (w *window) add(piece string) {
	w.text += piece
	w.settle(len(w.text)-w.sent > heldMost)
}

// settle sends what of the output is settled, and all of it when done
func (w *window) settle(done bool) {
	if w.sent == len(w.text) {
		return
	}
	before := w.text[:w.sent]
	text, end := redact.Settled(w.text, before, done, w.scrub)
	// Masking the rest of a line once the output ends may mask its part already sent another way, which the window can't take back: the
	// window then gets the masked line from where the two differ, so nothing of it is lost
	from := w.sent
	if !strings.HasPrefix(text, before) {
		from = parted(text, before)
	}
	if end > from {
		w.send(text[from:end])
	}
	w.text, w.sent = text, end
	// What was sent long ago is let go, from a line start where there is one, so the work for each piece stays small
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

// parted returns how many bytes the two texts start with alike, back to the start of a character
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

// tail returns the end of the output that the session keeps, and whether more output came before it
func tail(output string) (string, bool) {
	kept := strs.Tail(output, longest)
	return kept, len(kept) < len(output)
}

// outputs returns the profile folder for the shell output files, one file for each session
func outputs(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "shell-output")
}

// file returns the shell output file for the session, and false when the session id would put the file outside the shell-output folder
func file(cfg *config.Config, session string) (string, bool) {
	name, ok := outputFile.For(session)
	return filepath.Join(outputs(cfg), name), ok
}

// leaves declares the shell output file that each session keeps, so the file goes when a delete or a prune removes the session. An
// archive keeps the file
type leaves struct{}

// Stores returns an empty map, because the plugin does not keep sessions.
func (leaves) Stores() map[string]sessions.Store { return nil }

// Leaves returns the layout for the shell output files in the profile that cfg sets.
func (leaves) Leaves(cfg *config.Config) []sessions.Artifacts {
	return []sessions.Artifacts{{Dir: outputs(cfg), Files: []sessions.Filename{outputFile}}}
}

// keep appends the line to the shell output file for the session, on the profile that has the session when the line ends. The settings
// that the line started with stand in when the store can't be read. A session id that would put the file outside the shell-output folder
// is refused, and so is a session that the store does not have any more, and nothing is written
func (s *service) keep(ctx context.Context, cfg *config.Config, session string, line *linesv1.Line) error {
	if _, ok := file(cfg, session); !ok {
		return errors.New("This session id would put its shell output file outside the shell-output folder.")
	}
	data, err := json.Marshal(entryOf(line))
	if err != nil {
		return err
	}
	// A move to another profile waits for the write, and the line goes to the profile that has the session now
	defer s.sessions.Writing()()
	switch current, err := s.sessions.Profile(ctx, cfg, session); {
	case errors.Is(err, sessions.ErrNotFound):
		return errors.New("The session was deleted while the line ran.")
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

// entry is one JSON line in a shell output file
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
