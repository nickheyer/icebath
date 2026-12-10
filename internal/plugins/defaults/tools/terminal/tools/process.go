package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

var processSchema = tools.Schema(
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
		"limit":   map[string]any{"type": "integer", "minimum": 1, "description": "Max log lines."},
	},
)

// What a wait or poll on a quiet process adds once its completion notice is turned on
const quietNote = "The process is still running and has printed nothing new since your last check. icebath has turned on notify_on_complete " +
	"for it: when it exits, a message with its exit code and final output starts a new turn automatically, even after you end this turn. Do " +
	"NOT call process_manage wait or poll on %s again, and do not sleep or loop to wait for it. If you have other work, do it now. Otherwise end " +
	"your turn with a one-line status and report the result when the completion message arrives."

// Optional whole number argument
func number(args map[string]any, name string) *int {
	if n, ok := config.Whole(args[name]); ok {
		return &n
	}
	return nil
}

// Polls, waits on, reads, writes to and kills background processes of the session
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
		reports := nonNil(jobs.List(cfg, call.SessionID, true))
		for _, report := range reports {
			r.redactReport(ctx, call, report)
		}
		return tools.JSON(map[string]any{"processes": reports})
	}
	var run func() *terminal.Report
	data, _ := args["data"].(string)
	// What the floor said of text sent to the process's stdin, empty when it let the text go
	refusal := ""
	allow := func(sent, text, cwd string) bool {
		refusal = r.stdinRefusal(ctx, cfg, sent, text, cwd)
		return refusal == ""
	}
	switch action {
	case "poll":
		run = func() *terminal.Report { return jobs.Poll(cfg, call.SessionID, id) }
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
		return tools.JSON(r.handOver(call, id, data))
	default:
		return tools.ErrorResult(fmt.Errorf("Unknown process action: %s. Use: list, poll, log, wait, kill, write, submit, close, handoff", action))
	}
	if id == "" {
		return tools.ErrorResult(errors.New("session_id is required for " + action))
	}
	report := run()
	if refusal != "" {
		return refusal
	}
	if action == "wait" || action == "poll" {
		report = r.quiet(ctx, call, action, id, report)
	}
	switch action {
	case "poll", "log", "wait", "kill":
		r.redactReport(ctx, call, report)
	}
	return tools.JSON(report)
}

// Most readings of one write the floor reads whole after the lines each ran before, and most starts of a line a program reading the terminal
// may eat, past which the rest are read for names of the program alone
const maxJudged = 256

// What a write is refused with when line editing icebath can't follow may make a line that names the program
const unfollowed = "BLOCKED: this text uses line editing icebath can't follow to the end, such as a key bound to something it can't read, " +
	"an editor a line opens or a line recalled from further back than it reads, and the lines it may run name this runtime's own icebath " +
	"program, its folder, its process, its service or its package. It was not sent. Send the command typed out in full, with nothing " +
	"recalled or edited, or run it with the terminal tool."

// What a write is refused with when a line of the history the process loaded, run as it is by a recall, acts on the program
const recalledActs = "BLOCKED: this text recalls lines of a shell's history, and a line the process may have loaded from its history file " +
	"deletes, replaces or stops this runtime's own icebath program. It was not sent. Type the command you mean out in full instead of " +
	"recalling it."

// What a write is refused with when following its line editing takes more work than icebath gives one text
const overworked = "BLOCKED: this text edits its lines with more cursor moves, deletes and recalls than icebath follows in one write, " +
	"so icebath can't tell what would run, and it was not sent. Send it in smaller writes, or type each command out in full."

// What a recall is refused with in a process sent more text than icebath keeps of it
const forgotten = "BLOCKED: this text recalls a line from the history of a process that was sent more text than icebath keeps, so icebath " +
	"can't tell which line would run, and it was not sent. Type the whole command out instead of recalling it."

