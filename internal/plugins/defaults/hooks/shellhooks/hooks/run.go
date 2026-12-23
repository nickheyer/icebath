package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	profileconfig "github.com/lotekrelay/icebath/v2/internal/profile/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// BlockExit is the exit code a hook returns to block the action.
	BlockExit = 2
	// defaultBlock is the fallback message when a hook blocks without a reason.
	defaultBlock = "A shell hook blocked this call."
	// stderrLimit caps the hook stderr characters kept in logs.
	stderrLimit = 400
	// outputLimit caps captured stdout and stderr per hook run at 1 MiB.
	outputLimit = 1 << 20
	notDirect   = "can't run on its own on Windows. Start it with its interpreter, such as bash"
)

// topLevel reports whether an event field is placed at the root of a hook's input rather than under extra.
func topLevel(key string) bool {
	switch key {
	case "tool_name", "args", "session_id", "parent_session_id":
		return true
	}
	return false
}

// dialects lists the two pre_tool_call response schemas: verb key, primary message key, fallback message key, and modified-args key.
var dialects = [][4]string{{"action", "message", "reason", "args"}, {"decision", "reason", "message", "tool_input"}}

// Run records the outcome of a single hook command execution.
type Run struct {
	// Exit code, or nil if the command did not finish.
	Code           *int
	Stdout, Stderr string
	TimedOut       bool
	// Truncated is true when stdout or stderr exceeded outputLimit and was cut.
	Truncated bool
	stdoutCut bool
	stderrCut bool
	// Execution duration, rounded to the millisecond.
	Took time.Duration
	// Startup or execution error, or empty if the command ran.
	Error string
	// Parsed directive returned by the hook, or nil if none.
	Directive map[string]any
}

// cutStdout reports whether stdout was cut at outputLimit.
func (r *Run) cutStdout() bool {
	return r.stdoutCut || (r.Truncated && !r.stderrCut)
}

