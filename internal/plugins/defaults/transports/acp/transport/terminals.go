package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default and maximum output retention limits for client-managed ACP terminals.
const (
	defaultTerminalOutputLimit = 256 << 10
	terminalCloseWait          = 5 * time.Second
)

// envNamePattern validates POSIX environment variable identifiers supplied by terminal/create, compiled on first use.
var envNamePattern = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)

// acpTerminal tracks one client-managed terminal started by an ACP agent via terminal/create.
type acpTerminal struct {
	id     string
	jobID  string
	lease  *terminal.Lease
	limit  int
	cancel context.CancelFunc
	done   chan struct{}

	releaseOnce sync.Once
	mu          sync.Mutex
	output      []byte
	truncated   bool
	exit        *acp.TerminalExitStatus
}

// follow streams output and completion state from the terminal job into t until the job exits or ctx ends.
func (t *acpTerminal) follow(ctx context.Context, jobs *terminal.Jobs, cfg *config.Config) {
	defer close(t.done)
	err := jobs.Follow(ctx, cfg, t.jobID, 0, func(ev terminal.Streamed) error {
		t.mu.Lock()
		defer t.mu.Unlock()
		if ev.Truncated {
			t.truncated = true
		}
		if ev.Output != "" {
			t.appendLocked(ev.Output)
		}
		if ev.Closed != nil {
			t.exit = exitStatusOf(ev.Closed)
		}
		return nil
	})
	t.mu.Lock()
	if t.exit == nil && err == nil {
		t.exit = &acp.TerminalExitStatus{}
	}
	t.mu.Unlock()
}

// appendLocked appends chunk to t.output and trims from the front on a UTF-8 character boundary if t.limit is exceeded.
func (t *acpTerminal) appendLocked(chunk string) {
	t.output = append(t.output, chunk...)
	if t.limit <= 0 || len(t.output) <= t.limit {
		return
	}
	t.truncated = true
	drop := len(t.output) - t.limit
	for drop < len(t.output) && !utf8.RuneStart(t.output[drop]) {
		drop++
	}
	t.output = append([]byte(nil), t.output[drop:]...)
}

// exited reports whether the job has already produced an exit status.
func (t *acpTerminal) exited() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exit != nil
}

// snapshot returns the current buffered output, truncation flag, and cloned exit status.
func (t *acpTerminal) snapshot() acp.TerminalOutputResponse {
	t.mu.Lock()
	defer t.mu.Unlock()
	return acp.TerminalOutputResponse{
		Output:     string(t.output),
		Truncated:  t.truncated,
		ExitStatus: cloneExitStatus(t.exit),
	}
}

// releaseLease releases the underlying terminal lease at most once.
func (t *acpTerminal) releaseLease() {
	t.releaseOnce.Do(func() {
		if t.lease != nil {
			t.lease.Release()
		}
	})
}

// cloneExitStatus returns a copy of status so callers cannot alias internal pointers.
func cloneExitStatus(status *acp.TerminalExitStatus) *acp.TerminalExitStatus {
	if status == nil {
		return nil
	}
	out := &acp.TerminalExitStatus{}
	if status.ExitCode != nil {
		code := *status.ExitCode
		out.ExitCode = &code
	}
	if status.Signal != nil {
		sig := *status.Signal
		out.Signal = &sig
	}
	return out
}

// exitStatusOf converts a finished terminal job view into an ACP TerminalExitStatus.
func exitStatusOf(view *terminal.View) *acp.TerminalExitStatus {
	if view == nil {
		return &acp.TerminalExitStatus{}
	}
	if view.Code != nil {
		code := *view.Code
		if code < 0 {
			sig := signalName(-code)
			return &acp.TerminalExitStatus{Signal: &sig}
		}
		return &acp.TerminalExitStatus{ExitCode: &code}
	}
	if view.Reason == "killed" {
		sig := "SIGTERM"
		return &acp.TerminalExitStatus{Signal: &sig}
	}
	return &acp.TerminalExitStatus{}
}

// signalName returns the standard POSIX signal name for a positive signal number.
func signalName(sig int) string {
	switch sig {
	case 1:
		return "SIGHUP"
	case 2:
		return "SIGINT"
	case 3:
		return "SIGQUIT"
	case 6:
		return "SIGABRT"
	case 9:
		return "SIGKILL"
	case 11:
		return "SIGSEGV"
	case 13:
		return "SIGPIPE"
	case 14:
		return "SIGALRM"
	case 15:
		return "SIGTERM"
	}
	return fmt.Sprintf("SIG%d", sig)
}

