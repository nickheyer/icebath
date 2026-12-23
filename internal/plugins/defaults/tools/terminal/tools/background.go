package tools

import (
	"cmp"
	"context"
	"fmt"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// silentHint warns when a background process has notify=false.
const silentHint = "background=true without notify=true means this process runs SILENTLY: you will not be notified when it exits. If this is a " +
	"bounded task (test suite, build, CI poller, deploy, anything with a defined end), you almost certainly wanted notify=true so the system " +
	"pings you on exit. Re-launch with notify=true, or call process_manage(action='poll') / process_manage(action='wait') yourself to learn " +
	"the outcome. Only ignore this hint for genuine long-lived processes that never exit (servers, watchers, daemons)."

// ciPollerHint warns against custom CI polling loops that fail silently.
const ciPollerHint = "This looks like a homebrewed CI poller built from `gh pr view --json statusCheckRollup` and/or `gh pr checks | jq`. That " +
	"shape fails silently again and again in real CI loops: stdout buffering kills output capture, jq null-key edge cases silently exit the " +
	"loop, conclusion-vs-status field confusion exits early with bogus all-green verdicts, TTY-only summary banners never appear when piped. " +
	"Use one of the two canonical shapes instead: the exit-code-driven `gh pr checks $PR >/dev/null` (rc 0 = green, 8 = pending, otherwise fail) " +
	"for exit-on-first-fail behavior, or the column-2 awk-on-tabs poller (`awk -F\"\\t\" \"$2==\\\"pending\\\"\"`) for sharded matrices. Or " +
	"run `gh pr checks $PR --watch --fail-fast` to let gh itself wait and exit non-zero on the first failing check (see its exit codes in " +
	"`gh pr checks --help`). If you must roll a custom loop with rich structured output, write each tick to a known file " +
	"(`tee -a $TMPDIR/ci.log`) and rely on `process_manage(action='log')` to read THAT file. Do not rely on background-process stdout " +
	"capture for line-buffered shell loops."

// autoNote informs the model that a trailing '&' command was auto-backgrounded.
const autoNote = "Ran in the background (trailing '&' converted to background=true), and Icebath is tracking the process. Do NOT re-run it. Use " +
	"process_manage (poll/log/wait/kill, session_id above) to check it."

// unsupportedNote informs the model when async completion notifications are unavailable.
const unsupportedNote = "notify_on_complete / watch_patterns are unavailable in this session because async completion notifications are not " +
	"supported or are disabled in settings. The process is running in the background; retrieve its result with " +
	"process_manage(action='poll') or process_manage(action='wait')."

// background launches command as a tracked background process and configures completion notifications. carried holds the initial shell
// state used to inspect text later written to the process's stdin.
func (r *registrant) background(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string, notify bool,
	watch []string, note string, ptyOff, auto bool, carried string) string {
	cfg := call.Env.Config
	send := deliver(call.Env)
	out := result{Output: "Background process started", ExitCode: ptr(0), Persist: req.persist, Approval: note}
	asked := notify || len(watch) > 0
	if asked && (send == nil || !r.host.Jobs.Allowed(cfg)) {
		out.Notify, out.NotifyUnsupported = ptr(false), unsupportedNote
		log.Info().Msg("background proc async delivery unsupported on this session, notify flags disabled")
		notify, watch = false, nil
	}
	if notify && len(watch) > 0 {
		out.WatchIgnored = "watch_patterns ignored because notify_on_complete=True. These two flags produce duplicate notifications when combined"
		log.Warn().Str("note", out.WatchIgnored).Msg("background proc flag conflict")
		watch = nil
	}
	// A background command is given no sudo password, so its sudo could only fail under a hold that keeps commands from gaining root.
	if _, held := r.sudoHeld(ctx, call, lease, command, nil); held != "" {
		call.Refused = true
		return failure(held, 1, "")
	}
	begin(ctx, call, lease)
	job, err := r.host.Jobs.Spawn(ctx, terminal.Launch{
		Config:      cfg,
		Session:     call.SessionID,
		Command:     command,
		Cwd:         lease.Folder(req.workdir),
		Env:         lease.Env,
		Pty:         req.pty && !ptyOff,
		Persist:     req.persist,
		Deliver:     send,
		Notify:      notify,
		Patterns:    watch,
		Vars:        tools.SessionVars(call),
		Task:        cmp.Or(hooks.TurnOf(ctx).Task, call.SessionID),
		DataUse:     hooks.TurnOf(ctx).DataUse,
		Call:        call.ToolCallID,
		Attribution: attribution(call.Env.Delegated),
		// A working folder the model named is refused, never swapped for a parent.
		CwdFallback: req.workdir == "",
		Carried:     carried,
	})
	if err != nil {
		return failure(terminal.RedactError(fmt.Sprintf("Failed to start background process: %s", err)), -1, "")
	}
	out.SessionID, out.Pid = job.ID, job.Pid
	if fallback := job.Fallback(); fallback != nil {
		out.CwdFallback = fallbackNote(fallback)
	}
	if ptyOff {
		out.PtyNote = ptyOffNote
	}
	switch {
	case auto:
		out.AutoBackgrounded = autoNote
	case !asked:
		out.Hint = silentHint
	}
	if ciPoller(command) {
		if out.Hint != "" {
			out.Hint += "\n\n" + ciPollerHint
		} else {
			out.Hint = ciPollerHint
		}
	}
	switch {
	case notify:
		out.Notify = ptr(true)
		if req.heartbeat != 0 {
			out.HeartbeatSeconds = r.host.Jobs.Heartbeat(job, req.heartbeat)
		}
	case req.heartbeat != 0:
		out.HeartbeatIgnored = "heartbeat needs notify=true delivery, which this session cannot receive"
	}
	if len(watch) > 0 {
		out.WatchPatterns = watch
	}
	return tools.JSON(out)
}

// attributedGoal caps the subagent task description length included in attribution lines.
const attributedGoal = 120

// attribution formats a summary of the delegating subagent and its task, or "" for top-level sessions.
func attribution(delegated *tools.Delegated) string {
	if delegated == nil {
		return ""
	}
	line := "Started by subagent " + delegated.ID
	if delegated.Delegation != "" {
		line += " of delegation " + delegated.Delegation
	}
	line += "."
	if goal := strs.Fit(strs.Line(delegated.Goal), attributedGoal, "..."); goal != "" {
		line += " Task: \"" + goal + "\""
	}
	return line
}