// cappedWriter retains up to limit bytes and drains any remaining writes without error.
type cappedWriter struct {
	limit     int
	buf       bytes.Buffer
	truncated bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if left := w.limit - w.buf.Len(); left > 0 {
		take := min(len(p), left)
		w.buf.Write(p[:take])
		if take < len(p) {
			w.truncated = true
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

// input builds the ordered JSON payload passed on standard input, with top-level event metadata and remaining fields under extra.
func input(ctx context.Context, cfg *config.Config, event string, fields map[string]any) ordered {
	return append(ordered{{"hook_event_name", event}}, common(ctx, cfg, fields)...)
}

// common builds the shared ordered fields included in every hook input and outbound webhook event.
func common(ctx context.Context, cfg *config.Config, fields map[string]any) ordered {
	extra := ordered{}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !topLevel(key) {
			extra = append(extra, field{key, fields[key]})
		}
	}
	// Populate kanban_task_id from the active worker context when omitted from the event payload, or nil outside worker turns.
	if _, set := fields["kanban_task_id"]; !set {
		var task any
		if owned := hooks.BoardTaskOf(ctx); owned != "" {
			task = owned
		}
		extra = append(extra, field{"kanban_task_id", task})
	}
	var tool any
	if args, ok := fields["args"].(map[string]any); ok {
		tool = args
	}
	session := fields["session_id"]
	if !config.Truthy(session) {
		session = fields["parent_session_id"]
	}
	if !config.Truthy(session) {
		session = ""
	}
	return ordered{{"tool_name", fields["tool_name"]}, {"tool_input", tool}, {"session_id", session}, {"cwd", folder(ctx, cfg)},
		{"profile", cfg.Profile()}, {"extra", extra}}
}

// folder returns the working directory for the active turn, or the profile directory outside a turn (never the shared server's startup directory).
func folder(ctx context.Context, cfg *config.Config) string {
	if cwd := hooks.TurnOf(ctx).Cwd; cwd != "" {
		return cwd
	}
	return cfg.ProfileDir(cfg.Profile())
}

// once executes the hook command with the serialized event on stdin and parses its output into Run.Directive.
func (r *Registrant) once(ctx context.Context, cfg *config.Config, spec Spec, fields map[string]any) (*Run, error) {
	stdin, err := encode(input(ctx, cfg, spec.Event, fields), false)
	if err != nil {
		return nil, err
	}
	run, err := r.spawn(ctx, cfg, spec, stdin)
	if err != nil {
		return nil, err
	}
	run.Directive = evaluate(spec, run)
	return run, nil
}

// spawn runs the hook command with stdin input, killing its process tree on timeout or context cancellation.
func (r *Registrant) spawn(ctx context.Context, cfg *config.Config, spec Spec, stdin string) (*Run, error) {
	argv, err := strs.Shell(fsx.ExpandHome(spec.Command))
	if err != nil {
		log.Debug().Msg("shell hook command unparsable: " + err.Error())
		return &Run{Error: fmt.Sprintf("The command %s can't be read, because its quotes or escapes are not closed.", spec.Written)}, nil
	}
	if len(argv) == 0 {
		return &Run{Error: "The hook has no command."}, nil
	}
	return r.exec(ctx, cfg, argv, program(spec, argv[0]), folder(ctx, cfg), spec.Timeout, stdin)
}

// program returns the command's first token with ${NAME} placeholders preserved for display, falling back to runs if unparseable.
func program(spec Spec, runs string) string {
	words, err := strs.Shell(spec.Written)
	if err != nil || len(words) == 0 {
		return runs
	}
	return words[0]
}

// exec spawns argv in dir with stdin up to timeout seconds, using shown for display in error messages.
func (r *Registrant) exec(ctx context.Context, cfg *config.Config, argv []string, shown, dir string, timeout int,
	stdin string) (*Run, error) {
	run := &Run{}
	// The one place a hook command starts: a profile a plugin runs elsewhere starts none here, whoever asks (an event, a test run).
	if away := cfg.Away(); away != nil {
		run.Error = away.Error()
		return run, nil
	}
	started := time.Now()
	// Build the profile's command environment so nested icebath commands target the hook's profile.
	env := r.terminal.ChildEnv(cfg, map[string]string{profileconfig.ActiveEnv: cfg.Profile()})
	prefix, err := r.interpreter(ctx, argv, shown, env)
	if err != nil {
		run.Error = err.Error()
		return run, nil
	}
	// Report startup errors using the display name, or the prepended interpreter name when applicable.
	name, runs := shown, argv[0]
	if len(prefix) > 0 {
		name, runs = prefix[0], prefix[0]
	}
	argv = append(prefix, argv...)
	path, err := executable(argv[0], env)
	if err != nil {
		run.Error = startFailure(name, runs, err)
		return run, nil
	}
	cmd := exec.Command(path, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Dir = dir
	cmd.Env = proc.Environ(env)
	cmd.Stdin = strings.NewReader(stdin)
	detach(cmd)
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		fsx.CloseAll(outR, outW)
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	// Run the hook under OS locked-skill protection because it receives and may execute agent-authored output.
	err = fence.Start(cmd)
	fsx.CloseAll(outW, errW)
	if err != nil {
		fsx.CloseAll(outR, errR)
		run.Error = startFailure(name, runs, err)
		return run, nil
	}
	child := terminal.Watch(cmd)
	stdout, stderr := cappedWriter{limit: outputLimit}, cappedWriter{limit: outputLimit}
	var copies sync.WaitGroup
	copies.Add(2)
	go func() { defer copies.Done(); io.Copy(&stdout, outR) }()
	go func() { defer copies.Done(); io.Copy(&stderr, errR) }()
	done := make(chan struct{})
	code := 0
	go func() {
		copies.Wait()
		code, _ = child.Wait(-1)
		fsx.CloseAll(outR, errR)
		close(done)
	}()
	reap := func() {
		child.KillTree()
		select {
		case <-done:
		case <-time.After(time.Second):
			// Close pipes if a descendant process leaves them open.
			fsx.CloseAll(outR, errR)
		}
	}
	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		run.Code = &code
		run.Stdout, run.Stderr = text(stdout.buf.Bytes()), text(stderr.buf.Bytes())
		run.stdoutCut, run.stderrCut = stdout.truncated, stderr.truncated
		run.Truncated = stdout.truncated || stderr.truncated
	case <-timer.C:
		reap()
		run.TimedOut = true
	case <-ctx.Done():
		reap()
		return nil, ctx.Err()
	}
	run.Took = time.Since(started).Round(time.Millisecond)
	return run, nil
}

// text normalizes raw command output to valid UTF-8 with LF line endings.
func text(data []byte) string {
	out := strings.ToValidUTF8(string(data), "�")
	return strings.ReplaceAll(strings.ReplaceAll(out, "\r\n", "\n"), "\r", "\n")
}

// startFailure formats a startup error using name without leaking expanded env values from runs.
func startFailure(name, runs string, err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound):
		return "Command " + name + " was not found."
	case errors.Is(err, fs.ErrPermission):
		return "Command " + name + " is not executable. Run chmod +x on the file."
	case badFormat(err):
		return name + " " + notDirect + " (for example, bash " + name + ")."
	}
	var failure *fs.PathError
	if errors.As(err, &failure) {
		if failure.Path == runs {
			return fmt.Sprintf("Command %s failed to start: %s.", name, failure.Err)
		}
		return fmt.Sprintf("Command %s failed to start: %s at %s.", name, failure.Err, failure.Path)
	}
	if runs == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), runs, name)
}

