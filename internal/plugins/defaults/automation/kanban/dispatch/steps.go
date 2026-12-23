package dispatch

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Minimum interval between progress heartbeats recorded on an active run.
const beatEvery = time.Minute

// Timestamp layout for task log lines.
const stampLayout = "2006-01-02 15:04:05"

// watch returns a non-blocking step callback that captures questions and session continuations and queues steps for logging.
func (a *attempt) watch(steps chan<- runner.Step) func(step runner.Step) {
	return func(step runner.Step) {
		a.mu.Lock()
		if step.Questions != nil && len(step.Questions.Questions) > 0 {
			asked := make([]string, 0, len(step.Questions.Questions))
			for _, question := range step.Questions.Questions {
				asked = append(asked, strs.Line(question.Text))
			}
			a.questions = asked
		}
		if step.Continued != "" {
			a.session = step.Continued
		}
		a.mu.Unlock()
		select {
		case steps <- step:
		default:
			a.mu.Lock()
			a.dropped++
			a.mu.Unlock()
		}
	}
}

// record writes turn steps to the task log, updates the bound session ID, and records periodic heartbeats.
func (a *attempt) record(ran *runner.Run, steps <-chan runner.Step, done chan<- struct{}) {
	defer close(done)
	for step := range steps {
		a.bind(cmp.Or(step.Continued, ran.Current()))
		a.beat()
		a.log(append(a.missed(), entries(step)...)...)
	}
	a.log(a.missed()...)
}

// missed returns a summary line for dropped steps since the last check, or nil if none were dropped.
func (a *attempt) missed() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dropped == 0 {
		return nil
	}
	line := fmt.Sprintf("[%d steps dropped]", a.dropped)
	a.dropped = 0
	return []string{line}
}

// entries formats a runner step into task log lines for assistant text, tool calls, tool names, or notices.
func entries(step runner.Step) []string {
	if step.Notice != "" {
		return []string{step.Notice}
	}
	said := step.Message
	if said == nil {
		return nil
	}
	var lines []string
	switch said.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		if text := strings.TrimSpace(said.GetText()); text != "" {
			lines = append(lines, text)
		}
		for _, call := range said.GetToolCalls() {
			def := tools.Def{Name: call.GetName()}
			line := "→ " + call.GetName()
			if subject := def.SubjectOf(cmp.Or(call.GetShown(), call.GetArguments())); subject != "" {
				line += " " + subject
			}
			lines = append(lines, line)
		}
	case sessionsv1.Role_ROLE_TOOL:
		// Omit tool output from the task log. Full results are kept in the worker session.
		lines = append(lines, "← "+cmp.Or(said.GetToolName(), "tool"))
	}
	return lines
}

// beat records a run heartbeat at most once per beatEvery interval.
func (a *attempt) beat() {
	a.mu.Lock()
	due := time.Since(a.beaten) >= beatEvery
	if due {
		a.beaten = time.Now()
	}
	a.mu.Unlock()
	if !due {
		return
	}
	if err := a.store.Beat(a.quiet, a.task.ID, a.run.ID, "", false); err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("Failed to record worker progress heartbeat")
	}
}

// collect fetches new external task comments since the last check and queues them for worker delivery.
func (a *attempt) collect() {
	comments, err := a.store.Comments(a.quiet, a.task.ID)
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("Failed to read task comments for worker")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, comment := range comments {
		if comment.ID <= a.seen {
			continue
		}
		a.seen = comment.ID
		if a.heard(comment) {
			a.waiting = append(a.waiting, comment)
		}
	}
}

// steer injects queued task comments into an active reply, leaving undelivered comments for the next turn.
func (a *attempt) steer() {
	a.collect()
	a.mu.Lock()
	session, waiting, by := a.session, slices.Clone(a.waiting), a.by
	a.mu.Unlock()
	// If a comment transferred task attribution to another chat sender, defer delivery until the next turn runs under them.
	if session == "" || len(waiting) == 0 || a.current().By != by {
		return
	}
	took, err := a.dispatcher.host.Steer(a.quiet, session, notesText(waiting))
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("Failed to steer worker with task comments")
		return
	}
	if !took {
		return
	}
	a.mu.Lock()
	a.waiting = a.waiting[len(waiting):]
	a.mu.Unlock()
	a.log(fmt.Sprintf("Steered the worker with %s.", strs.Count(len(waiting), "comment")))
}

// told appends any queued comments to the next turn's prompt text and clears the queue.
func (a *attempt) told(text string) string {
	a.collect()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.waiting) == 0 {
		return text
	}
	text += "\n\n" + notesText(a.waiting)
	a.waiting = nil
	return text
}

// log appends lines to the task log.
func (a *attempt) log(lines ...string) { logged(a.store, a.task.ID, lines...) }

// logged writes timestamped lines to the task log.
func logged(store *board.Store, task string, lines ...string) {
	if len(lines) == 0 {
		return
	}
	stamp := "[" + time.Now().Format(stampLayout) + "] "
	stamped := make([]string, len(lines))
	for i, line := range lines {
		stamped[i] = stamp + line
	}
	if err := store.Append(task, stamped...); err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", task).Err(err).Msg("Failed to write task log lines")
	}
}
