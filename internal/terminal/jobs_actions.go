package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Delay before checking for surviving processes after sending kill signals.
const killSettle = time.Second

// Grace period for the leader process to handle SIGTERM before signaling descendants.
const leaderHeadStart = 200 * time.Millisecond

// Explanatory note attached to jobs launched via wsl.exe.
const wslNote = "Spawned via a wsl[.exe] launcher: the recorded host PID is the short-lived launcher, not the Linux-side workers. Inspect " +
	"them with `wsl -e ps` / `wsl --list --running` from the host."

// Report describes background job status, output, and metadata for process_manage and UI views.
type Report struct {
	Status            string   `json:"status,omitempty"`
	SessionID         string   `json:"session_id,omitempty"`
	Command           string   `json:"command,omitempty"`
	Error             string   `json:"error,omitempty"`
	Cwd               string   `json:"cwd,omitempty"`
	Pid               int      `json:"pid,omitempty"`
	Owner             string   `json:"owner_session,omitempty"`
	StartedAt         string   `json:"started_at,omitempty"`
	Uptime            *int     `json:"uptime_seconds,omitempty"`
	ExitCode          *int     `json:"exit_code,omitempty"`
	CompletionReason  string   `json:"completion_reason,omitempty"`
	TerminationSource string   `json:"termination_source,omitempty"`
	ExitedAt          string   `json:"exited_at,omitempty"`
	Output            *string  `json:"output,omitempty"`
	OutputPreview     *string  `json:"output_preview,omitempty"`
	OutputCut         int      `json:"output_cut,omitempty"`
	TotalLines        *int     `json:"total_lines,omitempty"`
	Showing           string   `json:"showing,omitempty"`
	BytesWritten      *int     `json:"bytes_written,omitempty"`
	Message           string   `json:"message,omitempty"`
	ProcessRunning    bool     `json:"process_running,omitempty"`
	Survivors         []int    `json:"survivors,omitempty"`
	ScopeStopFailed   string   `json:"scope_stop_failed,omitempty"`
	Notify            bool     `json:"notify_on_complete,omitempty"`
	Persist           bool     `json:"persist_on_release,omitempty"`
	WatchPatterns     []string `json:"watch_patterns,omitempty"`
	WatchHit          *bool    `json:"watch_hit,omitempty"`
	Wsl               bool     `json:"wsl_chain,omitempty"`
	WslNote           string   `json:"wsl_note,omitempty"`
	Detached          bool     `json:"detached,omitempty"`
	// Listed because it belongs to the caller's conversation (a subagent's or the delegating agent's process), not its own session.
	SessionScoped bool   `json:"session_scoped,omitempty"`
	Closed        string `json:"closed,omitempty"`
	Note          string `json:"note,omitempty"`
	TimeoutNote   string `json:"timeout_note,omitempty"`
}

func ptr[T any](v T) *T { return &v }

func notFound(id string) *Report {
	return &Report{Status: "not_found", Error: "No background process found with ID " + id + "."}
}

// headLocked builds a summary Report with status under j.mu.
func (j *Job) headLocked() *Report {
	status := "running"
	if j.exited {
		status = "exited"
	}
	return &Report{SessionID: j.ID, Command: j.Command, Status: status}
}

func (j *Job) exitLocked(report *Report) {
	report.ExitCode = j.code
	report.CompletionReason = j.reason
	report.TerminationSource = j.source
}

// snapshotLocked builds an exit Report with exit metadata and completion output under j.mu.
func (j *Job) snapshotLocked(status string) *Report {
	report := &Report{Status: status, Command: j.Command}
	j.exitLocked(report)
	output, cut := j.completionLocked()
	report.Output, report.OutputCut = &output, cut
	return report
}

func uptime(j *Job) *int {
	return ptr(int(time.Since(j.StartedAt).Seconds()))
}

// Poll returns the current status and recent output preview for job id. It is read-only: seeing the exit does not count as reading the
// result, so the completion notice still goes out.
func (r *Jobs) Poll(cfg *config.Config, session, id string) *Report {
	return r.poll(cfg, session, id, false)
}

// Handled polls job id like Poll and, once the job has exited, records that its result was handled, so its completion notice does not
// start another turn.
func (r *Jobs) Handled(cfg *config.Config, session, id string) *Report {
	return r.poll(cfg, session, id, true)
}

func (r *Jobs) poll(cfg *config.Config, session, id string, acknowledge bool) *Report {
	j := r.Get(cfg, session, id)
	if j == nil || r.uncollectedGone(j) {
		return notFound(id)
	}
	r.reconcile(j, true)
	// Read the preview under the lock the reader appends and exits under, so the finalizing check describes the output returned.
	j.mu.Lock()
	preview := j.tailNoted(1000)
	exited, finalizing := j.exited, j.finalizing()
	report := j.headLocked()
	if exited {
		j.exitLocked(report)
	}
	if len(j.patterns) > 0 && !j.watchOff {
		report.WatchPatterns, report.WatchHit = slices.Clone(j.patterns), ptr(j.watchHits > 0)
	}
	j.mu.Unlock()
	// A preview taken before the reader's final drain is partial and never stands for the completion.
	if exited && !finalizing {
		r.observe(j.ID)
		if acknowledge {
			r.consume(j.ID)
		}
	}
	report.Pid, report.Uptime, report.OutputPreview = j.Pid, uptime(j), &preview
	if j.Detached && j.outputLog == "" {
		report.Detached = true
		report.Note = "Process recovered after restart; prior output history is unavailable"
	}
	return report
}