// failedClosed builds a block directive for a fail-closed hook that errored or timed out.
func failedClosed(spec Spec, reason string) map[string]any {
	return map[string]any{"action": hooks.Block, "message": fmt.Sprintf("Fail-closed hook %s failed and blocked the call. %s",
		spec.Written, reason)}
}

// evaluate interprets a completed hook run into a directive, returning a block directive on failure if fail_closed is enabled.
func evaluate(spec Spec, run *Run) map[string]any {
	point, _ := hooks.PointOf(spec.Event)
	closed := spec.FailClosed && point.Blocking
	switch {
	case run.Error != "":
		log.Warn().Msgf("shell hook failed (event=%s command=%s): %s", spec.Event, spec.Written, run.Error)
	case run.TimedOut:
		log.Warn().Msgf("shell hook timed out after %s (event=%s command=%s)", run.Took, spec.Event, spec.Written)
	}
	if run.Error != "" || run.TimedOut {
		if !closed {
			return nil
		}
		reason := run.Error
		if reason == "" {
			reason = "Timed out after " + strs.Span(time.Duration(spec.Timeout)*time.Second) + "."
		}
		return failedClosed(spec, reason)
	}
	stderr := strings.TrimSpace(run.Stderr)
	limited := strs.Head(stderr, stderrLimit)
	if stderr != "" {
		log.Debug().Msgf("shell hook stderr (event=%s command=%s): %s", spec.Event, spec.Written, limited)
	}
	code := 0
	if run.Code != nil {
		code = *run.Code
	}
	if code == BlockExit && point.Blocking {
		if !run.cutStdout() {
			if parsed := parse(spec.Event, run.Stdout); parsed != nil && parsed["action"] == hooks.Block {
				return parsed
			}
		}
		// Return full stderr as the block reason for the agent and user.
		message := stderr
		if message == "" {
			message = defaultBlock
		}
		log.Info().Msgf("shell hook exited %d and blocked (event=%s command=%s): %s", BlockExit, spec.Event, spec.Written, strs.Head(message,
			stderrLimit))
		return map[string]any{"action": hooks.Block, "message": message}
	}
	if code != 0 {
		log.Warn().Msgf("shell hook exited %d (event=%s command=%s stderr=%s)", code, spec.Event, spec.Written, limited)
	}
	stdout := strings.TrimSpace(run.Stdout)
	var parsed map[string]any
	if !run.cutStdout() {
		parsed = parse(spec.Event, stdout)
	}
	if parsed == nil && closed && code != 0 {
		return failedClosed(spec, fmt.Sprintf("Exited with code %d without returning a directive.", code))
	}
	if parsed == nil && closed && (run.cutStdout() || (stdout != "" && !object(stdout))) {
		if run.cutStdout() {
			return failedClosed(spec, "Output exceeded the 1 MB limit.")
		}
		return failedClosed(spec, "Output is not a JSON object.")
	}
	return parsed
}

