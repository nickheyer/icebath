package terminal

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Minimum interval between watch pattern notifications per job.
	watchSpacing = 15 * time.Second
	// Consecutive rate-limited windows before disabling pattern watching.
	watchStrikeLimit = 3
	// Maximum watch notifications delivered per job.
	watchLifetime = 8
	// Minimum heartbeat interval in seconds.
	HeartbeatMin = 60
	// Ticker interval for checking due heartbeats.
	heartbeatTick = 5 * time.Second
	// Global watch circuit breaker limit, window, and cooldown.
	watchGlobalMax      = 15
	watchGlobalWindow   = 10 * time.Second
	watchGlobalCooldown = 30 * time.Second
	// Maximum characters included in a heartbeat notice.
	heartbeatChars = 2000
	// Window for batching concurrent job completions in a session.
	batchWindow = 500 * time.Millisecond
	// Maximum completion output characters for subagent-attributed or transferred jobs.
	attributedChars = 600
)

// Notification kind values for tools.Notice.
const (
	kindCompletion = "process_complete"
	kindHeartbeat  = "heartbeat"
	kindInternal   = "internal_notification"
)

// globalWatch tracks the aggregate watch-match rate across all jobs.
type globalWatch struct {
	mu          sync.Mutex
	windowStart time.Time
	hits        int
	trippedTill time.Time
	suppressed  int
}

// notices manages per-session completion batches, delivery callbacks, and serialization lanes.
type notices struct {
	mu         sync.Mutex
	pending    map[string]*batch
	deliverers map[string]Deliver
	// Serializes notice delivery per session so notices arrive in order.
	lanes map[string]*lane
}

type batch struct {
	completions []*Job
	timer       *time.Timer
}

// lane serializes deliveries to a single session and tracks active waiters.
type lane struct {
	mu    sync.Mutex
	users int
}

// enter acquires the per-session delivery lane.
func (n *notices) enter(session string) *lane {
	n.mu.Lock()
	l := n.lanes[session]
	if l == nil {
		l = &lane{}
		n.lanes[session] = l
	}
	l.users++
	n.mu.Unlock()
	l.mu.Lock()
	return l
}

// leave releases the per-session delivery lane and prunes idle entries.
func (n *notices) leave(session string, l *lane) {
	l.mu.Unlock()
	n.mu.Lock()
	if l.users--; l.users == 0 && n.lanes[session] == l {
		delete(n.lanes, session)
	}
	n.mu.Unlock()
}

// remember caches the delivery callback for session for recovered jobs.
func (n *notices) remember(session string, deliver Deliver) {
	if deliver == nil {
		return
	}
	n.mu.Lock()
	n.deliverers[session] = deliver
	n.mu.Unlock()
}

// target returns the delivery callback for j, falling back to cached session deliverers.
func (r *Jobs) target(j *Job) Deliver {
	j.mu.Lock()
	deliver := j.deliver
	j.mu.Unlock()
	if deliver != nil {
		return deliver
	}
	session := r.sessionOf(j)
	r.notes.mu.Lock()
	defer r.notes.mu.Unlock()
	return r.notes.deliverers[session]
}

// sessionOf returns j's current owning session under r.mu.
func (r *Jobs) sessionOf(j *Job) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return j.Session
}

// Transform applies transform_terminal_output hooks to output before secret masking.
func (r *Jobs) Transform(ctx context.Context, cfg *config.Config, j *Job, output, command string, code *int, call string) string {
	if output == "" {
		return output
	}
	task, uses := "", hooks.TurnOf(ctx).DataUse
	if j != nil {
		task = j.Task
		uses = slices.Concat(uses, j.DataUse)
		slices.Sort(uses)
		uses = slices.Compact(uses)
	}
	return r.t.hooks.TransformTerminal(ctx, cfg, hooks.TerminalOutput{Command: command, Output: output, ReturnCode: code, Task: task, ID: call,
		DataUse: uses})
}

// mode returns the configured notification mode for j.
func mode(j *Job) string {
	return j.Config.GetString(terminalconfig.Notifications)
}