// blockedEnvName reports whether name targets an internal icebath environment variable.
func blockedEnvName(name string) bool {
	upper := strings.ToUpper(name)
	return strings.HasPrefix(upper, "ICEBATH_") || strings.HasPrefix(upper, "_ICEBATH_")
}

// terminalCommand formats the executable command and optional arguments into a shell command string,
// and builds a checked version that includes any per-command environment assignments for approval scanning.
func terminalCommand(command string, args []string, env []acp.Named) (shellCmd, checkedCmd string, vars map[string]string, err error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", "", nil, acp.InvalidParams("Terminal command must not be empty.")
	}
	if len(args) > 0 {
		shellCmd = strs.Quote(append([]string{command}, args...)...)
	} else {
		shellCmd = command
	}
	checkedCmd = shellCmd
	if len(env) > 0 {
		vars = make(map[string]string, len(env))
		assignments := make([]string, 0, len(env))
		names := envNamePattern()
		for _, entry := range env {
			if !names.MatchString(entry.Name) {
				return "", "", nil, acp.InvalidParams("Invalid environment variable name: " + entry.Name + ".")
			}
			if blockedEnvName(entry.Name) {
				return "", "", nil, acp.InvalidParams("Setting internal environment variable " + entry.Name + " is not allowed.")
			}
			vars[entry.Name] = entry.Value
			assignments = append(assignments, entry.Name+"="+strs.Quote(entry.Value))
		}
		checkedCmd = strings.Join(assignments, " ") + " " + shellCmd
	}
	return shellCmd, checkedCmd, vars, nil
}

// resolveTerminalCwd roots requested cwd inside s.l.dir and verifies the directory exists for local execution.
func (s *session) resolveTerminalCwd(requested string, local bool) (string, error) {
	target := strings.TrimSpace(requested)
	switch {
	case target == "":
		target = s.l.dir
	case !filepath.IsAbs(target):
		target = filepath.Join(s.l.dir, target)
	}
	resolved, err := within(target, s.l.dir)
	if err != nil {
		return "", err
	}
	if local {
		info, statErr := os.Stat(resolved)
		if statErr != nil || !info.IsDir() {
			return "", acp.InvalidParams("Working directory " + resolved + " does not exist or is not a directory.")
		}
	}
	return resolved, nil
}

// scriptReader reads referenced script files for pre-execution lifecycle checks.
func scriptReader(ctx context.Context, lease *terminal.Lease, cwd string, local bool) func(path string) (string, bool) {
	return func(path string) (string, bool) {
		if local {
			if text, ok, read := approvals.ReadHostScript(cwd, path); read {
				return text, ok
			}
		}
		text, ok := "", false
		if reader, bare := lease.Env.(interface {
			Head(ctx context.Context, path, cwd string, limit int) (string, bool)
		}); bare {
			text, ok = reader.Head(ctx, path, cwd, approvals.ScriptBytes+1)
		} else {
			res, err := lease.Env.Execute(ctx, fmt.Sprintf("head -c %d < %s", approvals.ScriptBytes+1, strs.Quote(path)),
				terminal.Exec{Cwd: cwd})
			if err == nil && res != nil && res.Code == 0 {
				text, ok = res.Output, true
			}
		}
		if !ok || strings.Contains(text, "\x00") {
			return "", false
		}
		return text, true
	}
}

// lockScriptReader reads script files for locked-skill checks, mapping sandbox mounts back to host files when exposed.
func lockScriptReader(ctx context.Context, lease *terminal.Lease, box *terminal.Exposure, cwd string,
	local bool) func(path string) (string, bool) {
	sandbox := scriptReader(ctx, lease, cwd, false)
	return func(path string) (string, bool) {
		if local {
			text, ok, _ := approvals.ReadHostScript(cwd, path)
			return text, ok
		}
		if box != nil {
			if host := box.Host(box.Resolved(path)); host != "" {
				text, ok, _ := approvals.ReadHostScript("", host)
				return text, ok
			}
		}
		return sandbox(path)
	}
}

