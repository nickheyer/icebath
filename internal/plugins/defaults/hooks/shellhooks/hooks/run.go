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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Exit code with which a hook blocks the action it was asked about
	BlockExit = 2
	// Said when a hook blocks without saying why
	defaultBlock = "A shell hook blocked this call."
	// Characters of a hook's error output kept for the log
	stderrLimit = 400
	notDirect   = "can't run on its own on Windows. Start it with its interpreter, such as bash"
)

// Fields of an event written at the top of a hook's input rather than under extra
var topLevel = strs.Set("tool_name", "args", "session_id", "parent_session_id")

// The two ways a hook may phrase its answer to pre_tool_call: action, message, then the other key a block's message may be under, and the
// key of the arguments of a modify
var dialects = [][4]string{{"action", "message", "reason", "args"}, {"decision", "reason", "message", "tool_input"}}

// How one run of a hook's command ended
type Run struct {
	// Exit code, nil when the command never ran to its end
	Code           *int
	Stdout, Stderr string
	TimedOut       bool
	// How long it ran, to the millisecond
	Took time.Duration
	// Why the command could not run, empty when it ran
	Error string
	// What it answered in the shape icebath acts on, nil when it answered nothing
	Directive map[string]any
}

// Input of a run on standard input: the event's name, the tool and its arguments, the session, the folder, the profile, and every other
// field of the event under extra
func input(ctx context.Context, cfg *config.Config, event string, fields map[string]any) ordered {
	return append(ordered{{"hook_event_name", event}}, common(ctx, cfg, fields)...)
}

// Fields every hook's input and every posted event carry, in the order they are written
func common(ctx context.Context, cfg *config.Config, fields map[string]any) ordered {
	extra := ordered{}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !topLevel[key] {
			extra = append(extra, field{key, fields[key]})
		}
	}
	// The board task a worker works on, which the firing names when its event names none, nil outside a worker's turns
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

// Folder of the turn the event fires in, the profile's own outside one, never the folder the server process started in, which no window
// of a shared server works in
func folder(ctx context.Context, cfg *config.Config) string {
	if cwd := hooks.TurnOf(ctx).Cwd; cwd != "" {
		return cwd
	}
	return cfg.ProfileDir(cfg.Profile())
}

// Runs the hook's command once with the event as its input, the answer it gave read as its directive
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

// Runs the hook's command with the input on standard input, its whole tree ended when it runs out of time or the context ends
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

// Program of the hook's command as a user is shown it: the first word of the command as the settings write it, every ${NAME} in its
// place. The program as it runs when the command as written reads as words otherwise
func program(spec Spec, runs string) string {
	words, err := strs.Shell(spec.Written)
	if err != nil || len(words) == 0 {
		return runs
	}
	return words[0]
}

// Runs the words as a hook's process in the folder with the input on standard input for at most the seconds given. Shown is its first word
// as a user is shown it
func (r *Registrant) exec(ctx context.Context, cfg *config.Config, argv []string, shown, dir string, timeout int,
	stdin string) (*Run, error) {
	run := &Run{}
	started := time.Now()
	// The profile's environment as its commands get it, so a command of icebath the hook runs works on the hook's own profile
	env := r.terminal.ChildEnv(cfg, map[string]string{profileconfig.ActiveEnv: cfg.Profile()})
	prefix, err := r.interpreter(ctx, argv, shown, env)
	if err != nil {
		run.Error = err.Error()
		return run, nil
	}
	// A failure to start names the program as a user is shown it, the interpreter put before a script by its own name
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
	err = cmd.Start()
	fsx.CloseAll(outW, errW)
	if err != nil {
		fsx.CloseAll(outR, errR)
		run.Error = startFailure(name, runs, err)
		return run, nil
	}
	child := terminal.Watch(cmd)
	var stdout, stderr bytes.Buffer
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
			// Pipes a descendant still holds are let go of
			fsx.CloseAll(outR, errR)
		}
	}
	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		run.Code = &code
		run.Stdout, run.Stderr = text(stdout.Bytes()), text(stderr.Bytes())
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

// Output of a command as text: bytes that are no UTF-8 replaced, line ends made \n
func text(data []byte) string {
	out := strings.ToValidUTF8(string(data), "�")
	return strings.ReplaceAll(strings.ReplaceAll(out, "\r\n", "\n"), "\r", "\n")
}

// Why a command could not start, in a few words, its program named as a user is shown it: the path a failure names said only where it is
// not the program as it runs, which may hold what a variable the command names holds
func startFailure(name, runs string, err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound):
		return "The command " + name + " was not found."
	case errors.Is(err, fs.ErrPermission):
		return "The command " + name + " may not run. Make the file runnable with chmod +x."
	case badFormat(err):
		return name + " " + notDirect + " " + name + "."
	}
	var failure *fs.PathError
	if errors.As(err, &failure) {
		if failure.Path == runs {
			return fmt.Sprintf("The command %s could not start: %s.", name, failure.Err)
		}
		return fmt.Sprintf("The command %s could not start: %s at %s.", name, failure.Err, failure.Path)
	}
	if runs == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), runs, name)
}

