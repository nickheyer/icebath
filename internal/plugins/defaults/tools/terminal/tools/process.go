package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	lex "github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// processSchema builds the process_manage tool schema.
func processSchema() map[string]any {
	return tools.Schema(
		"Poll, wait on, send input to, or kill terminal(background=true) processes. Completed results remain retrievable by session_id when "+
			"resuming their owning conversation (up to 7 days, newest 64 results per profile, rolling output tail). poll: status + new output. "+
			"log: full output, paged. wait: block until exit or timeout (partial output on timeout). write vs submit: submit appends Enter, so use "+
			"it to answer prompts, while write sends raw bytes and no newline. close: EOF stdin. kill: terminate. list: every process in this conversation. "+
			"handoff (subagents only): transfer a running process you started to your parent agent, which then receives its completion; `data` = "+
			"one sentence on its purpose. Subagent-owned processes are otherwise killed when the subagent finishes and their notifications never "+
			"reach the parent.",
		[]string{"action"},
		map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"list", "poll", "log", "wait", "kill", "write", "submit", "close", "handoff"}},
			"session_id": tools.Property("string", "From terminal background output. Any unique prefix works ('4dae' for proc_4dae56ca81f6). Required "+
				"except for 'list'."),
			"data":    tools.Property("string", "Stdin text for write/submit, or the purpose sentence for handoff."),
			"timeout": map[string]any{"type": "integer", "minimum": 1, "description": "Max seconds for 'wait'."},
			"offset":  tools.Property("integer", "Log line offset (default: last 200)."),
			"acknowledge": tools.Property("boolean", "'poll' on an exited process: you handled its result, so skip its notify_on_complete "+
				"turn."),
			"limit": map[string]any{"type": "integer", "minimum": 1, "description": "Max log lines."},
		},
	)
}

// closeViewSchema builds the close_terminal tool schema.
func closeViewSchema() map[string]any {
	return tools.Schema(
		"Hide a background process's live output view in the clients showing it. The process keeps running. Views mirror "+
			"terminal(background=true) runs. This does NOT kill the process: it only drops the view, the output keeps buffering, and the user "+
			"can open the view again. Use it to tidy up when a background process's live output is no longer worth showing. To actually stop "+
			"the process, use process_manage(action='kill') instead.",
		[]string{"process_id"},
		map[string]any{
			"process_id": tools.Property("string", "The background process's session_id (from terminal(background=true) output or "+
				"process_manage(action='list')) whose view should be closed."),
		},
	)
}

// closeView asks every client following a background process to stop showing it, without stopping the process.
func (r *registrant) closeView(_ context.Context, call *tools.Call) string {
	id := ""
	if raw, ok := call.Args["process_id"]; ok && raw != nil {
		id = strings.TrimSpace(fmt.Sprint(raw))
	}
	if id == "" {
		return tools.ErrorResult(errors.New("process_id is required: the background process whose view to close."))
	}
	return tools.JSON(r.host.Jobs.Hide(call.Env.Config, call.SessionID, id))
}

// quietNote is appended to poll or wait results after auto-promoting a quiet process to notify on exit.
const quietNote = "The process is still running and has produced no new output since your last check. icebath has turned on notify_on_complete " +
	"for it: when it exits, a message with its exit code and final output will start a new turn automatically, even after you end this turn. " +
	"Do NOT call process_manage wait or poll on %s again, and do not sleep or loop to wait for it. If you have other work, do it now. " +
	"Otherwise end your turn with a one-line status and report the result when the completion message arrives."

// number returns the named integer argument from args, or nil if absent or non-integral.
func number(args map[string]any, name string) *int {
	if n, ok := config.Whole(args[name]); ok {
		return &n
	}
	return nil
}