// object reports whether text decodes to a non-nil JSON object.
func object(text string) bool {
	var value map[string]any
	return json.Unmarshal([]byte(text), &value) == nil && value != nil
}

// blockMessage picks the first non-empty message string from primary or secondary, falling back to defaultBlock.
func blockMessage(primary, secondary any) string {
	value := primary
	if !config.Truthy(value) {
		value = secondary
	}
	if text, ok := value.(string); ok && text != "" {
		return text
	}
	return defaultBlock
}

// preToolCall parses block, modify, or approve directives from a pre_tool_call hook response.
func preToolCall(data map[string]any) map[string]any {
	for _, d := range dialects {
		if data[d[0]] == hooks.Block {
			return map[string]any{"action": hooks.Block, "message": blockMessage(data[d[1]], data[d[2]])}
		}
	}
	for _, d := range dialects {
		if args, ok := data[d[3]].(map[string]any); ok && data[d[0]] == hooks.Modify {
			return map[string]any{"action": hooks.Modify, "args": args}
		}
	}
	if data["action"] == hooks.Approve {
		directive := map[string]any{"action": hooks.Approve}
		for _, key := range []string{"message", "rule_key"} {
			if text, ok := data[key].(string); ok && strings.TrimSpace(text) != "" {
				directive[key] = strings.TrimSpace(text)
			}
		}
		return directive
	}
	return nil
}

// preVerify parses a pre_verify response into a continue directive, or nil if no message is provided.
func preVerify(data map[string]any) map[string]any {
	action := data["action"]
	if !config.Truthy(action) {
		action = data["decision"]
	}
	word := ""
	if config.Truthy(action) {
		word = strings.ToLower(strings.TrimSpace(fmt.Sprint(action)))
	}
	message := data["message"]
	if !config.Truthy(message) {
		message = data["reason"]
	}
	if text, ok := message.(string); ok && (word == hooks.Continue || word == hooks.Block) && strings.TrimSpace(text) != "" {
		return map[string]any{"action": hooks.Continue, "message": strings.TrimSpace(text)}
	}
	return nil
}

// contextOf extracts a non-empty context directive from data, or nil if absent.
func contextOf(data map[string]any) map[string]any {
	if text, ok := data["context"].(string); ok && strings.TrimSpace(text) != "" {
		return map[string]any{"context": text}
	}
	return nil
}

// preLLMCall parses a block directive or context injection from a pre_llm_call hook response.
func preLLMCall(data map[string]any) map[string]any {
	for _, d := range dialects {
		if data[d[0]] == hooks.Block {
			return map[string]any{"action": hooks.Block, "message": blockMessage(data[d[1]], data[d[2]])}
		}
	}
	return contextOf(data)
}

// parse decodes JSON stdout from a hook into a normalized directive map, or nil if empty or invalid.
func parse(event, stdout string) map[string]any {
	stdout = strings.TrimSpace(stdout)
	if stdout == "" {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(stdout), &value); err != nil {
		log.Warn().Msgf("shell hook stdout was not valid JSON (event=%s): %s", event, strs.Head(stdout, 200))
		return nil
	}
	data, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	switch event {
	case hooks.PreToolCall:
		return preToolCall(data)
	case hooks.PreVerify:
		return preVerify(data)
	case hooks.PreLLMCall:
		return preLLMCall(data)
	case hooks.PreCommand:
		return preCommand(data)
	case hooks.TransformToolResult, hooks.TransformTerminalOutput, hooks.TransformLLMOutput:
		return replacing(data)
	case hooks.SessionFinalize:
		return telling(data)
	case hooks.PreTranscription:
		return preTranscription(data)
	case hooks.PreGatewayDispatch:
		return preDispatch(data)
	case hooks.PostGatewayAdmission:
		return postAdmission(data)
	}
	return contextOf(data)
}