// guardTerminalCommand runs the same pre-execution lifecycle, self-repo, locked-skill, and approval checks used by
// icebath's built-in terminal tool.
func (s *session) guardTerminalCommand(ctx context.Context, lease *terminal.Lease, checkedCmd, runCwd string) error {
	local := !lease.Backend.Remote && !lease.Backend.Container
	if _, hosted := terminal.Hosted(s.cfg); !hosted && s.r.approvals != nil {
		if refusal := s.r.approvals.LifecycleIn(s.cfg, checkedCmd, runCwd, local, scriptReader(ctx, lease, runCwd, local), nil); refusal != "" {
			return acp.InvalidParams(refusal)
		}
	}
	exposed := local || !lease.Backend.Isolated || lease.Backend.Exposed != nil && lease.Backend.Exposed(s.cfg)
	if exposed {
		var box *terminal.Exposure
		if !local {
			box = lease.Exposure()
		}
		if refusal := detect.SelfRepoIn(s.cfg, s.r.terminal, box, s.approvalSessionID(), checkedCmd, runCwd, nil); refusal != "" {
			return acp.InvalidParams(refusal)
		}
		if s.r.skills != nil {
			scope := s.r.skills.Scope(s.cfg, s.l.dir)
			if refusal := approvals.SkillLockIn(scope, box, checkedCmd, runCwd, nil,
				lockScriptReader(ctx, lease, box, runCwd, local)); refusal != "" {
				return acp.InvalidParams("Blocked: " + refusal)
			}
		}
	}
	if lease.Backend.Bound {
		if s.r.approvals != nil {
			floor := s.r.approvals.Preconfirmed(ctx, approvals.Context{Config: s.cfg}, checkedCmd, runCwd, true)
			if floor.Refusal != nil {
				return acp.InvalidParams(floor.Refusal.Message)
			}
		}
		return nil
	}
	isolated := lease.Backend.Isolated
	var refusal error
	switch {
	case !isolated && s.host != nil && s.host.Command != nil:
		_, refusal = s.host.Command(ctx, checkedCmd, runCwd)
	case s.r.approvals != nil:
		verdict := s.r.approvals.Command(ctx, s.approvalContext(), checkedCmd, runCwd, isolated)
		if verdict.Refusal != nil {
			refusal = verdict.Refusal
		}
	default:
		return acp.InvalidParams("Command not run: no approval system can check it in this session.")
	}
	if refusal != nil {
		if ctx.Err() != nil {
			return &acp.Error{Code: acp.CodeRequestCancelled, Message: "The terminal command was cancelled before it started."}
		}
		return acp.InvalidParams(refusal.Error())
	}
	return nil
}

// terminalCreate handles ACP terminal/create requests on the harness terminal facility.
func (s *session) terminalCreate(ctx context.Context, params json.RawMessage) (any, error) {
	var request acp.CreateTerminalRequest
	if err := json.Unmarshal(params, &request); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	limit := defaultTerminalOutputLimit
	if request.OutputByteLimit != nil {
		if *request.OutputByteLimit <= 0 {
			return nil, acp.InvalidParams("outputByteLimit must be positive.")
		}
		limit = min(*request.OutputByteLimit, fileLimit)
	}
	shellCmd, checkedCmd, vars, err := terminalCommand(request.Command, request.Args, request.Env)
	if err != nil {
		return nil, err
	}
	lease, err := s.r.terminal.Acquire(ctx, s.cfg, s.approvalSessionID(), s.l.dir)
	if err != nil {
		return nil, acp.InternalError(err.Error())
	}
	local := !lease.Backend.Remote && !lease.Backend.Container
	hostCwd, err := s.resolveTerminalCwd(request.Cwd, local)
	if err != nil {
		lease.Release()
		return nil, err
	}
	runCwd := lease.Folder(hostCwd)
	if err := s.guardTerminalCommand(ctx, lease, checkedCmd, runCwd); err != nil {
		lease.Release()
		return nil, err
	}
	job, err := s.r.terminal.Jobs.Spawn(ctx, terminal.Launch{
		Config:  s.cfg,
		Session: s.approvalSessionID(),
		Command: shellCmd,
		Cwd:     runCwd,
		Env:     lease.Env,
		Vars:    vars,
	})
	if err != nil {
		lease.Release()
		return nil, acp.InternalError(err.Error())
	}
	followCtx, followCancel := context.WithCancel(context.Background())
	term := &acpTerminal{
		id:     "term_" + strs.Random(8),
		jobID:  job.ID,
		lease:  lease,
		limit:  limit,
		cancel: followCancel,
		done:   make(chan struct{}),
	}
	s.termsMu.Lock()
	if s.terms == nil {
		s.terms = map[string]*acpTerminal{}
	}
	s.terms[term.id] = term
	s.termsMu.Unlock()
	go term.follow(followCtx, s.r.terminal.Jobs, s.cfg)
	return acp.CreateTerminalResponse{TerminalID: term.id}, nil
}