// process dispatches process_manage actions for background processes in the current session.
func (r *registrant) process(ctx context.Context, call *tools.Call) string {
	args, env, cfg, jobs := call.Args, call.Env, call.Env.Config, r.host.Jobs
	jobs.Remember(call.SessionID, deliver(env))
	r.host.Bind(cfg, call.SessionID, env.Client)
	action, _ := args["action"].(string)
	id := ""
	if raw, ok := args["session_id"]; ok && raw != nil {
		id = fmt.Sprint(raw)
	}
	if action == "list" {
		call.Starting(ctx)
		reports := nonNil(jobs.List(cfg, call.SessionID, true))
		for _, report := range reports {
			r.redactReport(ctx, call, report)
		}
		return tools.JSON(map[string]any{"processes": reports})
	}
	var run func() *terminal.Report
	data, _ := args["data"].(string)
	// Refusal returned by the stdin safety check, empty if allowed.
	refusal := ""
	allow := func(sent, text, cwd string) bool {
		// Text typed into a process is read with the shell state the process started in.
		carried := ""
		if job := jobs.Get(cfg, call.SessionID, id); job != nil {
			carried = job.Carried
		}
		state := lex.ReadCarried(carried)
		refusal = r.stdinRefusal(ctx, cfg, sent, text, cwd, state, r.typedLock(ctx, cfg, call.SessionID, env.Cwd, cwd, state))
		if refusal == "" {
			call.Starting(ctx)
		}
		return refusal == ""
	}
	switch action {
	case "poll":
		if acknowledged, _ := args["acknowledge"].(bool); acknowledged {
			run = func() *terminal.Report { return jobs.Handled(cfg, call.SessionID, id) }
		} else {
			run = func() *terminal.Report { return jobs.Poll(cfg, call.SessionID, id) }
		}
	case "log":
		limit := 200
		if n := number(args, "limit"); n != nil {
			limit = *n
		}
		run = func() *terminal.Report { return jobs.Log(cfg, call.SessionID, id, number(args, "offset"), limit) }
	case "wait":
		run = func() *terminal.Report {
			return jobs.Wait(ctx, cfg, call.SessionID, id, number(args, "timeout"), env.Yield)
		}
	case "kill":
		run = func() *terminal.Report { return jobs.Kill(ctx, cfg, call.SessionID, id, "process.kill", true) }
	case "write":
		run = func() *terminal.Report { return jobs.Write(cfg, call.SessionID, id, data, allow) }
	case "submit":
		run = func() *terminal.Report { return jobs.Submit(cfg, call.SessionID, id, data, allow) }
	case "close":
		run = func() *terminal.Report { return jobs.EOF(cfg, call.SessionID, id) }
	case "handoff":
		if id == "" {
			return tools.ErrorResult(errors.New("session_id is required for handoff"))
		}
		return tools.JSON(r.handOver(ctx, call, id, data))
	default:
		return tools.ErrorResult(fmt.Errorf("Unknown process action: %s. Use: list, poll, log, wait, kill, write, submit, close, handoff", action))
	}
	if id == "" {
		return tools.ErrorResult(errors.New("session_id is required for " + action))
	}
	// Text sent to a process starts the call once its approval passes. Every other action starts here, after the refusals above, and
	// only for a process the session may act on, since a missing one is answered with nothing done.
	if action != "write" && action != "submit" && jobs.Get(cfg, call.SessionID, id) != nil {
		call.Starting(ctx)
	}
	report := run()
	if refusal != "" {
		return refusal
	}
	if action == "wait" || action == "poll" {
		report = r.quiet(ctx, call, action, id, report)
	} else if j := jobs.Get(cfg, call.SessionID, id); j != nil && cfg.GetBool(terminalconfig.WaitNotify) {
		// Any other action on the process starts its count of quiet checks over.
		jobs.Unquiet(j.ID)
	}
	switch action {
	case "poll", "log", "wait", "kill":
		r.redactReport(ctx, call, report)
	}
	return tools.JSON(report)
}

// maxJudged caps both distinct edit interpretations and resumed command fragments checked per write.
const maxJudged = 256

// unfollowed is returned when untraceable line editing could construct a command targeting icebath.
const unfollowed = "BLOCKED: this text uses line editing that icebath cannot trace completely (such as an unknown key binding, " +
	"an inline editor invocation, or a history recall beyond the tracked window), and the resulting commands reference this runtime's own " +
	"icebath binary, directory, process, service, or package. Nothing was sent. Send the command typed out in full without recall or " +
	"line editing, or run it via the terminal tool."