// Refusal of text sent to a background process when the rules no answer lets through refuse it as a command, or when the floor can't read
// it whole. Whatever the process is, python, node, sqlite3, ssh or an editor among them, it may be a shell or start one, so the text meets
// the floor a command of the terminal meets. The floor reads it after the text sent before and the lines of it let go of, from the folder
// the process started in, as every line editor the process may have leaves the lines, each reading after the lines it ran itself: each
// reading of a key the editors differ on, vi mode, the bindings of the inputrc and of bind lines, each line a recall, search, completion,
// history expansion, fc or undo may bring, the lines of the history the process may have loaded, and the lines of a terminal's own line
// discipline. A line may reach the shell with its start eaten by a program that read the terminal before it, so each command it holds is
// read from where it starts too. When a reading can't be followed, or the lines before may have run as something else, a write whose lines
// name the program in any spelling the floor knows is refused. Only a process of this machine takes text on its stdin. Empty when it may be
// sent
func (r *registrant) stdinRefusal(ctx context.Context, cfg *config.Config, sent, data, cwd string) string {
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
		log.Warn().Msg("Blocked text sent to a background process whose line editing icebath can't follow")
		return tools.JSON(result{ExitCode: ptr(-1), Error: &message, Status: "blocked", UserSummary: "Blocked text sent to a background process"})
	}
	if t.recalled {
		if forgot {
			return refuse(forgotten)
		}
		// The lines of the history the process may have loaded: one that acts on the program as it is is refused, and the rest come back
		// by a recall, each read with the keys after it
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
		return r.approvals.Preconfirmed(ctx, approvals.Context{Config: cfg}, text, cwd, false).Refusal
	}
	// Lines sent before that the rules refuse only since they went, such as under a deny rule added later, leave the floor the lines this
	// text reaches, read without them. Of the lines sent before, each run of lines that changes nothing a later command reads is read as one
	// command that does nothing, which still tells the floor something ran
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
	readings := []sequence{{lines: t.lines, from: t.from}, {lines: t.plain, from: t.plainFrom}}
	readings = append(readings, t.others...)
	// A reading that only runs lines of the loaded history as they are, after lines that change nothing a later command reads, runs what
	// the history's own check above read already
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
	}
	// A program reading the terminal, a pager, an editor or a read -n, may eat the start of a line, so the shell runs it from any command
	// it holds
	resumed := 0
	for _, reading := range readings {
		if recalledOnly(reading) {
			// A recalled line reaches the shell from its history, never through the terminal a program reads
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
			}
		}
	}
	// What the floor can't be sure it read in the right place is read for names of the program: every line of a lost reading, for any whole
	// name in it as an edit it can't follow may cut it down to one; every line after lines the rules refuse now or of a process that may
	// have changed; the lines of the readings past those it judges; and the text itself when a recall may have reached a line of the history
	// past those it was given, which the text's own keys edited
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

// The text with its control characters as blanks, as the words it types
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
}

// Background processes one subagent may hand over before it must wait on or kill the rest
const maxHandoffs = 3

// Gives a running process of a subagent's session to the agent that delegated to it, which hears of its end from then on
func (r *registrant) handOver(call *tools.Call, id, note string) map[string]any {
	child := call.Env.Delegated
	if child == nil || child.Parent == "" {
		return map[string]any{"error": "handoff is only available to a running subagent with a live parent, and you are not one."}
	}
	if note = strings.TrimSpace(note); note == "" {
		return map[string]any{"error": "handoff requires `data`: one sentence saying what the process is for and what the parent should do with its result."}
	}
	j := r.host.Jobs.Get(call.Env.Config, call.SessionID, id)
	if j == nil || j.Session != call.SessionID || j.Exited() {
		return map[string]any{"error": fmt.Sprintf("cannot hand off %s: not a running process you own (already exited? read its result with poll/log and "+
			"report it instead).", id)}
	}
	if child.Handoffs() >= maxHandoffs {
		return map[string]any{"error": fmt.Sprintf("handoff cap reached (%d per subagent). Wait on or kill the rest yourself.", maxHandoffs)}
	}
	if r.host.Jobs.Transfer(call.Env.Config, call.SessionID, j.ID, child.Parent, child.Notify, note) == nil {
		return map[string]any{"error": fmt.Sprintf("cannot hand off %s: not a running process you own (already exited? read its result with poll/log and "+
			"report it instead).", id)}
	}
	child.Handoff(j.ID, j.Command, note)
	return map[string]any{"status": "handed_off", "session_id": j.ID, "command": terminal.RedactCommand(call.Env.Config, j.Command, false),
		"note": "Your parent now owns this process and will receive its completion, and you will not. Mention the handoff in your final answer."}
}

// Hands the output a report gives the model through the transform_terminal_output hooks, its exit code nil while the process runs, then
// masks the secrets of the output and the command, as the profile hides them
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

// Turns on the completion notice of a running process waited on or polled twice in a row with nothing new, telling the model to stop
// waiting on it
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