// lookupTerminal returns the active acpTerminal for terminalID or an ACP resource-not-found error.
func (s *session) lookupTerminal(terminalID string) (*acpTerminal, error) {
	id := strings.TrimSpace(terminalID)
	if id == "" {
		return nil, acp.InvalidParams("terminalId is required.")
	}
	s.termsMu.Lock()
	term := s.terms[id]
	s.termsMu.Unlock()
	if term == nil {
		return nil, acp.NotFound("terminal " + id)
	}
	return term, nil
}

// terminalOutput handles ACP terminal/output requests, returning buffered output, truncation state, and exit status.
func (s *session) terminalOutput(_ context.Context, params json.RawMessage) (any, error) {
	var request acp.TerminalRequest
	if err := json.Unmarshal(params, &request); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	term, err := s.lookupTerminal(request.TerminalID)
	if err != nil {
		return nil, err
	}
	return term.snapshot(), nil
}

// terminalWaitForExit handles ACP terminal/wait_for_exit requests, blocking until the command finishes or ctx ends.
func (s *session) terminalWaitForExit(ctx context.Context, params json.RawMessage) (any, error) {
	var request acp.TerminalRequest
	if err := json.Unmarshal(params, &request); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	term, err := s.lookupTerminal(request.TerminalID)
	if err != nil {
		return nil, err
	}
	select {
	case <-term.done:
		term.mu.Lock()
		status := cloneExitStatus(term.exit)
		term.mu.Unlock()
		if status == nil {
			return acp.TerminalExitStatus{}, nil
		}
		return *status, nil
	case <-ctx.Done():
		return nil, &acp.Error{Code: acp.CodeRequestCancelled, Message: "Stopped waiting for terminal to exit."}
	}
}

// terminalKill handles ACP terminal/kill requests without releasing the terminal handle.
func (s *session) terminalKill(ctx context.Context, params json.RawMessage) (any, error) {
	var request acp.TerminalRequest
	if err := json.Unmarshal(params, &request); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	term, err := s.lookupTerminal(request.TerminalID)
	if err != nil {
		return nil, err
	}
	report := s.r.terminal.Jobs.Kill(ctx, s.cfg, s.approvalSessionID(), term.jobID, "acp.terminal.kill", true)
	if report != nil && report.Status == "error" {
		return nil, acp.InternalError(cmp.Or(report.Error, "Failed to kill terminal process."))
	}
	return struct{}{}, nil
}

// terminalRelease handles ACP terminal/release requests, killing any running command and releasing resources.
func (s *session) terminalRelease(ctx context.Context, params json.RawMessage) (any, error) {
	var request acp.TerminalRequest
	if err := json.Unmarshal(params, &request); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	id := strings.TrimSpace(request.TerminalID)
	if id == "" {
		return nil, acp.InvalidParams("terminalId is required.")
	}
	s.termsMu.Lock()
	term := s.terms[id]
	delete(s.terms, id)
	s.termsMu.Unlock()
	if term == nil {
		return nil, acp.NotFound("terminal " + id)
	}
	s.stopTerminal(context.WithoutCancel(ctx), term, "acp.terminal.release")
	return struct{}{}, nil
}

// stopTerminal kills term's job if still running, cancels its output follower, and releases its lease.
func (s *session) stopTerminal(ctx context.Context, term *acpTerminal, source string) {
	if s.r.terminal != nil && !term.exited() {
		s.r.terminal.Jobs.Kill(ctx, s.cfg, s.approvalSessionID(), term.jobID, source, true)
	}
	term.cancel()
	select {
	case <-term.done:
	case <-time.After(terminalCloseWait):
	}
	term.releaseLease()
}

// closeTerminals cleans up every terminal still tracked by the ACP session when the session closes.
func (s *session) closeTerminals() {
	s.termsMu.Lock()
	open := make([]*acpTerminal, 0, len(s.terms))
	for id, term := range s.terms {
		open = append(open, term)
		delete(s.terms, id)
	}
	s.termsMu.Unlock()
	if len(open) == 0 {
		return
	}
	ctx := context.Background()
	for _, term := range open {
		s.stopTerminal(ctx, term, "acp.session.close")
	}
}