// recalledActs is returned when a history recall could execute a loaded history line targeting icebath.
const recalledActs = "BLOCKED: this text recalls shell history lines, and a line loaded from the process history file deletes, replaces, " +
	"or stops this runtime's own icebath binary. Nothing was sent. Type the command out in full instead of recalling it."

// overworked is returned when line editing exceeds the simulation budget.
const overworked = "BLOCKED: this text uses more cursor moves, deletions, and history recalls than icebath tracks in a single write, " +
	"so the resulting command cannot be verified. Nothing was sent. Send smaller writes or type each command out in full."

// forgotten is returned when a recall targets history evicted from the tracked input buffer.
const forgotten = "BLOCKED: this text recalls a history line from a process after its input exceeded icebath's tracking buffer, so the " +
	"recalled command cannot be verified. Nothing was sent. Type the full command out instead of recalling it."

// stdinRefusal checks text written to a background process's stdin against hardline, deny, and skill-lock rules.
// Because any interactive process may be or spawn a shell, it simulates line editing, history recall, and terminal line discipline over
// prior input, rejecting unverified writes that reference icebath. carried holds the initial shell state (nil when starting in a fresh
// shell), and lock checks every simulated reading against locked skills (or nil when no skills are locked).
func (r *registrant) stdinRefusal(ctx context.Context, cfg *config.Config, sent, data, cwd string, carried *lex.Carried,
	lock func(text string) string) string {
	if data == "" {
		return ""
	}
	kept, earlier, dropped, forgot := terminal.Earlier(sent)
	if len(earlier) > 0 {
		kept = strings.Join(earlier, "\r") + "\r" + kept
	}
	inputrc, whole := approvals.Inputrc(cfg)
	around := surroundings{completions: approvals.Completions(cfg), inputrc: inputrc, unbound: !whole, dropped: dropped}
	t := typed(kept, data, around)
	refuse := func(message string) string {
		log.Warn().Msg("Blocked stdin write with untraceable line editing")
		return tools.JSON(result{ExitCode: ptr(-1), Error: &message, Status: "blocked", UserSummary: "Blocked text sent to a background process"})
	}
	if t.recalled {
		if forgot {
			return refuse(forgotten)
		}
		// Reject if any loaded history line targets icebath; otherwise feed loaded history into edit simulation.
		history := approvals.History(cfg, cwd, t.historyFiles)
		if history.Acts {
			return refuse(recalledActs)
		}
		around.history, around.named = history.Lines, history.Named
		t = typed(kept, data, around)
	}
	if t.exhausted {
		return refuse(overworked)
	}
	floor := func(text string) *tools.Refusal {
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return r.approvals.Preconfirmed(ctx, approvals.Context{Config: cfg, Carried: carried}, text, cwd, false).Refusal
	}
	// Strip prior context lines that now trigger rules (e.g., newly added deny rules), compacting inert runs into ':'.
	stale := false
	compacted := map[string][]string{}
	judge := func(lines []string, from int) *tools.Refusal {
		key := strings.Join(lines[:from], "\n")
		context, ok := compacted[key]
		if !ok {
			for _, line := range lines[:from] {
				switch {
				case !approvals.Inert(line):
					context = append(context, line)
				case len(context) == 0 || context[len(context)-1] != ":":
					context = append(context, ":")
				}
			}
			compacted[key] = context
		}
		lines, from = slices.Concat(context, lines[from:]), len(context)
		refusal := floor(strings.Join(lines, "\n"))
		if refusal != nil && from > 0 && floor(strings.Join(lines[:from], "\n")) != nil {
			stale = true
			refusal = floor(strings.Join(lines[from:], "\n"))
		}
		return refusal
	}
	blocked := func(refusal *tools.Refusal) string {
		log.Warn().Str("outcome", refusal.Outcome).Msg("Blocked text sent to a background process")
		return tools.JSON(result{ExitCode: ptr(-1), Error: &refusal.Message, Status: "blocked", UserSummary: refusal.Summary})
	}
	// locked checks one simulated reading of typed input against the skill lock, including prior lines that set cwd and variables.
	// Drops prior lines that themselves trigger a refusal (e.g. a newly locked skill) so stale history does not block subsequent input.
	locked := func(lines []string, from int) string {
		if lock == nil {
			return ""
		}
		from = min(from, len(lines))
		refusal := lock(strings.Join(lines, "\n"))
		if refusal != "" && from > 0 && lock(strings.Join(lines[:from], "\n")) != "" {
			refusal = lock(strings.Join(lines[from:], "\n"))
		}
		return refusal
	}
	lockBlocked := func(refusal string) string {
		log.Warn().Msg("Blocked text sent to a background process: write to a locked skill")
		message := "Blocked: " + refusal
		return tools.JSON(result{ExitCode: ptr(-1), Error: &message, Status: "blocked", UserSummary: "Blocked write to a locked skill"})
	}
	readings := []sequence{{lines: t.lines, from: t.from}, {lines: t.plain, from: t.plainFrom}}
	readings = append(readings, t.others...)
	// Skip interpretations that only execute unchanged loaded history after inert lines (already checked above).
	loaded := map[string]bool{}
	for _, line := range around.history {
		loaded[line] = true
	}
	inert := map[string]bool{}
	recalledOnly := func(reading sequence) bool {
		if len(loaded) == 0 || !slices.ContainsFunc(reading.lines[reading.from:], func(line string) bool { return loaded[line] }) {
			return false
		}
		context := strings.Join(reading.lines[:reading.from], "\n")
		if _, ok := inert[context]; !ok {
			inert[context] = approvals.Inert(context)
		}
		return inert[context] && !slices.ContainsFunc(reading.lines[reading.from:], func(line string) bool {
			return strings.TrimSpace(line) != "" && !loaded[line]
		})
	}
	var texts []string
	all := []string{printable(data)}
	judged, overflow := 0, false
	seen := map[string]bool{}
	for _, reading := range readings {
		whole := strings.Join(reading.lines, "\n")
		if seen[whole] {
			continue
		}
		seen[whole] = true
		if recalledOnly(reading) {
			continue
		}
		fresh := reading.lines[min(reading.from, len(reading.lines)):]
		all = append(all, fresh...)
		if judged >= maxJudged {
			overflow = true
			texts = append(texts, fresh...)
			continue
		}
		judged++
		if refusal := judge(reading.lines, reading.from); refusal != nil {
			return blocked(refusal)
		}
		if refusal := locked(reading.lines, reading.from); refusal != "" {
			return lockBlocked(refusal)
		}
	}
	// Check substrings after inner command boundaries in case a foreground program consumed the line prefix.
	resumed := 0
	for _, reading := range readings {
		if recalledOnly(reading) {
			// Recalled history lines go straight to the shell, not through a foreground reader.
			continue
		}
		for i := reading.from; i < len(reading.lines); i++ {
			for _, rest := range approvals.Resumes(reading.lines[i]) {
				lines := slices.Clone(reading.lines)
				lines[i] = rest
				whole := strings.Join(lines, "\n")
				if seen[whole] {
					continue
				}
				seen[whole] = true
				all = append(all, rest)
				if resumed >= maxJudged {
					overflow = true
					texts = append(texts, rest)
					continue
				}
				resumed++
				if refusal := judge(lines, reading.from); refusal != nil {
					return blocked(refusal)
				}
				if refusal := locked(lines, reading.from); refusal != "" {
					return lockBlocked(refusal)
				}
			}
		}
	}
	// Fall back to runtime-name scanning for lost, tainted, overflowed, or out-of-window interpretations.
	named := func(cut bool, texts ...string) bool { return approvals.NamesRuntime(cfg, cwd, cut, texts...) }
	switch {
	case t.lost && named(true, all...):
	case (t.tainted || stale) && named(false, all...):
	case overflow && named(false, texts...):
	case t.beyond && named(true, printable(data)):
	default:
		return ""
	}
	return refuse(unfollowed)
}

