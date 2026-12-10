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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

const (
	// Spacing of a job's watch match notices
	watchSpacing = 15 * time.Second
	// Rate limited windows in a row that turn watching off
	watchStrikeLimit = 3
	// Matches a job delivers over its life
	watchLifetime = 8
	// Floor of a heartbeat's interval in seconds
	HeartbeatMin = 60
	// How often heartbeats are looked for
	heartbeatTick = 5 * time.Second
	// Matches across every job in one window before the breaker trips, the window, and how long it stays tripped
	watchGlobalMax      = 15
	watchGlobalWindow   = 10 * time.Second
	watchGlobalCooldown = 30 * time.Second
	// Output a heartbeat carries
	heartbeatChars = 2000
	// Completions arriving this close together are delivered as one batch
	batchWindow = 500 * time.Millisecond
	// Output a completion carries of a job a subagent started or handed over, whose whole output belongs to the delegation rather than
	// to the agent that hears of it
	attributedChars = 600
)

// Kinds of the notices of jobs, as tools.Notice names them: an end, a heartbeat, and any other word from the machinery
const (
	kindCompletion = "process_complete"
	kindHeartbeat  = "heartbeat"
	kindInternal   = "internal_notification"
)

// Watch match rate of every job together, tripped by a flood
type globalWatch struct {
	mu          sync.Mutex
	windowStart time.Time
	hits        int
	trippedTill time.Time
	suppressed  int
}

// Notices waiting to reach each session's agent, and where each session's go
type notices struct {
	mu         sync.Mutex
	pending    map[string]*batch
	deliverers map[string]Deliver
	// Each session's notices are delivered one at a time under its lane, so they reach its agent in the order they were sent
	lanes map[string]*lane
}

type batch struct {
	completions []*Job
	timer       *time.Timer
}

// Turn of one session's deliveries, and how many deliveries hold or wait on it
type lane struct {
	mu    sync.Mutex
	users int
}

// Waits for the session's lane and holds it, until leave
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

// Lets the next delivery of the session go, the lane dropped once nobody holds or waits on it
func (n *notices) leave(session string, l *lane) {
	l.mu.Unlock()
	n.mu.Lock()
	if l.users--; l.users == 0 && n.lanes[session] == l {
		delete(n.lanes, session)
	}
	n.mu.Unlock()
}

// Keeps where the session's notices go, for jobs recovered after a restart that came with none
func (n *notices) remember(session string, deliver Deliver) {
	if deliver == nil {
		return
	}
	n.mu.Lock()
	n.deliverers[session] = deliver
	n.mu.Unlock()
}

// Where the job's notices go, nil when nobody can be told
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

// Session the job belongs to now, which a handover changes
func (r *Jobs) sessionOf(j *Job) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return j.Session
}

// Output of a background process as the transform_terminal_output hooks hand it on, before it is masked: its exit code nil while it runs,
// the task that of the agent that started it, empty for a job not known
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

// How much of background processes the profile's user and agent are told
func mode(j *Job) string {
	return j.Config.GetString(terminalconfig.Notifications)
}

// Delivers one notice of the job at once. The completions of its session waiting in their batch go first, so no notice overtakes the end
// of a process that came before it
func (r *Jobs) send(j *Job, notice tools.Notice) {
	session := r.sessionOf(j)
	l := r.notes.enter(session)
	defer r.notes.leave(session, l)
	r.release(session, nil)
	r.tell(j, notice)
}

// Hands one notice of the job to where its notices go, the session's lane held
func (r *Jobs) tell(j *Job, notice tools.Notice) {
	if r.closing.Load() || mode(j) == terminalconfig.NotifyOff {
		return
	}
	deliver := r.target(j)
	if deliver == nil {
		log.Debug().Str("session_id", j.ID).Str("session", r.sessionOf(j)).Msg("Background process notice has nowhere to go")
		return
	}
	if err := deliver(notice); err != nil {
		log.Warn().Str("session_id", j.ID).Str("session", r.sessionOf(j)).Err(err).Msg("Background process notice could not reach its session")
	}
}

// Publishes the completion of a job that asked for one, batched with others of its session that end close by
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

// Delivers the session's batch of completions now, whatever is left of its window
func (r *Jobs) flush(session string) {
	l := r.notes.enter(session)
	defer r.notes.leave(session, l)
	r.release(session, nil)
}

// Delivers the session's batch of completions, those whose output the agent already read left out, the session's lane held. Given a batch,
// only while that one still waits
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
	var texts []string
	var failed []*Job
	for _, j := range live {
		texts = append(texts, r.completionText(j))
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
	r.tell(first, tools.Notice{Text: text, Title: title, Kind: kindCompletion, Resumes: true})
}

// Whether the job ended badly
func (j *Job) failed() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.reason == "lost" || j.reason == "failed_start" || j.reason == "exited" && (j.code == nil || *j.code != 0)
}

// completionReport returns the completions' title with each job's whole retained output, for the result and all notice modes.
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
		// The fence is longer than any run of backticks the output holds, so nothing it printed closes it
		fence := strings.Repeat("`", max(3, longestRun(tail, '`')+1))
		parts = append(parts, fence+"\n"+tail+"\n"+fence)
	}
	return strings.Join(parts, "\n\n")
}

// Length of the longest run of the rune in the text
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

// shortCommand returns the command on one line, one longer than shownCommand characters cut to its start
func shortCommand(command string) string {
	line := strs.Line(command)
	if utf8.RuneCountInString(line) > shownCommand {
		return strs.Head(line, shownCommand-3) + "..."
	}
	return line
}