// send delivers notice immediately after flushing any pending completion batch for the session.
func (r *Jobs) send(j *Job, notice tools.Notice) {
	session := r.sessionOf(j)
	l := r.notes.enter(session)
	defer r.notes.leave(session, l)
	r.release(session, nil)
	r.tell(j, notice)
}

// tell invokes the delivery callback for j under the session's delivery lane.
func (r *Jobs) tell(j *Job, notice tools.Notice) {
	if r.closing.Load() || mode(j) == terminalconfig.NotifyOff {
		return
	}
	deliver := r.target(j)
	if deliver == nil {
		log.Debug().Str("session_id", j.ID).Str("session", r.sessionOf(j)).Msg("No delivery target for background process notice")
		return
	}
	if err := deliver(notice); err != nil {
		log.Warn().Str("session_id", j.ID).Str("session", r.sessionOf(j)).Err(err).Msg("Failed to deliver background process notice to session")
	}
}

// completion queues a completion notice for batched delivery.
func (r *Jobs) completion(j *Job) {
	j.mu.Lock()
	notify := j.notify
	j.mu.Unlock()
	if !notify || mode(j) == terminalconfig.NotifyOff {
		return
	}
	session := r.sessionOf(j)
	r.notes.mu.Lock()
	defer r.notes.mu.Unlock()
	b := r.notes.pending[session]
	if b == nil {
		fresh := &batch{}
		fresh.timer = time.AfterFunc(batchWindow, func() {
			l := r.notes.enter(session)
			defer r.notes.leave(session, l)
			r.release(session, fresh)
		})
		b = fresh
		r.notes.pending[session] = b
	}
	b.completions = append(b.completions, j)
}

// flush immediately delivers any pending completion batch for session.
func (r *Jobs) flush(session string) {
	l := r.notes.enter(session)
	defer r.notes.leave(session, l)
	r.release(session, nil)
}

// release delivers unconsumed completion notices for session under the session lane.
func (r *Jobs) release(session string, only *batch) {
	r.notes.mu.Lock()
	b := r.notes.pending[session]
	if b == nil || only != nil && b != only {
		r.notes.mu.Unlock()
		return
	}
	delete(r.notes.pending, session)
	r.notes.mu.Unlock()
	b.timer.Stop()
	var live []*Job
	for _, j := range b.completions {
		if !r.Consumed(j.ID) {
			live = append(live, j)
		}
	}
	if len(live) == 0 {
		return
	}
	var texts, ids []string
	var failed []*Job
	for _, j := range live {
		texts = append(texts, r.completionText(j))
		ids = append(ids, j.ID)
		if j.failed() {
			failed = append(failed, j)
		}
	}
	text := texts[0]
	if len(texts) > 1 {
		text = fmt.Sprintf("[IMPORTANT: %d background processes completed. Treat these results as one batch and give one consolidated response. "+
			"Preserve failures and actionable results.]\n\n", len(texts)) + strings.Join(texts, "\n\n")
	}
	first := live[0]
	title := ""
	switch mode(first) {
	case terminalconfig.NotifyConcise:
		title = CompletionTitle(live)
	case terminalconfig.NotifyResult, terminalconfig.NotifyAll:
		title = completionReport(live)
	case terminalconfig.NotifyError:
		if len(failed) > 0 {
			title = completionReport(failed)
		}
	}
	// The key names the batch's jobs, so a notice still queued when the agent reads every result (wait, log, kill, acknowledged poll) is
	// reported settled and starts no turn of its own.
	r.tell(first, tools.Notice{Text: text, Title: title, Kind: kindCompletion, Key: completionKey(ids), Resumes: true})
}

// completionKey returns the notice key of a completion batch of jobs ids.
func completionKey(ids []string) string {
	return kindCompletion + ":" + strings.Join(ids, ",")
}

// Settled reports whether the notice with key no longer needs delivery: a completion batch whose every job's result was already read,
// by wait, log, kill or an acknowledged poll.
func (r *Jobs) Settled(key string) bool {
	ids, ok := strings.CutPrefix(key, kindCompletion+":")
	if !ok || ids == "" {
		return false
	}
	for _, id := range strings.Split(ids, ",") {
		if !r.Consumed(id) {
			return false
		}
	}
	return true
}