// printable replaces control characters in text with spaces.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
}

// maxHandoffs is the maximum number of background processes a subagent can transfer to its parent.
const maxHandoffs = 3

// handOver transfers a running subagent process to the delegating parent agent, invoking Starting right before transfer.
func (r *registrant) handOver(ctx context.Context, call *tools.Call, id, note string) map[string]any {
	child := call.Env.Delegated
	if child == nil || child.Parent == "" {
		return map[string]any{"error": "handoff is only available to a running subagent with a live parent, and you are not one."}
	}
	if note = strings.TrimSpace(note); note == "" {
		return map[string]any{"error": "handoff requires `data`: one sentence explaining the process purpose and what the parent should do with its result."}
	}
	j := r.host.Jobs.Get(call.Env.Config, call.SessionID, id)
	if j == nil || j.Session != call.SessionID || j.Exited() {
		return map[string]any{"error": fmt.Sprintf("cannot hand off %s: not a running process you own (already exited? read its result with poll/log and "+
			"report it instead).", id)}
	}
	if child.Handoffs() >= maxHandoffs {
		return map[string]any{"error": fmt.Sprintf("handoff cap reached (%d per subagent). Wait on or kill the rest yourself.", maxHandoffs)}
	}
	call.Starting(ctx)
	if r.host.Jobs.Transfer(call.Env.Config, call.SessionID, j.ID, child.Parent, child.Notify, note) == nil {
		return map[string]any{"error": fmt.Sprintf("cannot hand off %s: not a running process you own (already exited? read its result with poll/log and "+
			"report it instead).", id)}
	}
	child.Handoff(j.ID, j.Command, note)
	return map[string]any{"status": "handed_off", "session_id": j.ID, "command": terminal.RedactCommand(call.Env.Config, j.Command, false),
		"note": "Your parent now owns this process and will receive its completion, and you will not. Mention the handoff in your final answer."}
}