// Most characters of a command a title shows
const shownCommand = 80

// Short title of one or more completions, as the user sees them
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

// How a completion's status reads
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

// Message a completion puts into the session
func (r *Jobs) completionText(j *Job) string {
	j.mu.Lock()
	output, cut := j.completionLocked()
	reason, source, code, attribution := j.reason, j.source, j.code, j.attributionLocked()
	j.mu.Unlock()
	output = r.Transform(context.Background(), j.Config, j, output, j.Command, code, j.Call)
	exit := "?"
	if code != nil {
		exit = strconv.Itoa(*code)
	}
	signal := ""
	if exit == "-15" || exit == "143" {
		signal = ", SIGTERM"
	}
	output = Redact(j.Config, output, j.Command, false)
	switch {
	case attribution != "" && utf8.RuneCountInString(output) > attributedChars:
		output = fmt.Sprintf("...(output trimmed to its last %d characters: a subagent started this process, and the live transcript of its "+
			"delegation shows that work. %s)\n%s", attributedChars, r.fullOutput(j), strs.Tail(output, attributedChars))
	case cut > 0:
		output = fmt.Sprintf("...(first %d characters cut. %s)\n%s", cut, r.fullOutput(j), output)
	}
	if attribution != "" {
		attribution += "\n"
	}
	return fmt.Sprintf("[IMPORTANT: Background process %s %s (exit code %s%s).\n%sCommand: %s\nOutput:\n%s]",
		j.ID, completionStatus(reason, source, exit), exit, signal, attribution, RedactCommand(j.Config, j.Command, false), output)
}

// Where the whole output of the job is read: the log action of the tool the plugin offering it named, as a call the model can make
func (r *Jobs) fullOutput(j *Job) string {
	if tool := r.t.logging(); tool != "" {
		return fmt.Sprintf("%s(action=\"log\", session_id=\"%s\") has the full output", tool, j.ID)
	}
	return "The log action of the process tool has the full output of " + j.ID
}

// Line saying who started the job when the agent hearing of it did not: the purpose a subagent handed it over with, otherwise the subagent
// that started it, the secrets of what the subagent wrote masked as the job's command is. Empty for a job of the session's own agent, read
// under the job's lock
func (j *Job) attributionLocked() string {
	if j.handoff != "" {
		return "Handed off to you by a subagent before it finished. Purpose: " + strs.Line(RedactCommand(j.Config, j.handoff, false))
	}
	return RedactCommand(j.Config, j.Attribution, false)
}

// Delivers a notice of the job while it runs, its title kept only for the modes that show running jobs to the user
func (r *Jobs) progress(j *Job, notice tools.Notice) {
	if mode(j) == terminalconfig.NotifyError {
		notice.Title = ""
	}
	r.send(j, notice)
}

// Arms periodic notices of the job's new output, answering the interval used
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

// One loop for every job's heartbeat, until the terminal closes as icebath stops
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

// Delivers the output since the last heartbeat, nothing when there is none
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
	// A heartbeat is model-facing: heartbeatChars is its context budget, and the text says how many earlier characters it left out.
	omitted := 0
	if n := utf8.RuneCountInString(output); n > heartbeatChars {
		omitted, output = n-heartbeatChars, strs.Tail(output, heartbeatChars)
	}
	output = r.Transform(context.Background(), j.Config, j, term.StripANSI(output), j.Command, nil, j.Call)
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
		// A watch match is model-facing: 20 lines and 2000 characters are its context budget, and the text says when it was truncated.
		output := r.Transform(context.Background(), j.Config, j, term.StripANSI(strings.Join(lines[:min(len(lines), 20)], "\n")), j.Command, nil, j.Call)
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

// Notice of the watch machinery about a job rather than its output, an early warning a surface that hides warnings runs without showing
func warning(message string) tools.Notice {
	return tools.Notice{Text: "[IMPORTANT: " + message + "]", Kind: kindInternal, Diagnostic: true}
}

// Whether a watch match may pass the breaker of every job together, the breaker's trip and release told to the job's session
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

// Wait and poll calls on a quiet running job, counted to turn its completion notice on
type waitPolicy struct {
	mu    sync.Mutex
	state map[string]waitEntry
	order []string
}

type waitEntry struct {
	total int
	count int
}

// Calls of this many in a row with no new output turn the notice on
const waitPromoteAfter = 2

func (w *waitPolicy) forget(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.state, id)
}

// Records one wait or poll that found the job running, answering how many in a row saw no new output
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

// Counts a wait or poll that found the job running and quiet, answering whether its notice should now be turned on
func (r *Jobs) Quiet(j *Job) bool {
	return r.policy.count(j) >= waitPromoteAfter
}

// Forgets the wait and poll count of a job no longer running quietly
func (r *Jobs) Unquiet(id string) {
	r.policy.forget(id)
}

// Turns the job's completion notice on unless it already ended, answering whether it did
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
		log.Info().Msgf("process %s: repeated wait or poll with no new output, so notify_on_complete was turned on", j.ID)
	}
	return true
}

// Whether the job's completion notice is on
func (j *Job) Notifies() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.notify
}

// Whether the profile lets background processes notify the agent at all
func (r *Jobs) Allowed(cfg *config.Config) bool {
	return cfg.GetString(terminalconfig.Notifications) != terminalconfig.NotifyOff
}

// Keeps where the session's notices go from now, for its jobs that came without one
func (r *Jobs) Remember(session string, deliver Deliver) {
	r.notes.remember(session, deliver)
}
