package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	lex "github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	hostconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const description = `Run shell commands on the OS/shell/backend named in your environment section. The working directory, files and exported variables persist between calls: activate a virtualenv or export once, not before every command.

Output is auto-truncated with the full text saved to a file, so never pipe through head/tail to shorten it.

Foreground (default) returns as soon as the command finishes. To wait a fixed time, run the wait in the foreground, and never background a sleep or polling loop. Background is only for commands that must keep running after this call returns. Health-check a server in a separate call and manage jobs with process_manage. When a command changes directory, trust the result's "cwd" instead of prefixing later commands with cd.`

// fileTools are the tools that read, search and edit text files in place of the shell; the description steers file work to them only
// when the session is offered all of them, since a terminal-only session keeps the shell as its file route.
var fileTools = []string{"read_file", "search_files", "patch", "write_file"}

// Description hints appended last, where they weigh most, when the session is offered the tools they name.
const (
	fileToolsHint   = " Do not use it to read, search or edit text files (cat, head, tail, sed -n, grep, find, sed -i, echo >, heredocs): read_file, search_files, patch and write_file do that and are tracked"
	executeCodeHint = "; for several files or counts, call them in parallel or loop in execute_code"
)

// fit steers file work in the terminal description to the file tools when the session is offered all of them, naming execute_code
// only when it is offered too. The served schema is shared, so a fitted one is a copy.
func fit(schema map[string]any, carries func(name string) bool) map[string]any {
	for _, name := range fileTools {
		if !carries(name) {
			return schema
		}
	}
	hint := fileToolsHint
	if carries("execute_code") {
		hint += executeCodeHint
	}
	fitted := maps.Clone(schema)
	text, _ := schema["description"].(string)
	fitted["description"] = strings.TrimRight(text, " \n") + hint + "."
	return fitted
}

// spillAge is the retention duration for truncated output spill files.
const spillAge = 7 * 24 * time.Hour

// retries is the maximum retry count for internal execution failures.
const retries = 3

// seconds returns a duration config value truncated to whole seconds.
func seconds(cfg *config.Config, key string) int {
	return int(cfg.GetDuration(key) / time.Second)
}

// sessionSchema builds a profile-specific terminal schema, or nil if no config is attached.
func (r *registrant) sessionSchema(env *tools.Env) map[string]any {
	if env == nil || env.Config == nil {
		return nil
	}
	return r.terminalSchema(env.Config)
}

// terminalSchema builds the terminal tool JSON schema using timeout limits from cfg.
func (r *registrant) terminalSchema(cfg *config.Config) map[string]any {
	ceiling := seconds(cfg, terminalconfig.MaxForeground)
	return tools.Schema(description, []string{"command"}, map[string]any{
		"command":    tools.Property("string", "The shell command to execute"),
		"background": map[string]any{"type": "boolean", "default": false, "description": "Keep running after this call returns, which returns a session_id."},
		"timeout": map[string]any{"type": "integer", "minimum": 1, "description": fmt.Sprintf("Max seconds (default %d, foreground max %d). Finishing "+
			"early returns at once, so set it generously. Above %ds the command runs as a tracked background process with notify_on_complete=true "+
			"(the result notes this, so do not re-run it).", seconds(cfg, hostconfig.Timeout), ceiling, ceiling)},
		"workdir": tools.Property("string", "Absolute working directory for this command only."),
		"pty": map[string]any{"type": "boolean", "default": false, "description": "With background=true: pseudo-terminal for interactive CLIs (REPLs, " +
			"coding agents), driven with process_manage write/submit. Local backend only."},
		"notify": map[string]any{
			"description": "With background=true. true: one notification on exit. Use it for anything that ends (builds, tests, deploys), or the job " +
				"runs silently. ['pattern', ...]: notify when a line matches, only for one-shot readiness on processes that never exit, rate-limited. " +
				"Omit for servers/daemons.",
			"anyOf": []any{map[string]any{"type": "boolean"}, map[string]any{"type": "array", "items": map[string]any{"type": "string"}}},
		},
		"heartbeat": map[string]any{"type": "integer", "minimum": 0, "default": 0, "description": "With background=true: also notify every N seconds " +
			"(min 60) with new output, quiet ticks skipped. For bounded jobs you must react to mid-run, never servers. Implies notify=true. 0 = off."},
		"persist_on_release": map[string]any{"type": "boolean", "default": false, "description": "With background=true: survive session end, /new, " +
			"compression and other cleanup (not host exit). Only for jobs the user explicitly wants to outlive the conversation."},
	})
}