// Waiting reports whether a goal parked on job id should stay parked: the job still runs and, when it watches for patterns, none has
// matched yet, since a long-lived watcher releases the goal on its trigger rather than on its exit. An unknown, exited or already
// triggered job is not waited on, so a stale wait never wedges the goal.
func (r *Jobs) Waiting(cfg *config.Config, session, id string) bool {
	j := r.Get(cfg, session, id)
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.exited && !(len(j.patterns) > 0 && !j.watchOff && j.watchHits > 0)
}

// Unread returns the finished jobs of session with completion notices whose result nobody read: no wait, log, kill or acknowledged poll,
// and no poll that saw the exit. A subagent's process notices never reach its parent, so the parent learns of these from its result.
func (r *Jobs) Unread(session string) []View {
	r.mu.Lock()
	var jobs []*Job
	for _, j := range ordered(r.finished, func(j *Job) int64 { return j.finSeq }) {
		if j.Session == session {
			jobs = append(jobs, j)
		}
	}
	r.mu.Unlock()
	var views []View
	for _, j := range jobs {
		j.mu.Lock()
		unread := j.notify && j.code != nil
		j.mu.Unlock()
		if unread && !r.read(j.ID) {
			views = append(views, r.view(j))
		}
	}
	return views
}

// Log returns lines of job output (trailing limit lines when offset is nil, or limit lines from offset).
func (r *Jobs) Log(cfg *config.Config, session, id string, offset *int, limit int) *Report {
	j := r.Get(cfg, session, id)
	if j == nil {
		return notFound(id)
	}
	j.mu.Lock()
	full := safetext.StripANSI(j.output)
	exited, finalizing := j.exited, j.finalizing()
	report := j.headLocked()
	j.mu.Unlock()
	lines := splitLines(full)
	total := len(lines)
	var selected []string
	observed := false
	if offset == nil && limit > 0 {
		selected = lines[max(total-limit, 0):]
		observed = len(selected) > 0 || total == 0
	} else {
		from := 0
		if offset != nil {
			from = *offset
		}
		start, stop := slice(from, from+limit, total)
		selected = lines[start:stop]
		observed = total == 0 || len(selected) > 0 && stop == total
	}
	report.Output, report.TotalLines, report.Showing = ptr(strings.Join(selected, "\n")), &total, fmt.Sprintf("%d lines", len(selected))
	if exited && observed && !finalizing {
		r.consume(j.ID)
	}
	return report
}

