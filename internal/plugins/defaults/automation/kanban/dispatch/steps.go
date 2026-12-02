package dispatch

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters of what a tool call works on, and of the first line of what a tool gave back, a line of the log shows
const (
	subjectLength = 120
	resultLength  = 300
)

// How often the run of a worker that takes steps is noted as making progress
const beatEvery = time.Minute

// Layout of the time each line of a task's log starts with
const stampLayout = "2006-01-02 15:04:05"

// Hands each step of the turn to its log without waiting: the questions the worker asks and the session it goes on in are kept at once,
// and a step that finds the log behind is counted as missed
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

// Writes the steps of the turn to the task's log as they come with the steps it missed, binds the run to the session the turn goes on in
// as soon as a step shows it, the one a compression moved the worker on to among them, and notes on the run that the worker makes progress
func (a *attempt) record(ran *runner.Run, steps <-chan runner.Step, done chan<- struct{}) {
	defer close(done)
	for step := range steps {
		a.bind(cmp.Or(step.Continued, ran.Current()))
		a.beat()
		a.log(append(a.missed(), entries(step)...)...)
	}
	a.log(a.missed()...)
}

// Line of the log telling how many steps it missed since the last, none when it missed none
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

// Lines of the log a step makes: what the agent wrote and each tool it called with what the call works on, the first line of what a tool
// gave back, or a notice; none for a step of another kind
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
			if subject := strs.Head(def.SubjectOf(call.GetArguments()), subjectLength); subject != "" {
				line += " " + subject
			}
			lines = append(lines, line)
		}
	case sessionsv1.Role_ROLE_TOOL:
		first, _, _ := strings.Cut(strings.TrimSpace(said.GetText()), "\n")
		lines = append(lines, "← "+cmp.Or(said.GetToolName(), "tool")+": "+strs.Clip(strings.TrimSpace(first), resultLength))
	}
	return lines
}

// Notes on the run that the worker made progress, at most once a minute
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
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("A sign of progress of a worker was not noted on its run")
	}
}

// Takes the comments written on the task since the last look by anyone but the worker and the dispatcher, to tell the worker
func (a *attempt) collect() {
	comments, err := a.store.Comments(a.quiet, a.task.ID)
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("The comments of a task could not be read for its worker")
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

// Steers the running reply with the comments people wrote on the task since the last look; those it can't take, no reply running in the
// session, wait for the next turn
func (a *attempt) steer() {
	a.collect()
	a.mu.Lock()
	session, waiting := a.session, slices.Clone(a.waiting)
	a.mu.Unlock()
	if session == "" || len(waiting) == 0 {
		return
	}
	took, err := a.dispatcher.host.Steer(a.quiet, session, notesText(waiting))
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("A worker could not be steered with the comments on its task")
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

// The text of the next turn with the comments that wait to be told after it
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

// Adds the lines to the log of the attempt's task
func (a *attempt) log(lines ...string) { logged(a.store, a.task.ID, lines...) }

// Adds the lines to the log of the task, each stamped with the time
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
		log.Debug().Str("board", store.Slug()).Str("task", task).Err(err).Msg("Lines of a task's log could not be written")
	}
}