// replacing extracts a replacement text directive from transform hook output.
func replacing(data map[string]any) map[string]any {
	if text, ok := data["replace"].(string); ok {
		return map[string]any{"replace": text}
	}
	return nil
}

// telling extracts a final user-facing message from a session finalize hook response.
func telling(data map[string]any) map[string]any {
	if text, ok := data["message"].(string); ok && strings.TrimSpace(text) != "" {
		return map[string]any{"message": strings.TrimSpace(text)}
	}
	return nil
}

// preTranscription extracts model, language, and prompt overrides from a pre_transcription hook response.
func preTranscription(data map[string]any) map[string]any {
	set := map[string]string{}
	for _, key := range []string{"model", "language", "prompt"} {
		if text, ok := data[key].(string); ok {
			set[key] = text
		}
	}
	if len(set) == 0 {
		return nil
	}
	return map[string]any{"set": set}
}

// verb returns the lowercase action or decision field from data.
func verb(data map[string]any) string {
	word := data["action"]
	if !config.Truthy(word) {
		word = data["decision"]
	}
	if !config.Truthy(word) {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(fmt.Sprint(word)))
}

// worded returns the first non-empty trimmed string under primary or fallback key.
func worded(data map[string]any, first, second string) string {
	text, _ := data[first].(string)
	if strings.TrimSpace(text) == "" {
		text, _ = data[second].(string)
	}
	return strings.TrimSpace(text)
}

// preDispatch parses skip, rewrite, or allow decisions for incoming chat messages.
func preDispatch(data map[string]any) map[string]any {
	switch verb(data) {
	case hooks.Skip:
		return map[string]any{"action": hooks.Skip, "message": worded(data, "reason", "message")}
	case hooks.Rewrite:
		if text, ok := data["text"].(string); ok && strings.TrimSpace(text) != "" {
			return map[string]any{"action": hooks.Rewrite, "set": map[string]string{"text": text}}
		}
	case hooks.Allow:
		return map[string]any{"action": hooks.Allow}
	}
	return nil
}

// postAdmission parses a handled response indicating the hook took over replying to an admitted message.
func postAdmission(data map[string]any) map[string]any {
	if verb(data) != hooks.Handled {
		return nil
	}
	return map[string]any{"action": hooks.Handled, "message": worded(data, "reply", "message")}
}

// preCommand parses block, deny, handled, or rewrite directives for slash command hooks.
func preCommand(data map[string]any) map[string]any {
	for _, d := range dialects {
		if data[d[0]] == hooks.Block {
			message, _ := data[d[1]].(string)
			if !config.Truthy(message) {
				message, _ = data[d[2]].(string)
			}
			return map[string]any{"action": hooks.Block, "message": message}
		}
	}
	return decided(folders.Decide(data))
}

// decided converts a folder decision into a normalized directive map.
func decided(d folders.Decision) map[string]any {
	switch d.Verb {
	case folders.Deny:
		return map[string]any{"action": hooks.Block, "message": d.Message}
	case folders.Handled:
		return map[string]any{"action": hooks.Handled, "message": d.Message}
	case folders.Rewrite:
		return map[string]any{"action": hooks.Rewrite, "message": d.Message, "set": map[string]string{"command": d.Command, "args": d.Args}}
	}
	return nil
}

// result converts a directive map into a *hooks.Result.
func result(directive map[string]any) *hooks.Result {
	if directive == nil {
		return nil
	}
	out := &hooks.Result{}
	out.Action, _ = directive["action"].(string)
	out.Message, _ = directive["message"].(string)
	out.Args, _ = directive["args"].(map[string]any)
	out.Rule, _ = directive["rule_key"].(string)
	out.Context, _ = directive["context"].(string)
	out.Set, _ = directive["set"].(map[string]string)
	if text, ok := directive["replace"].(string); ok {
		out.Replace = &text
	}
	return out
}

// Wire formats directive as an ASCII-escaped JSON string for test and check display.
func Wire(directive map[string]any) string {
	if len(directive) == 0 {
		return ""
	}
	text, err := encode(directive, true)
	if err != nil {
		return fmt.Sprint(directive)
	}
	return text
}