// splitLines splits s into normalized lines, omitting a trailing empty line.
func splitLines(s string) []string {
	if s == "" {
		return []string{}
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// slice clamps [start, stop) to [0, n), resolving negative indices from the end.
func slice(start, stop, n int) (int, int) {
	norm := func(i int) int {
		if i < 0 {
			i = max(i+n, 0)
		}
		return min(i, n)
	}
	a, b := norm(start), norm(stop)
	return a, max(a, b)
}

// Wait blocks until the job exits, the timeout expires, ctx is canceled, or interrupted reports a new user message.
func (r *Jobs) Wait(ctx context.Context, cfg *config.Config, session, id string, timeout *int, interrupted func() bool) *Report {
	limit := cfg.GetDuration(terminalconfig.Timeout)
	if timeout != nil && *timeout <= 0 {
		return &Report{Status: "error", Error: fmt.Sprintf("timeout must be positive (got %d)", *timeout)}
	}
	note, effective := "", limit
	if timeout != nil {
		effective = time.Duration(*timeout) * time.Second
		if effective > limit {
			effective = limit
			note = fmt.Sprintf("Requested wait of %ds was clamped to configured limit of %gs", *timeout, limit.Seconds())
		}
	}
	j := r.Get(cfg, session, id)
	if j == nil {
		return notFound(id)
	}
	deadline := time.Now().Add(effective)
	for time.Now().Before(deadline) {
		if j = r.refresh(j); j == nil {
			return notFound(id)
		}
		r.reconcile(j, true)
		var report *Report
		j.mu.Lock()
		exited := j.exited && !j.finalizing()
		if exited {
			report = j.snapshotLocked("exited")
		}
		tail := j.tailNoted(1000)
		j.mu.Unlock()
		switch {
		case exited:
			r.consume(j.ID)
		case ctx.Err() != nil:
			report = &Report{Status: "interrupted", Command: j.Command, Output: &tail, Note: "Wait interrupted by a new user message"}
		case interrupted != nil && interrupted():
			report = &Report{Status: "interrupted", Command: j.Command, Output: &tail, ProcessRunning: true,
				Note: "Wait released by a new user message. The process is still running and you will be notified on exit. Respond to the " +
					"user now."}
		}
		if report != nil {
			report.TimeoutNote = note
			return report
		}
		j.completed.wait(min(time.Second, time.Until(deadline)))
	}
	j.mu.Lock()
	tail := j.tailNoted(1000)
	notify := j.notify
	j.mu.Unlock()
	base := fmt.Sprintf("Wait window of %gs elapsed. The process is still running. This is not an error. Uptime: %ds.", effective.Seconds(), *uptime(j))
	if notify {
		base += " notify_on_complete is set: you will be notified on exit, so do more work instead of waiting again."
	} else {
		base += " Poll again later or use terminal(background=true, notify=true) next time for automatic notification."
	}
	if note != "" {
		base = note + ". " + base
	}
	return &Report{Status: "timeout", Command: j.Command, Output: &tail, ProcessRunning: true, TimeoutNote: base}
}

// Kill terminates job id and its process tree, returning captured output.
func (r *Jobs) Kill(ctx context.Context, cfg *config.Config, session, id, source string, consume bool) *Report {
	j := r.Get(cfg, session, id)
	if j == nil {
		return notFound(id)
	}
	return r.kill(ctx, j, id, source, consume, true)
}

// kill terminates j and its process tree. Sweeps call it on the jobs they hold, which a lookup by ID could no longer find once the
// profile's hosted setting changed. asks is set for a kill somebody asked for, which may raise a question on a computer whose owner
// allows each piece of work; a sweep never does.
func (r *Jobs) kill(ctx context.Context, j *Job, id, source string, consume, asks bool) *Report {
	source = cmp.Or(source, "process.kill")
	if j.Exited() {
		stopped := r.stopScope(j)
		j.mu.Lock()
		report := j.snapshotLocked("already_exited")
		finalizing := j.finalizing()
		j.mu.Unlock()
		if !stopped {
			report.ScopeStopFailed = j.unit
		}
		if consume && !finalizing {
			r.consume(j.ID)
		}
		return report
	}
	if early := r.signal(ctx, j, id, consume, asks); early != nil {
		return early
	}
	stopped := r.stopScope(j)
	j.mu.Lock()
	raced := j.exited
	j.mu.Unlock()
	if !raced {
		if survivors := r.survivors(j); len(survivors) > 0 {
			alive := strings.Trim(strings.Join(strings.Fields(fmt.Sprint(survivors)), ", "), "[]")
			log.Warn().
				Msgf("Kill incomplete for %s: %d process(es) still alive (%s)", j.ID, len(survivors), alive)
			return &Report{Status: "error", Error: fmt.Sprintf("Background process %s was not fully stopped; surviving PIDs: %s.", j.ID, alive),
				SessionID: j.ID, Survivors: survivors, ProcessRunning: true}
		}
	}
	if !stopped {
		log.Warn().Msgf("Kill incomplete for %s: systemd scope %s did not stop", j.ID, j.unit)
		return &Report{Status: "error", Error: fmt.Sprintf("Background process %s was not fully stopped because systemd scope %s failed to stop.", j.ID, j.unit), SessionID: j.ID,
			ScopeStopFailed: j.unit, ProcessRunning: !j.Exited()}
	}
	// Flush any buffered scrubber output into the kill receipt before marking the job exited.
	j.mu.Lock()
	j.appendLocked("", true)
	output, cut := j.completionLocked()
	if consume {
		r.consume(j.ID)
	}
	j.exited, j.code, j.reason, j.source = true, ptr(-15), "killed", source
	j.stirLocked()
	report := &Report{Status: "killed", SessionID: j.ID, CompletionReason: j.reason, TerminationSource: j.source, Output: &output, OutputCut: cut}
	j.mu.Unlock()
	// Moving to finished updates the checkpoint without this job.
	if !r.moveToFinished(j, false) {
		r.mu.Lock()
		r.saveReceipt(j)
		r.mu.Unlock()
	}
	return report
}

// signal delivers termination to a PTY, local process tree, sandbox process, or recovered host PID. It returns a report only when the
// job is not to be recorded as killed: it had already exited, or the kill never reached it. A sandbox kill runs under ctx without its
// cancellation, so the grant a tool call carries reaches a computer that asks for one and a caller that went away still stops the job.
func (r *Jobs) signal(ctx context.Context, j *Job, id string, consume, asks bool) *Report {
	switch {
	case j.pty != nil:
		j.pty.Terminate(true)
	case j.proc != nil:
		r.terminate(j.Config, j.proc.Pid(), j.start, false)
	case j.env != nil && j.Pid != 0:
		ctx = context.WithoutCancel(ctx)
		unstopped := func(why string) *Report {
			return &Report{Status: "error", Error: fmt.Sprintf("Background process %s was not stopped: %s", j.ID, why), SessionID: j.ID,
				ProcessRunning: true}
		}
		// A sweep, such as the one at a session's end, raises no question on a computer whose owner allows each piece of work: nobody
		// there is waiting for one. The process is left to that computer and reported as still running.
		if asker, ok := j.env.(Asker); ok && !asks && !asker.Unasked(ctx) {
			return unstopped("the computer it runs on would have to ask its owner first, who is not asked when nobody requested the stop.")
		}
		// The job runs in its own process group (set -m at launch), so the whole group is signalled before the leader alone.
		result, err := j.env.Execute(ctx, fmt.Sprintf("kill -- -%d 2>/dev/null || kill %d 2>/dev/null", j.Pid, j.Pid), Exec{Cwd: "/",
			Timeout: 5 * time.Second, Raw: true})
		if err != nil {
			return unstopped("the kill could not run where the process runs. " + strs.Sentence(err.Error()))
		}
		// A refusal or silence from the far side is no kill: the process still runs there.
		if unreacher, ok := j.env.(Unreacher); ok && unreacher.Unreached(result) {
			return unstopped("the kill never reached it. " + strs.Sentence(strings.TrimSpace(result.Output)))
		}
	case j.Detached && j.hostPid && j.Pid != 0:
		if fate(j.Pid, j.start) != "running" {
			stopped := r.stopScope(j)
			j.mu.Lock()
			report := j.snapshotLocked("already_exited")
			j.mu.Unlock()
			if !stopped {
				report.ScopeStopFailed = j.unit
			}
			if consume {
				r.consume(id)
			}
			r.closeReused(j)
			return report
		}
		r.terminate(j.Config, j.Pid, j.start, false)
	default:
		return &Report{Status: "error", Error: "This background process was recovered after an icebath restart and can no longer be reached to stop."}
	}
	return nil
}

// stopScope stops the job's systemd scope unit, queuing a retry on failure.
func (r *Jobs) stopScope(j *Job) bool {
	if j.unit == "" {
		return true
	}
	stopped := stopUnit(j.unit)
	r.mu.Lock()
	j.scopePending = !stopped
	r.mu.Unlock()
	return stopped
}

// terminate sends SIGTERM (optionally to the leader first), waits for the grace period, then sends SIGKILL to any survivors.
func (r *Jobs) terminate(cfg *config.Config, pid int, start int64, leaderFirst bool) {
	if start != 0 && !ours(pid, start) {
		log.Warn().Msgf("Refusing to terminate host pid %d: start time mismatch indicates PID reuse.", pid)
		return
	}
	if !groups {
		SignalGroup(pid, true)
		return
	}
	if !Running(pid) {
		return
	}
	targets := append([]int{pid}, proc.Descendants(pid)...)
	rest := targets
	if leaderFirst {
		terminate(pid)
		for until := time.Now().Add(leaderHeadStart); alive(pid) && time.Now().Before(until); {
			time.Sleep(time.Millisecond)
		}
		rest = targets[1:]
	}
	grouped := leadsGroup(pid) && SignalGroup(pid, false) == nil
	for _, p := range rest {
		terminate(p)
	}
	grace := cfg.GetDuration(terminalconfig.TermGrace)
	if grace <= 0 {
		return
	}
	for deadline := time.Now().Add(grace); time.Now().Before(deadline) && anyAlive(targets); {
		time.Sleep(50 * time.Millisecond)
	}
	if alive(pid) {
		for _, p := range proc.Descendants(pid) {
			if !slices.Contains(targets, p) {
				targets = append(targets, p)
			}
		}
	}
	if grouped && !GroupGone(pid) {
		SignalGroup(pid, true)
	}
	for _, p := range targets {
		if alive(p) {
			kill(p)
			log.Info().Msgf("Escalated to SIGKILL for pid %d (ignored SIGTERM within %.1fs grace)", p, grace.Seconds())
		}
	}
}

func anyAlive(pids []int) bool {
	return slices.ContainsFunc(pids, alive)
}

// survivors returns host PIDs belonging to the job that remain alive after killSettle.
func (r *Jobs) survivors(j *Job) []int {
	deadline := time.Now().Add(killSettle)
	for {
		survivors := r.probeSurvivors(j)
		if len(survivors) == 0 || !time.Now().Before(deadline) {
			return survivors
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *Jobs) probeSurvivors(j *Job) []int {
	var survivors []int
	add := func(pid int) {
		if pid != 0 && !slices.Contains(survivors, pid) {
			survivors = append(survivors, pid)
		}
	}
	if j.proc != nil {
		if _, done := j.proc.Poll(); !done {
			add(cmp.Or(j.proc.Pid(), j.Pid))
		}
	}
	if j.pty != nil && j.pty.Alive() {
		add(j.Pid)
	}
	if j.hostPid && j.Pid != 0 && fate(j.Pid, j.start) == "running" {
		add(j.Pid)
		for _, pid := range proc.Descendants(j.Pid) {
			if alive(pid) {
				add(pid)
			}
		}
	}
	return survivors
}

// uncollectedGone reports whether a recovered job without an exit code has a dead host PID.
func (r *Jobs) uncollectedGone(j *Job) bool {
	j.mu.Lock()
	uncollected := j.exited && j.code == nil
	j.mu.Unlock()
	return uncollected && j.Detached && j.hostPid && !alive(j.Pid)
}

const stdinNonInteractive = "Pass input non-interactively instead (arguments, a here-doc, or `printf ... | cmd`)."

// noPtyReason explains why a local pipe job could not use a PTY, or empty if PTY would help.
func (j *Job) noPtyReason() string {
	switch {
	case j.ptyFallback != "":
		return fmt.Sprintf("pty=true was requested but %s, so it runs without stdin", j.ptyFallback)
	case !ptyAvailable():
		return "the PTY library is not available on this host"
	}
	return ""
}

func (j *Job) exitedError() string {
	if j.proc == nil || j.proc.Piped() {
		return "Process has already finished"
	}
	if reason := j.noPtyReason(); reason != "" {
		return fmt.Sprintf("Process has already finished. It ran without stdin (%s), so if it read stdin, it got end-of-file at once. %s", reason, stdinNonInteractive)
	}
	return "Process has already finished. It was started without stdin (terminal background=true without pty=true), so if it read stdin, " +
		"it got end-of-file at once. Relaunch it with terminal(background=true, pty=true) to send input."
}

func (j *Job) stdinError() string {
	if j.proc == nil {
		return "Process stdin not available: it runs on a non-local terminal backend (or was recovered after a restart), which has no live stdin. " + stdinNonInteractive
	}
	if reason := j.noPtyReason(); reason != "" {
		return fmt.Sprintf("This process has no stdin: %s. Relaunching with pty=true would not help. %s", reason, stdinNonInteractive)
	}
	return "This process was started without stdin (terminal background=true without pty=true). Relaunch it with terminal(background=true, pty=true) to send input."
}

// stdin dispatches a stdin operation to a PTY or piped process.
func (r *Jobs) stdin(j *Job, id string, onPty func(*ptyProc) error, onPipe func(*HostProc) error, ok *Report) *Report {
	if j == nil {
		return notFound(id)
	}
	if j.Exited() {
		return &Report{Status: "already_exited", Error: j.exitedError()}
	}
	var err error
	switch {
	case j.pty != nil:
		err = onPty(j.pty)
	case j.proc == nil || !j.proc.Piped():
		return &Report{Status: "error", Error: j.stdinError()}
	default:
		err = onPipe(j.proc)
	}
	if err != nil {
		return &Report{Status: "error", Error: err.Error()}
	}
	return ok
}

// Allow validates stdin writes given prior history, new data, and the job's cwd;
// older history may include dropped lines decoded via Earlier.
type Allow func(sent, data, cwd string) bool

// Maximum recent stdin bytes retained intact and maximum incomplete-line length passed to Allow.
const typedKept = 64 * 1024

// Maximum bytes of trimmed stdin lines retained before dropping oldest entries.
const forgetKept = 256 * 1024

// Dropped delimits trimmed stdin lines from the retained tail. The following byte flags truncation ('1'), clean trim ('0'), or a
// leading NUL ('2').
const Dropped = "\x00"

// Earlier parses a job's stdin history into the intact tail, deduplicated earlier lines, and trim/truncation flags.
func Earlier(sent string) (kept string, earlier []string, dropped, forgot bool) {
	rest, ok := strings.CutPrefix(sent, Dropped)
	if !ok || rest == "" {
		return sent, nil, false, false
	}
	lines, kept, ok := strings.Cut(rest[1:], Dropped)
	if !ok {
		return sent, nil, false, false
	}
	if lines != "" {
		earlier = strings.Split(strings.TrimSuffix(lines, "\n"), "\n")
	}
	return kept, earlier, rest[0] != '2', rest[0] == '1'
}

// Write sends data verbatim to job id's stdin after optional Allow validation under the job's write lock.
func (r *Jobs) Write(cfg *config.Config, session, id, data string, allow Allow) *Report {
	return r.write(r.Get(cfg, session, id), id, data, allow)
}

// Submit sends data followed by Enter (CR for PTY, LF otherwise) after optional Allow validation.
func (r *Jobs) Submit(cfg *config.Config, session, id, data string, allow Allow) *Report {
	j := r.Get(cfg, session, id)
	enter := "\n"
	if j != nil && j.pty != nil {
		enter = ptyEnter
	}
	return r.write(j, id, data+enter, allow)
}

func (r *Jobs) write(j *Job, id, data string, allow Allow) *Report {
	if j == nil {
		return notFound(id)
	}
	j.typing.Lock()
	defer j.typing.Unlock()
	return r.stdin(j, id, func(p *ptyProc) error {
		// The pending line would exceed typedKept, so none of the data is written.
		if len(lineInProgress(j.typed, data)) > typedKept {
			return fmt.Errorf("The input was not sent because the line exceeds the %d-byte limit. Send Enter before the line reaches "+
				"that length.", typedKept)
		}
		if allow != nil && !allow(j.typed, data, j.Cwd) {
			return errRefused
		}
		if err := p.Write([]byte(data)); err != nil {
			return err
		}
		j.typed = lastTyped(j.typed, data)
		return nil
	}, func(*HostProc) error { return errClosed }, &Report{Status: "ok", BytesWritten: ptr(utf8.RuneCountInString(data))})
}

// lineInProgress returns the trailing incomplete line after appending data to typed.
func lineInProgress(typed, data string) string {
	if at := strings.LastIndexAny(data, "\r\n"); at >= 0 {
		return data[at+1:]
	}
	kept, _, _, _ := Earlier(typed)
	return kept[strings.LastIndexAny(kept, "\r\n")+1:] + data
}

// lastTyped appends data to typed, trimming complete lines beyond typedKept into the deduplicated earlier-line section.
func lastTyped(typed, data string) string {
	kept, earlier, dropped, forgot := Earlier(typed)
	text := kept + data
	if len(text) > typedKept {
		cut := len(text) - typedKept
		let := text
		if at := strings.IndexAny(text[cut-1:], "\r\n"); at >= 0 {
			let, text = text[:cut+at], text[cut+at:]
		} else {
			text = ""
		}
		earlier, forgot = forget(earlier, let, forgot)
		dropped = true
	}
	flag := "0"
	switch {
	case !dropped && strings.HasPrefix(text, Dropped):
		flag = "2"
	case !dropped:
		return text
	case forgot:
		flag = "1"
	}
	lines := ""
	if len(earlier) > 0 {
		lines = strings.Join(earlier, "\n") + "\n"
	}
	return Dropped + flag + lines + Dropped + text
}

// forget appends lines from text to earlier, deduplicating to latest occurrence within forgetKept.
func forget(earlier []string, text string, forgot bool) ([]string, bool) {
	last := map[string]int{}
	var order []string
	for _, line := range slices.Concat(earlier, strings.FieldsFunc(text, func(r rune) bool { return r == '\r' || r == '\n' })) {
		line = strings.ReplaceAll(line, Dropped, "")
		if line == "" {
			continue
		}
		last[line] = len(order)
		order = append(order, line)
	}
	var out []string
	size := 0
	for i := len(order) - 1; i >= 0; i-- {
		line := order[i]
		if last[line] != i {
			continue
		}
		if size+len(line)+1 > forgetKept {
			forgot = true
			break
		}
		size += len(line) + 1
		out = append(out, line)
	}
	slices.Reverse(out)
	return out, forgot
}

// EOF sends end-of-file to job id's stdin without terminating it.
func (r *Jobs) EOF(cfg *config.Config, session, id string) *Report {
	j := r.Get(cfg, session, id)
	message := "stdin closed"
	if j != nil && j.pty != nil {
		message = "EOF sent"
	}
	return r.stdin(j, id, func(p *ptyProc) error { return p.SendEOF() }, func(*HostProc) error { return nil }, &Report{Status: "ok", Message: message})
}

// List returns reports for running and recently finished jobs (plus saved receipts when receipts is true) that session may act on: its
// own, those of its conversation (a subagent's and the delegating agent's, flagged session_scoped) and those of the sessions it continues
// after compression, so a process it can list is one it can act on. An empty session lists every job of cfg's profile.
func (r *Jobs) List(cfg *config.Config, session string, receipts bool) []*Report {
	type entry struct {
		job         *Job
		owner, root string
	}
	var order []string
	jobs := map[string]entry{}
	add := func(j *Job) {
		if _, seen := jobs[j.ID]; !seen {
			order = append(order, j.ID)
		}
		jobs[j.ID] = entry{job: j, owner: j.Session, root: j.root}
	}
	if receipts && cfg != nil && session != "" {
		for _, j := range r.receiptList(cfg, session, "") {
			add(j)
		}
	}
	r.mu.Lock()
	for _, j := range ordered(r.finished, func(j *Job) int64 { return j.finSeq }) {
		add(j)
	}
	for _, j := range ordered(r.running, func(j *Job) int64 { return j.runSeq }) {
		add(j)
	}
	r.mu.Unlock()
	a := r.accessFor(cfg, session)
	var out []*Report
	for _, id := range order {
		e := jobs[id]
		if !e.job.visible(cfg) || session != "" && !a.allows(e.owner, e.root) {
			continue
		}
		j := r.refresh(e.job)
		if j == nil || r.uncollectedGone(j) {
			continue
		}
		r.reconcile(j, false)
		j.mu.Lock()
		report := j.headLocked()
		report.SessionScoped = session != "" && e.owner != session && !a.owns(e.owner)
		report.Command = j.Command
		report.Cwd, report.Pid, report.Owner = j.Cwd, j.Pid, j.Session
		report.StartedAt = j.StartedAt.Local().Format("2006-01-02T15:04:05")
		report.Uptime = uptime(j)
		report.OutputPreview = ptr(j.tailNoted(200))
		if j.wsl {
			report.Wsl, report.WslNote = true, wslNote
		}
		if len(j.patterns) > 0 && !j.watchOff {
			report.WatchPatterns, report.WatchHit = slices.Clone(j.patterns), ptr(j.watchHits > 0)
		}
		report.Notify, report.Persist, report.Detached = j.notify, j.Persist, j.Detached
		if j.exited {
			j.exitLocked(report)
			if !j.exitedAt.IsZero() {
				report.ExitedAt = j.exitedAt.Local().Format("2006-01-02T15:04:05")
			}
		}
		j.mu.Unlock()
		out = append(out, report)
	}
	return out
}

func ordered(table map[string]*Job, seq func(*Job) int64) []*Job {
	out := make([]*Job, 0, len(table))
	for _, j := range table {
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b *Job) int { return int(seq(a) - seq(b)) })
	return out
}

// TurnStalled is the kill source for the background commands a reply started before it was given up for making no progress. It is a
// cleanup like the end of a session, so a command started to outlive its session keeps running.
const TurnStalled = "turn_stalled"

// Kill sources triggered by session cleanup that preserve Persist jobs.
var lifecycleSources = []string{"session_end", TurnStalled}

// KillAll terminates running jobs for session (or all sessions if empty) and returns the count stopped.
func (r *Jobs) KillAll(ctx context.Context, session, source string, consume bool) int {
	return r.killWhere(ctx, func(j *Job) bool { return session == "" || j.Session == session }, source, consume)
}

// KillSince terminates the running jobs that session itself started in cfg's profile at or after since and before until, and returns
// the count stopped. It is for a reply that was given up: the commands that reply started go with it, and those an earlier or a later
// reply started stay. Only the session's own jobs count, through the sessions it continues after compression: a subagent that stalls
// never stops what the agent that delegated to it or another subagent beside it started, and a subagent's own commands end with its
// session. Their output is taken, so none of them reports into the session afterwards and starts the work again. An empty session
// owns nothing, so nothing stops.
func (r *Jobs) KillSince(ctx context.Context, cfg *config.Config, session string, since, until time.Time, source string) int {
	if session == "" {
		return 0
	}
	a := r.accessFor(cfg, session)
	a.load()
	return r.killWhere(ctx, func(j *Job) bool {
		return j.visible(cfg) && j.Session != "" && (j.Session == session || a.owns(j.Session)) &&
			!j.StartedAt.Before(since) && j.StartedAt.Before(until)
	}, source, true)
}

// familyOf returns the test for the jobs of cfg's profile and hosted sandbox that belong to session: those it started, those of its
// subagents and of the conversation it runs under, and, when it is the newest session of its compression chain, those of every earlier
// session of that chain, so a process started before a compression or by a subagent stays the session's. A job that records no owner
// belongs to no session's family. The chains are read here, so the test reads nothing while r.mu is held.
func (r *Jobs) familyOf(cfg *config.Config, session string) func(*Job) bool {
	a := r.accessFor(cfg, session)
	a.load()
	return func(j *Job) bool {
		return j.visible(cfg) && (j.Session != "" || j.root != "") && a.allows(j.Session, j.root)
	}
}

// Family returns Views of the jobs that belong to session in cfg's profile (see familyOf), oldest first. An empty session has no family.
func (r *Jobs) Family(cfg *config.Config, session string) []View {
	if session == "" {
		return nil
	}
	match := r.familyOf(cfg, session)
	r.mu.Lock()
	jobs := append(ordered(r.finished, func(j *Job) int64 { return j.finSeq }), ordered(r.running, func(j *Job) int64 { return j.runSeq })...)
	jobs = slices.DeleteFunc(jobs, func(j *Job) bool { return !match(j) })
	r.mu.Unlock()
	var views []View
	for _, j := range jobs {
		if j = r.refresh(j); j != nil {
			views = append(views, r.view(j))
		}
	}
	return views
}

// KillFamily terminates the running jobs that belong to session in cfg's profile (see familyOf) and returns the count stopped. An empty
// session has no family, so nothing stops.
func (r *Jobs) KillFamily(ctx context.Context, cfg *config.Config, session, source string, consume bool) int {
	if session == "" {
		return 0
	}
	return r.killWhere(ctx, r.familyOf(cfg, session), source, consume)
}

// killWhere terminates non-exited (or scope-pending) jobs matching match and returns the count stopped.
func (r *Jobs) killWhere(ctx context.Context, match func(*Job) bool, source string, consume bool) int {
	source = cmp.Or(source, "kill_all")
	lifecycle := slices.Contains(lifecycleSources, source)
	var targets []*Job
	r.mu.Lock()
	for _, table := range []map[string]*Job{r.running, r.finished} {
		for _, j := range table {
			if match(j) && (!j.Exited() || j.scopePending) && !(lifecycle && j.Persist) {
				targets = append(targets, j)
			}
		}
	}
	r.mu.Unlock()
	count := 0
	for _, j := range targets {
		switch report := r.kill(ctx, j, j.ID, source, consume, false); report.Status {
		case "killed", "already_exited":
			if report.ScopeStopFailed == "" {
				count++
			}
		}
	}
	return count
}

// Release terminates non-persisted jobs belonging to session.
func (r *Jobs) Release(ctx context.Context, session string) {
	if killed := r.KillAll(ctx, session, "session_end", true); killed > 0 {
		log.Info().Msgf("Killed %d background process(es) of session %s", killed, session)
	}
}

// ReleaseOn terminates the non-persisted jobs of session that run on the named backend. A backend that lets go of a session before
// the session's other work ends calls it first, while its environment can still carry the kills.
func (r *Jobs) ReleaseOn(ctx context.Context, session, backend string) int {
	if session == "" {
		return 0
	}
	return r.killWhere(ctx, func(j *Job) bool { return j.Session == session && j.env != nil && j.env.Backend() == backend }, "session_end",
		true)
}

// Close terminates all active jobs on shutdown (unless Outlive survives a crash), and returns once the Exiters heard of every job that
// ended, so what a job killed here changed is still recorded.
func (r *Jobs) Close() {
	r.closing.Store(true)
	if killed := r.KillAll(context.Background(), "", "shutdown", false); killed > 0 {
		log.Info().Msgf("Shutdown: killed %d background process(es)", killed)
	}
	r.settled()
}

// Stdin pipe only accepts initial input and closes immediately.
var errClosed = errors.New("stdin pipe is closed")

// Write rejected by Allow callback.
var errRefused = errors.New("input refused and not sent")

// View summarizes a job for the processes UI.
type View struct {
	ID      string
	Command string
	Session string
	Profile string
	Status  string
	Reason  string
	Code    *int
	Cwd     string
	Pid     int
	Started time.Time
	Ended   time.Time
	// Trailing portion of job output.
	Tail string
	// Hosted sandbox the job runs in, or empty for a job on this computer.
	Sandbox string
	// Times the agent asked clients to stop showing the job's live output (Hide).
	Hides int
}

// Of reports whether the job v describes belongs to cfg's profile and to the hosted sandbox the profile runs in now, so another agent's
// process never shows.
func (v View) Of(cfg *config.Config) bool {
	return v.Profile == cfg.Profile() && v.Sandbox == SandboxKey(cfg)
}

// Views returns Views for session, or all sessions when empty.
func (r *Jobs) Views(session string) []View {
	r.mu.Lock()
	jobs := append(ordered(r.finished, func(j *Job) int64 { return j.finSeq }), ordered(r.running, func(j *Job) int64 { return j.runSeq })...)
	if session != "" {
		jobs = slices.DeleteFunc(jobs, func(j *Job) bool { return j.Session != session })
	}
	r.mu.Unlock()
	var views []View
	for _, j := range jobs {
		if j = r.refresh(j); j != nil {
			views = append(views, r.view(j))
		}
	}
	return views
}

// Find locates a job in cfg's profile by ID or unique prefix across all sessions.
func (r *Jobs) Find(cfg *config.Config, id string) (View, bool) {
	j := r.Get(cfg, "", id)
	if j == nil {
		return View{}, false
	}
	return r.view(j), true
}

// view builds a View for j, reconciling exit status without blocking on final output drain.
func (r *Jobs) view(j *Job) View {
	r.reconcile(j, false)
	j.mu.Lock()
	defer j.mu.Unlock()
	view := View{ID: j.ID, Command: j.Command, Session: j.Session, Status: "running", Reason: j.reason, Code: j.code, Cwd: j.Cwd, Pid: j.Pid,
		Started: j.StartedAt, Ended: j.exitedAt, Tail: j.shownLocked(), Sandbox: j.sandbox, Hides: j.hidden}
	if j.exited {
		view.Status = "exited"
	}
	if j.Config != nil {
		view.Profile = j.Config.Profile()
	}
	return view
}

// Forget terminates and removes all jobs and pending scopes for a deleted profile.
func (r *Jobs) Forget(profile string) {
	r.mu.Lock()
	unresolved := r.unresolved[profile]
	delete(r.unresolved, profile)
	r.mu.Unlock()
	for _, entry := range unresolved {
		if !stopUnit(entry.Unit) {
			log.Warn().Msgf("Failed to stop scope %s for deleted profile %s", entry.Unit, profile)
		}
	}
	r.mu.Lock()
	var jobs []*Job
	for _, table := range []map[string]*Job{r.running, r.finished} {
		for _, j := range table {
			if j.Config != nil && j.Config.Profile() == profile {
				jobs = append(jobs, j)
			}
		}
	}
	r.mu.Unlock()
	for _, j := range jobs {
		if !j.Exited() {
			r.kill(context.Background(), j, j.ID, "profile_deleted", true, false)
		}
		r.mu.Lock()
		delete(r.running, j.ID)
		delete(r.finished, j.ID)
		r.changed()
		r.mu.Unlock()
	}
}