// request stores parsed arguments for a terminal tool call.
type request struct {
	command    string
	background bool
	timeout    *int
	workdir    string
	pty        bool
	notify     bool
	watch      []string
	heartbeat  int
	persist    bool
}

// kind returns a human-readable JSON type description for error messages.
func kind(v any) string {
	switch v.(type) {
	case nil:
		return "nothing"
	case bool:
		return "a boolean"
	case float64:
		return "a number"
	case []any:
		return "a list"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}

// parse validates and normalizes terminal tool arguments, returning an error message if invalid.
func parse(args map[string]any) (request, string) {
	var req request
	if _, ok := args["command"]; !ok {
		if _, code := args["code"]; code {
			return req, "terminal received a 'code' parameter, but it requires a shell command in 'command'. Use execute_code(code=...) for " +
				"Python. For shell, retry as terminal(command=...)."
		}
	}
	command, ok := args["command"].(string)
	if !ok {
		return req, fmt.Sprintf("Invalid command: expected text, got %s", kind(args["command"]))
	}
	req.command = command
	notify, hasNotify := args["notify"]
	req.notify = config.Truthy(args["notify_on_complete"])
	if raw, ok := args["watch_patterns"].([]any); ok {
		for _, p := range raw {
			req.watch = append(req.watch, fmt.Sprint(p))
		}
	}
	if raw, ok := args["heartbeat"]; ok && raw != nil {
		n, isWhole := config.Whole(raw)
		if _, isBool := raw.(bool); isBool || !isWhole || n < 0 {
			return req, "heartbeat must be a whole number of seconds (0 disables it, and positive values are clamped to min 60)."
		}
		req.heartbeat = n
	}
	req.persist = config.Truthy(args["persist_on_release"])
	req.background = config.Truthy(args["background"])
	req.pty = config.Truthy(args["pty"])
	if !req.background {
		switch {
		case hasNotify && config.Truthy(notify) || len(req.watch) > 0 || req.notify:
			return req, "notify only applies to background commands (foreground results return directly). Either drop it, or run as " +
				"terminal(command=..., background=true, notify=...)."
		case req.pty:
			return req, "pty requires background=true (a PTY session is interacted with via process_manage(action='write'/'submit'), which " +
				"needs a tracked background process). Retry as terminal(command=..., background=true, pty=true)."
		case req.persist:
			return req, "persist_on_release only applies to background commands (a foreground process is awaited inline and has nothing to " +
				"persist). Retry as terminal(command=..., background=true, persist_on_release=true)."
		}
		req.heartbeat = 0
	}
	if hasNotify && notify != nil {
		switch n := notify.(type) {
		case bool:
			req.notify, req.watch = n, nil
		case []any:
			req.notify, req.watch = false, nil
			for _, p := range n {
				req.watch = append(req.watch, fmt.Sprint(p))
			}
		default:
			return req, "notify must be true/false (notify on exit) or a list of strings (notify on output pattern match)."
		}
	}
	if req.heartbeat != 0 {
		req.notify = true
	}
	if raw, ok := args["timeout"]; ok && raw != nil {
		if n, ok := config.Whole(raw); ok {
			req.timeout = &n
		}
	}
	req.workdir, _ = args["workdir"].(string)
	return req, ""
}

// terminal executes a command in the session's backend environment.
func (r *registrant) terminal(ctx context.Context, call *tools.Call) (out string) {
	defer func() {
		if p := recover(); p != nil {
			err, ok := p.(error)
			if !ok {
				err = fmt.Errorf("%v", p)
			}
			out = fatal(err)
		}
	}()
	req, refusal := parse(call.Args)
	if refusal != "" {
		if strings.HasPrefix(refusal, "Invalid command") {
			return failure(refusal, -1, "error")
		}
		return tools.ErrorResult(errors.New(refusal))
	}
	out, err := r.run(ctx, call, req)
	if err == nil {
		return out
	}
	if missing, ok := errors.AsType[*terminal.MissingError](err); ok {
		return failure(terminal.RedactError(fmt.Sprintf("Terminal tool disabled: environment creation failed (%s)", missing)), -1, "disabled")
	}
	return fatal(err)
}

// fatalHint instructs the model how to handle an internal terminal tool failure.
const fatalHint = "The terminal tool failed internally, so the command may not have run. Fix the issue identified in the error " +
	"(backend, sandbox image, or command arguments) and call terminal again. If the same error persists, stop retrying and inform the " +
	"user to check the icebath logs."

func fatal(err error) string {
	log.Error().Err(err).Msg("terminal_tool exception")
	text := terminal.RedactError(fmt.Sprintf("Failed to execute command: %s", err))
	return tools.JSON(result{ExitCode: ptr(-1), Error: &text, RetryHint: fatalHint, Status: "error"})
}

// failure builds a JSON error result for a call that did not execute.
func failure(text string, code int, status string) string {
	return tools.JSON(result{ExitCode: &code, Error: &text, Status: status})
}

func ptr[T any](v T) *T { return &v }

func (r *registrant) run(ctx context.Context, call *tools.Call, req request) (string, error) {
	env, cfg := call.Env, call.Env.Config
	r.host.Jobs.Remember(call.SessionID, deliver(env))
	r.host.Bind(cfg, call.SessionID, env.Client)
	if req.timeout != nil && *req.timeout <= 0 {
		return tools.ErrorResult(fmt.Errorf("timeout must be a positive number of seconds (got %d).", *req.timeout)), nil
	}
	command, background, auto, promoted := req.command, req.background, false, 0
	if !background {
		if stripped := trailingAmp(cfg, command); stripped != "" {
			command, background, auto = stripped, true, true
		} else if guidance := foregroundGuidance(command); guidance != "" {
			return failure(guidance, -1, "error"), nil
		} else if req.timeout != nil && *req.timeout > seconds(cfg, terminalconfig.MaxForeground) {
			promoted = *req.timeout
		}
	}
	timeout := cfg.GetDuration(hostconfig.Timeout)
	if req.timeout != nil {
		timeout = time.Duration(*req.timeout) * time.Second
	}
	// Commands learn the session's chat platform, for credentials that platform entitles its own sessions to.
	r.host.Seat(cfg, call.SessionID, env.Platform)
	lease, err := r.host.Acquire(ctx, cfg, call.SessionID, env.Cwd)
	if err != nil {
		if broken, ok := errors.AsType[*terminal.ConnectionError](err); ok {
			return degraded(nil, broken), nil
		}
		return "", err
	}
	defer lease.Release()
	if promoted != 0 {
		background = true
	}
	// Evaluate all guards and approval rules with the carried shell state from earlier commands in this session.
	carried, refusal := r.carried(ctx, call, lease, background)
	if refusal != "" {
		return refusal, nil
	}
	if refusal := r.guard(ctx, call, lease, req, command, timeout, carried); refusal != "" {
		return refusal, nil
	}
	cwd := lease.Folder(req.workdir)
	refusal, note := r.approve(ctx, call, lease, req, command, cwd, carried)
	if refusal != "" {
		return refusal, nil
	}
	started := startedIn(lease, cwd)
	ptyOff := req.pty && pipeStdin(command)
	notify, watch := req.notify, req.watch
	if promoted != 0 {
		notify, watch = true, nil
	}
	var out string
	if background {
		settled, renoted, refusal := r.settle(ctx, call, lease, req, command, timeout, true, carried)
		if refusal != "" {
			return refusal, nil
		}
		carried = settled
		out = r.background(ctx, call, lease, req, command, notify, watch, cmp.Or(renoted, note), ptyOff, auto && promoted == 0, settled)
		if promoted != 0 {
			out = promote(out, promoted, seconds(cfg, terminalconfig.MaxForeground))
		}
	} else {
		out, carried = r.foreground(ctx, call, lease, req, command, timeout, note, carried)
	}
	r.keepStarted(call, started, carried, out)
	return out, nil
}

// begin notifies Starter registrants right before execution, after approvals and sudo prompts complete.
// Skips notification for bound backends (such as the user's computer) because they do not modify local host files.
func begin(ctx context.Context, call *tools.Call, lease *terminal.Lease) {
	if !lease.Backend.Bound {
		call.Starting(ctx)
	}
}

// startedIn returns the local filesystem start directory for a command, or "" for remote/container backends.
func startedIn(lease *terminal.Lease, cwd string) string {
	if lease.Backend.Remote || lease.Backend.Container || cwd == "" {
		return ""
	}
	folder := fsx.ExpandHome(cwd)
	if strings.HasPrefix(folder, "/") || filepath.IsAbs(folder) {
		return folder
	}
	if base := lease.Env.Cwd(); base != "" {
		return filepath.Join(base, folder)
	}
	return ""
}

// argsKey returns a pointer key uniquely identifying a call's argument map between Handler and Worked.
func argsKey(args map[string]any) uintptr {
	return reflect.ValueOf(args).Pointer()
}

// startedCall records the start directory and carried shell state for a successful call until worked reads them.
type startedCall struct {
	dir     string
	carried string
}

// keepStarted stores the start directory and carried shell state for successful calls so worked can retrieve them.
func (r *registrant) keepStarted(call *tools.Call, started, carried, out string) {
	if started == "" || call.Env.Worked == nil || call.Args == nil || tools.Failed(out) {
		return
	}
	r.started.Store(argsKey(call.Args), startedCall{dir: started, carried: carried})
}

// worked returns directories touched by a completed command in order: start cwd, git -C targets, and final cwd.
func (r *registrant) worked(_ *tools.Env, args map[string]any, result string) []string {
	kept, ok := r.started.LoadAndDelete(argsKey(args))
	if !ok {
		return nil
	}
	started := kept.(startedCall)
	var ended struct {
		Cwd string `json:"cwd"`
	}
	if json.Unmarshal([]byte(result), &ended) != nil {
		ended.Cwd = ""
	}
	dirs := []string{started.dir}
	if command, _ := args["command"].(string); command != "" {
		dirs = append(dirs, worktrees.GitDirs(command, []string{ended.Cwd, started.dir}, lex.ReadCarried(started.carried))...)
	}
	if ended.Cwd != "" {
		dirs = append(dirs, ended.Cwd)
	}
	return dirs
}

const ptyOffNote = "PTY disabled for this command because it expects piped stdin/EOF (for example gh auth login --with-token). For local background " +
	"processes, call process_manage(action='close') after writing so it receives EOF."

// degraded evicts the lease and returns a result saying the backend is unreachable.
func degraded(lease *terminal.Lease, broken *terminal.ConnectionError) string {
	log.Warn().Str("reason", broken.Reason).Msg("terminal backend degraded")
	if lease != nil {
		lease.Evict()
	}
	text := "Terminal backend degraded: " + broken.Reason
	return tools.JSON(result{ExitCode: ptr(-1), Error: &text, Status: "degraded", Reason: broken.Reason, RetryHint: broken.Hint})
}

// foreground runs command synchronously, retrying internal backend failures and yielding to background on user input.
// It returns the tool result JSON and the settled carried shell state active when the command ran.
func (r *registrant) foreground(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string, timeout time.Duration,
	note, carried string) (string, string) {
	cfg, env := call.Env.Config, call.Env
	run := command
	if runtime.GOOS == "darwin" && !lease.Backend.Remote {
		run = macosOpen(run)
	}
	run, stdin := r.sudo(ctx, call, lease, run)
	carried, renoted, refusal := r.settle(ctx, call, lease, req, command, timeout, false, carried)
	if refusal != "" {
		return refusal, carried
	}
	outside, held := r.sudoHeld(ctx, call, lease, command, stdin)
	if held != "" {
		call.Refused = true
		return failure(held, 1, ""), carried
	}
	if outside {
		ctx = terminal.Outside(ctx)
	}
	note = cmp.Or(renoted, note)
	begin(ctx, call, lease)
	limit := outputLimit(cfg)
	var res *terminal.Result
	cwd := ""
	for attempt := 0; ; attempt++ {
		cwd = lease.Folder(req.workdir)
		exec := terminal.Exec{Cwd: cwd, Timeout: timeout, Stdin: stdin, Limit: limit, Spill: r.spill(cfg), Yield: env.Yield, Env: tools.SessionVars(call),
			Session: call.SessionID, Profile: cfg.Profile(), CwdFallback: req.workdir == ""}
		if _, local := lease.Env.(terminal.Spawner); local {
			exec.Handoff = r.handoff(ctx, call, command, cwd, carried)
		}
		var err error
		if res, err = lease.Env.Execute(ctx, run, exec); err == nil {
			break
		}
		if broken, ok := errors.AsType[*terminal.ConnectionError](err); ok {
			return degraded(lease, broken), carried
		}
		if strings.Contains(strings.ToLower(err.Error()), "timeout") {
			return failure(fmt.Sprintf("Command timed out after %d seconds", int(timeout.Seconds())), 124, ""), carried
		}
		if attempt >= retries {
			log.Error().Int("retries", retries).Str("command", command).Err(err).Str("backend", lease.Backend.Name).
				Msg("Execution failed after retries")
			if _, hosted := terminal.Hosted(cfg); hosted {
				// Do not expose host-internal error details to a hosted agent.
				return failure(terminal.RedactError("Command execution failed: "+err.Error()), -1, ""), carried
			}
			return failure(terminal.RedactError(fmt.Sprintf("Command execution failed: %T: %s", err, err)), -1, ""), carried
		}
		wait := time.Duration(1<<(attempt+1)) * time.Second
		log.Warn().Dur("wait", wait).Int("attempt", attempt+1).Int("max", retries).Str("command", command).Err(err).
			Msg("Execution error, retrying")
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
	}
	if res.Yielded != "" {
		return tools.JSON(result{Output: res.Output, Status: "yielded_to_background", SessionID: res.Yielded, Pid: res.Pid, Notify: ptr(true), Note: yieldedNote}), carried
	}
	return r.finish(ctx, call, lease, req, command, cwd, note, res), carried
}

// yieldedNote informs the model when user input moved a running foreground command to the background.
const yieldedNote = "The user sent a message while this command was running, so it was moved to the background WITHOUT being killed and is still " +
	"running. You will be notified when it exits (notify_on_complete). Read the user's message and respond to it now, and use " +
	"process_manage(action='poll'|'wait'|'log', session_id=...) to check on this command."

// handoff returns a callback that adopts a running foreground process into the background job manager. carried holds the initial shell
// state used to inspect text later written to the process's stdin.
func (r *registrant) handoff(ctx context.Context, call *tools.Call, command, cwd, carried string) func(terminal.Proc, string, string) *terminal.Result {
	task, uses := cmp.Or(hooks.TurnOf(ctx).Task, call.SessionID), hooks.TurnOf(ctx).DataUse
	return func(p terminal.Proc, soFar, held string) *terminal.Result {
		host, ok := p.(*terminal.HostProc)
		if !ok {
			log.Warn().Str("handle", fmt.Sprintf("%T", p)).Msg("foreground command could not be moved to the background")
			return nil
		}
		send := deliver(call.Env)
		job := r.host.Jobs.Adopt(terminal.Launch{Config: call.Env.Config, Session: call.SessionID, Command: command, Cwd: cwd, Deliver: send,
			Notify: send != nil && r.host.Jobs.Allowed(call.Env.Config), Attribution: attribution(call.Env.Delegated), Task: task,
			Call: call.ToolCallID, DataUse: uses, Carried: carried}, host, soFar+held)
		log.Info().Str("session_id", job.ID).Int("pid", job.Pid).Msg("foreground command yielded to background")
		return &terminal.Result{Output: soFar, Yielded: job.ID, Pid: job.Pid}
	}
}

// spill returns a temporary file path for overflowing command output, pruning files older than spillAge once per directory. A hosted
// profile's output is never written on this computer, so it gets none.
func (r *registrant) spill(cfg *config.Config) string {
	if _, hosted := terminal.Hosted(cfg); hosted {
		return ""
	}
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "terminal-output")
	if _, done := r.pruned.LoadOrStore(dir, true); !done {
		old, _ := filepath.Glob(filepath.Join(dir, "out-*.log"))
		for _, path := range old {
			if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) > spillAge {
				os.Remove(path)
			}
		}
	}
	return filepath.Join(dir, fmt.Sprintf("out-%d-%d-%s.log", time.Now().Unix(), os.Getpid(), strconv.FormatInt(time.Now().UnixNano()&0xffff, 16)))
}