// Block naming the hook that failed closed and why
func failedClosed(spec Spec, reason string) map[string]any {
	return map[string]any{"action": hooks.Block, "message": fmt.Sprintf("The hook %s blocks the call when it fails, and it failed. %s",
		spec.Written, reason)}
}

// What a run contributes to the point it fired on: its answer, nothing when it failed, ran out of time or answered nothing, unless it fails
// closed on a point that can be blocked, where every such failure blocks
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
			reason = "It did not finish within " + strs.Span(time.Duration(spec.Timeout)*time.Second) + "."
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
		if parsed := parse(spec.Event, run.Stdout); parsed != nil && parsed["action"] == hooks.Block {
			return parsed
		}
		// The block's message is the hook's full error output, which the agent and the user read
		message := stderr
		if message == "" {
			message = defaultBlock
		}
		log.Info().Msgf("shell hook exited %d, so it blocks (event=%s command=%s): %s", BlockExit, spec.Event, spec.Written, strs.Head(message,
			stderrLimit))
		return map[string]any{"action": hooks.Block, "message": message}
	}
	if code != 0 {
		log.Warn().Msgf("shell hook exited %d (event=%s command=%s); stderr=%s", code, spec.Event, spec.Written, limited)
	}
	stdout := strings.TrimSpace(run.Stdout)
	parsed := parse(spec.Event, stdout)
	if parsed == nil && closed && code != 0 {
		return failedClosed(spec, fmt.Sprintf("It ended with exit code %d and did not answer.", code))
	}
	if parsed == nil && closed && stdout != "" && !object(stdout) {
		return failedClosed(spec, "Its answer is not a JSON object.")
	}
	return parsed
}

// Whether the text is a JSON object
func object(text string) bool {
	var value map[string]any
	return json.Unmarshal([]byte(text), &value) == nil && value != nil
}

// Message of a block: the first key's text, otherwise the second's, otherwise the default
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

// Block, or modify, in either dialect, or the approval a pre_tool_call answer asks for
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

// The nudge a pre_verify answer sends the agent back with, nil without a message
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

// Context an answer gives the turn, nil without one
func contextOf(data map[string]any) map[string]any {
	if text, ok := data["context"].(string); ok && strings.TrimSpace(text) != "" {
		return map[string]any{"context": text}
	}
	return nil
}

// Veto of the turn in either dialect, otherwise the context a pre_llm_call answer gives it
func preLLMCall(data map[string]any) map[string]any {
	for _, d := range dialects {
		if data[d[0]] == hooks.Block {
			return map[string]any{"action": hooks.Block, "message": blockMessage(data[d[1]], data[d[2]])}
		}
	}
	return contextOf(data)
}

// Directive of what a hook printed, nil when it printed nothing, no JSON or no object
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

// Text an answer puts in place of what a transform point was given, nil when it names none
func replacing(data map[string]any) map[string]any {
	if text, ok := data["replace"].(string); ok {
		return map[string]any{"replace": text}
	}
	return nil
}

// What an answer has the user told as a session closes, nil when it says nothing
func telling(data map[string]any) map[string]any {
	if text, ok := data["message"].(string); ok && strings.TrimSpace(text) != "" {
		return map[string]any{"message": strings.TrimSpace(text)}
	}
	return nil
}

// Model, language and prompt a pre_transcription answer sets, nil when it sets none of them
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

// Word an answer decides with, under action or under decision, in lower case. Empty when it names none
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

// Text of an answer under the first key that holds some, then the second, trimmed
func worded(data map[string]any, first, second string) string {
	text, _ := data[first].(string)
	if strings.TrimSpace(text) == "" {
		text, _ = data[second].(string)
	}
	return strings.TrimSpace(text)
}

// What a pre_gateway_dispatch answer makes of a message of a chat app: dropped with why, its words put in place, or let on as it is; nil
// for one that decides nothing, as a rewrite with no words does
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

// What a post_gateway_admission answer makes of a message let in: taken over, with what the chat is told in place of a reply. nil for one
// that leaves the message to its session
func postAdmission(data map[string]any) map[string]any {
	if verb(data) != hooks.Handled {
		return nil
	}
	return map[string]any{"action": hooks.Handled, "message": worded(data, "reply", "message")}
}

// What a pre_command answer decides of the slash command: a block in either dialect, otherwise a decision as hook folders give it, deny,
// handled or rewrite. nil for one that decides nothing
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

// Directive of what the hook of a slash command decided, nil for nothing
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

// Result the host acts on of a directive, nil for none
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

// Directive as the wire shape a test or a check shows, empty for none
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