// failed reports whether j exited abnormally.
func (j *Job) failed() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.reason == "lost" || j.reason == "failed_start" || j.reason == "exited" && (j.code == nil || *j.code != 0)
}

// completionReport formats the completion title and full retained output for result/all notice modes.
func completionReport(jobs []*Job) string {
	parts := []string{CompletionTitle(jobs)}
	for _, j := range jobs {
		j.mu.Lock()
		tail := strings.TrimSpace(j.tailLocked(maxOutput))
		j.mu.Unlock()
		if tail = Redact(j.Config, tail, j.Command, false); tail == "" {
			continue
		}
		if len(jobs) > 1 {
			parts = append(parts, "`"+shortCommand(RedactCommand(j.Config, j.Command, false))+"`")
		}
		// Use a fence longer than any backtick run in the output to prevent premature closing.
		fence := strings.Repeat("`", max(3, longestRun(tail, '`')+1))
		parts = append(parts, fence+"\n"+tail+"\n"+fence)
	}
	return strings.Join(parts, "\n\n")
}

// longestRun returns the length of the longest consecutive run of mark in text.
func longestRun(text string, mark rune) int {
	longest, run := 0, 0
	for _, r := range text {
		if r != mark {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	return longest
}

// shortCommand returns the first line of command truncated to shownCommand runes.
func shortCommand(command string) string {
	line := strs.Line(command)
	if utf8.RuneCountInString(line) > shownCommand {
		return strs.Head(line, shownCommand-3) + "..."
	}
	return line
}

// Maximum command length displayed in notification titles.
const shownCommand = 80

// CompletionTitle returns a short user-facing title summarizing one or more completed jobs.
func CompletionTitle(jobs []*Job) string {
	if len(jobs) != 1 {
		return strs.Count(len(jobs), "background process") + " finished"
	}
	j := jobs[0]
	j.mu.Lock()
	reason, code := j.reason, j.code
	j.mu.Unlock()
	var outcome string
	switch {
	case reason == "killed":
		outcome = "was stopped"
	case reason == "lost":
		outcome = "was lost"
	case reason == "failed_start":
		outcome = "could not start"
	case code != nil && *code == 0:
		outcome = "finished"
	case reason == "exited" && code != nil:
		outcome = "failed with exit code " + strconv.Itoa(*code)
	default:
		outcome = "failed"
	}
	if command := shortCommand(RedactCommand(j.Config, j.Command, false)); command != "" {
		return "Background process " + outcome + ": " + command
	}
	return "Background process " + outcome
}

// completionStatus returns a human-readable status phrase for a job completion.
func completionStatus(reason, source, exit string) string {
	switch reason {
	case "killed":
		return "terminated by " + cmp.Or(source, "icebath")
	case "lost":
		return "marked lost because the process backend disappeared"
	case "failed_start":
		return "failed to start"
	}
	if exit == "0" {
		return "completed normally"
	}
	return "exited"
}

// completionText formats the model-facing completion notice for j.
func (r *Jobs) completionText(j *Job) string {
	j.mu.Lock()
	full, limit := safetext.StripANSI(j.output), cmp.Or(j.completionChars, completionChars)
	reason, source, code, attribution := j.reason, j.source, j.code, j.attributionLocked()
	j.mu.Unlock()
	full = r.Transform(context.Background(), j.Config, j, full, j.Command, code, j.Call)
	// Mask before cutting: a window that starts inside a credential would hide the credential's prefix from the masker.
	output, cut := snapTail(Redact(j.Config, full, j.Command, false), limit)
	exit := "?"
	if code != nil {
		exit = strconv.Itoa(*code)
	}
	signal := ""
	if exit == "-15" || exit == "143" {
		signal = ", SIGTERM"
	}
	switch {
	case attribution != "" && utf8.RuneCountInString(output) > attributedChars:
		output = fmt.Sprintf("...(output trimmed to last %d characters; a subagent started this process and its delegation transcript contains "+
			"the details. %s)\n%s", attributedChars, r.fullOutput(j), strs.Tail(output, attributedChars))
	case cut > 0:
		output = fmt.Sprintf("...(first %d characters cut. %s)\n%s", cut, r.fullOutput(j), output)
	}
	if attribution != "" {
		attribution += "\n"
	}
	return fmt.Sprintf("[IMPORTANT: Background process %s %s (exit code %s%s).\n%sCommand: %s\nOutput:\n%s]",
		j.ID, completionStatus(reason, source, exit), exit, signal, attribution, RedactCommand(j.Config, j.Command, false), output)
}

// snapTail returns the last limit characters of text, starting after the first newline in that window so a notice never opens mid-line,
// and how many characters were cut. A window whose only newline ends it keeps the whole window, so a one-line result is never emptied.
func snapTail(text string, limit int) (string, int) {
	total := utf8.RuneCountInString(text)
	if total <= limit {
		return text, 0
	}
	tail := strs.Tail(text, limit)
	if at := strings.IndexByte(tail, '\n'); at >= 0 && strings.TrimSpace(tail[at+1:]) != "" {
		tail = tail[at+1:]
	}
	return tail, total - utf8.RuneCountInString(tail)
}

// fullOutput returns a hint pointing the model to the process log tool action.
func (r *Jobs) fullOutput(j *Job) string {
	if tool := r.t.logging(); tool != "" {
		return fmt.Sprintf("%s(action=\"log\", session_id=\"%s\") has the full output", tool, j.ID)
	}
	return "The log action of the process tool has the full output of " + j.ID
}

// attributionLocked returns the subagent handoff or attribution line (with command secrets redacted) under j.mu.
func (j *Job) attributionLocked() string {
	if j.handoff != "" {
		return "Handed off to you by a subagent before it finished. Purpose: " + strs.Line(RedactCommand(j.Config, j.handoff, false))
	}
	return RedactCommand(j.Config, j.Attribution, false)
}

// progress delivers an in-progress notice, clearing Title in error-only mode.
func (r *Jobs) progress(j *Job, notice tools.Notice) {
	if mode(j) == terminalconfig.NotifyError {
		notice.Title = ""
	}
	r.send(j, notice)
}

// Heartbeat enables periodic output notifications for j at least every seconds.
func (r *Jobs) Heartbeat(j *Job, seconds int) int {
	seconds = max(seconds, HeartbeatMin)
	j.mu.Lock()
	j.heartbeat, j.beatLast = seconds, time.Now()
	j.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.beating {
		r.beating = true
		go r.beats()
	}
	return seconds
}

// beats periodically dispatches due heartbeat notices until the terminal closes.
func (r *Jobs) beats() {
	tick := time.NewTicker(heartbeatTick)
	defer tick.Stop()
	for {
		select {
		case <-r.t.ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Now()
		var due []*Job
		r.mu.Lock()
		for _, j := range r.running {
			j.mu.Lock()
			if j.heartbeat > 0 && !j.exited && now.Sub(j.beatLast) >= time.Duration(j.heartbeat)*time.Second {
				due = append(due, j)
			}
			j.mu.Unlock()
		}
		r.mu.Unlock()
		for _, j := range due {
			r.beat(j, now)
		}
	}
}

// beat sends new output since the last heartbeat for j, or does nothing if empty.
func (r *Jobs) beat(j *Job, now time.Time) {
	j.mu.Lock()
	j.beatLast = now
	output := ""
	if delta := j.total - j.beatTotal; delta > 0 {
		output = strs.Tail(j.output, delta)
	}
	j.beatTotal = j.total
	if output == "" {
		j.mu.Unlock()
		return
	}
	j.beatSeq++
	seq, interval, attribution := j.beatSeq, j.heartbeat, j.attributionLocked()
	j.mu.Unlock()
	// Truncate to the model context budget and note omitted characters.
	omitted := 0
	if n := utf8.RuneCountInString(output); n > heartbeatChars {
		omitted, output = n-heartbeatChars, strs.Tail(output, heartbeatChars)
	}
	output = r.Transform(context.Background(), j.Config, j, safetext.StripANSI(output), j.Command, nil, j.Call)
	command := RedactCommand(j.Config, j.Command, false)
	beat := tools.Beat{Process: j.ID, Command: command, Seq: seq, Interval: interval, Elapsed: now.Sub(j.StartedAt),
		Output: Redact(j.Config, output, j.Command, false), Omitted: omitted, Attribution: attribution}
	title := "Background process output after " + strs.Span(beat.Elapsed.Truncate(time.Second))
	if short := shortCommand(command); short != "" {
		title += ": " + short
	}
	r.progress(j, tools.Notice{Text: beat.Text(beat.Attribution), Title: title, Kind: kindHeartbeat, Key: kindHeartbeat + ":" + j.ID, Beat: &beat})
}

// matchPatterns scans new output for the job's watch patterns and delivers rate-limited notices for the matching lines.
func (r *Jobs) matchPatterns(j *Job, text string) {
	j.mu.Lock()
	if len(j.patterns) == 0 || j.watchOff || j.exited {
		j.mu.Unlock()
		return
	}
	patterns := j.patterns
	j.mu.Unlock()
	pattern := ""
	var lines []string
	for _, line := range splitLines(text) {
		for _, p := range patterns {
			if strings.Contains(line, p) {
				if pattern == "" {
					pattern = p
				}
				lines = append(lines, strings.TrimRight(line, " \t\r\n\v\f"))
				break
			}
		}
	}
	if len(lines) == 0 {
		return
	}
	now := time.Now()
	j.mu.Lock()
	if !j.watchCooldown.IsZero() && now.Before(j.watchCooldown) {
		j.watchSuppressed += len(lines)
		if j.watchStrike {
			j.mu.Unlock()
			return
		}
		j.watchStrike = true
		if j.watchStrikes++; j.watchStrikes < watchStrikeLimit {
			j.mu.Unlock()
			return
		}
		j.watchOff, j.notify = true, true
		suppressed := j.watchSuppressed
		j.mu.Unlock()
		r.watchDisabled(j, suppressed, fmt.Sprintf("%d consecutive rate-limit windows triggered (min spacing %ds). ", watchStrikeLimit, int(watchSpacing.Seconds())))
		return
	}
	if !j.watchCooldown.IsZero() && !j.watchStrike {
		j.watchStrikes = 0
	}
	j.watchStrike = false
	j.watchCooldown = now.Add(watchSpacing)
	j.watchHits++
	suppressed := j.watchSuppressed
	j.watchSuppressed = 0
	exhausted := j.watchHits >= watchLifetime
	if exhausted {
		j.watchOff, j.notify = true, true
	}
	attribution := j.attributionLocked()
	j.mu.Unlock()
	if r.admit(j, now) {
		// Truncate to the model context budget (20 lines, 2000 chars) and note truncation.
		output := r.Transform(context.Background(), j.Config, j, safetext.StripANSI(strings.Join(lines[:min(len(lines), 20)], "\n")), j.Command, nil, j.Call)
		output = Redact(j.Config, output, j.Command, false)
		if utf8.RuneCountInString(output) > 2000 || len(lines) > 20 {
			output = strs.Head(output, 2000) + "\n...(truncated)"
		}
		if attribution != "" {
			attribution += "\n"
		}
		text := fmt.Sprintf("[IMPORTANT: Background process %s matched watch pattern \"%s\".\n%sCommand: %s\nMatched output:\n%s", j.ID, pattern,
			attribution, RedactCommand(j.Config, j.Command, false), output)
		if suppressed > 0 {
			text += fmt.Sprintf("\n(%d earlier matches were suppressed by rate limit)", suppressed)
		}
		title := "Background process printed “" + pattern + "”"
		if command := shortCommand(RedactCommand(j.Config, j.Command, false)); command != "" {
			title += ": " + command
		}
		r.progress(j, tools.Notice{Text: text + "]", Title: title, Kind: kindInternal})
	}
	if exhausted {
		r.watchDisabled(j, 0, fmt.Sprintf("It reached the lifetime cap of %d delivered matches. ", watchLifetime))
	}
}

func (r *Jobs) watchDisabled(j *Job, suppressed int, why string) {
	message := fmt.Sprintf("Watch patterns disabled for process %s. %sFalling back to notify_on_complete semantics, so you'll get exactly one "+
		"notification when the process exits.", j.ID, why)
	log.Debug().Str("session_id", j.ID).Int("suppressed", suppressed).Msg("Watch patterns disabled")
	r.progress(j, warning(message))
}

// warning builds a diagnostic watch notice marked Diagnostic so quiet UIs can omit it.
func warning(message string) tools.Notice {
	return tools.Notice{Text: "[IMPORTANT: " + message + "]", Kind: kindInternal, Diagnostic: true}
}

// admit checks the global watch circuit breaker and notifies j's session on trip or reset.
func (r *Jobs) admit(j *Job, now time.Time) bool {
	var messages []string
	r.watch.mu.Lock()
	if !r.watch.trippedTill.IsZero() && !now.Before(r.watch.trippedTill) {
		suppressed := r.watch.suppressed
		r.watch.trippedTill, r.watch.suppressed, r.watch.windowStart, r.watch.hits = time.Time{}, 0, now, 0
		if suppressed > 0 {
			messages = append(messages, fmt.Sprintf("Watch-pattern notifications resumed. %s suppressed during the flood.", strs.Agreeing(suppressed, "match event", "was", "were")))
		}
	}
	admit := false
	switch {
	case !r.watch.trippedTill.IsZero() && now.Before(r.watch.trippedTill):
		r.watch.suppressed++
	default:
		if now.Sub(r.watch.windowStart) >= watchGlobalWindow {
			r.watch.windowStart, r.watch.hits = now, 0
		}
		if admit = r.watch.hits < watchGlobalMax; admit {
			r.watch.hits++
		} else {
			r.watch.trippedTill = now.Add(watchGlobalCooldown)
			r.watch.suppressed++
			messages = append(messages, fmt.Sprintf("Watch-pattern overflow: >%d notifications in %ds across all processes. Suppressing further "+
				"watch_match events for %ds.", watchGlobalMax, int(watchGlobalWindow.Seconds()), int(watchGlobalCooldown.Seconds())))
		}
	}
	r.watch.mu.Unlock()
	for _, message := range messages {
		r.progress(j, warning(message))
	}
	return admit
}

// waitPolicy tracks consecutive wait/poll calls without new output to auto-enable completion notices.
type waitPolicy struct {
	mu    sync.Mutex
	state map[string]waitEntry
	order []string
}

type waitEntry struct {
	total int
	count int
}

// Consecutive idle polls required to enable completion notification.
const waitPromoteAfter = 2

func (w *waitPolicy) forget(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.state, id)
}

// count increments the idle poll count for j when total output has not changed.
func (w *waitPolicy) count(j *Job) int {
	j.mu.Lock()
	total := j.total
	j.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	entry, known := w.state[j.ID]
	count := 0
	if total == entry.total {
		count = entry.count + 1
	}
	if !known {
		w.order = append(w.order, j.ID)
	}
	w.state[j.ID] = waitEntry{total: total, count: count}
	for len(w.state) > 512 && len(w.order) > 0 {
		delete(w.state, w.order[0])
		w.order = w.order[1:]
	}
	return count
}

// Quiet reports whether j has reached waitPromoteAfter consecutive idle wait/poll calls.
func (r *Jobs) Quiet(j *Job) bool {
	return r.policy.count(j) >= waitPromoteAfter
}

// Unquiet resets the idle poll counter for j.
func (r *Jobs) Unquiet(id string) {
	r.policy.forget(id)
}

// Promote enables completion notifications for j if still running.
func (r *Jobs) Promote(j *Job) bool {
	r.mu.Lock()
	_, running := r.running[j.ID]
	ok := running && !j.finishClaimed
	r.mu.Unlock()
	if !ok {
		return false
	}
	j.mu.Lock()
	already := j.notify
	j.notify = true
	j.mu.Unlock()
	if !already {
		r.checkpoint(j.Config)
		log.Info().Msgf("process %s: repeated wait or poll with no new output; enabled notify_on_complete", j.ID)
	}
	return true
}

// Notifies reports whether completion notifications are enabled for j.
func (j *Job) Notifies() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.notify
}

// Allowed reports whether background process notifications are enabled for cfg.
func (r *Jobs) Allowed(cfg *config.Config) bool {
	return cfg.GetString(terminalconfig.Notifications) != terminalconfig.NotifyOff
}

// Remember caches the delivery callback for session for future recovered jobs.
func (r *Jobs) Remember(session string, deliver Deliver) {
	r.notes.remember(session, deliver)
}