// redactReport runs output through transform_terminal_output hooks and redacts secrets from output and command.
func (r *registrant) redactReport(ctx context.Context, call *tools.Call, report *terminal.Report) {
	cfg := call.Env.Config
	job := r.host.Jobs.Get(cfg, call.SessionID, report.SessionID)
	for _, output := range []*string{report.Output, report.OutputPreview} {
		if output != nil {
			*output = r.host.Jobs.Transform(ctx, cfg, job, *output, report.Command, report.ExitCode, call.ToolCallID)
			*output = terminal.Redact(cfg, *output, report.Command, false)
		}
	}
	report.Command = terminal.RedactCommand(cfg, report.Command, false)
}

func nonNil(reports []*terminal.Report) []*terminal.Report {
	if reports == nil {
		return []*terminal.Report{}
	}
	return reports
}

// quiet enables completion notifications when a running process is polled or waited on twice with no new output.
func (r *registrant) quiet(ctx context.Context, call *tools.Call, action, id string, report *terminal.Report) *terminal.Report {
	cfg, jobs := call.Env.Config, r.host.Jobs
	if !cfg.GetBool(terminalconfig.WaitNotify) {
		return report
	}
	j := jobs.Get(cfg, call.SessionID, id)
	if j == nil {
		return report
	}
	running := action == "wait" && report.Status == "timeout" || action == "poll" && report.Status == "running"
	if !running {
		if report.Status != "interrupted" {
			jobs.Unquiet(j.ID)
		}
		return report
	}
	if j.Exited() || !jobs.Quiet(j) || call.Env.Notify == nil || !jobs.Allowed(cfg) || j.Session != call.SessionID {
		return report
	}
	if !j.Notifies() && !jobs.Promote(j) {
		jobs.Unquiet(j.ID)
		if action == "poll" {
			return jobs.Poll(cfg, call.SessionID, id)
		}
		return jobs.Wait(ctx, cfg, call.SessionID, id, ptr(5), call.Env.Yield)
	}
	note := fmt.Sprintf(quietNote, j.ID)
	report.Notify = true
	if action == "wait" {
		clamp := ""
		if strings.HasPrefix(report.TimeoutNote, "Requested wait") {
			clamp = strings.SplitN(report.TimeoutNote, ". Wait window", 2)[0] + ". "
		}
		report.TimeoutNote = clamp + note
	} else {
		report.Note = note
	}
	return report
}
