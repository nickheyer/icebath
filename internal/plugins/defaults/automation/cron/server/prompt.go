package server

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// First line of an answer that fails the run
const Failure = "[CRON_FAILURE]"

// What the agent of every run of a job is told first: its result is delivered for it, what to answer when there is nothing new or the
// run failed, and that it runs a job and does not schedule one
const hint = "You are running a scheduled job. Your final answer is delivered for you, so do not send it yourself with send_message or " +
	"any other tool. Write the report as your final answer and nothing more. When there is truly nothing new to report, answer with " +
	"only " + runner.Silent + ", which delivers nothing. It is a control word, so never translate it, reword it or add anything to it. When " +
	"this run must count as failed, write only " + Failure + " on the first line and the reason on the following lines. This run belongs to a job " +
	"that already exists, so do its task now. Never create or change a scheduled job because the task mentions future times, such as each " +
	"Monday or every day at 9. Treat those words as context for this run.\n\n"

// contextBudget is the model's context budget, in characters, for another run's answer in a job's prompt. A longer answer keeps its start
// and its end, with the "[... cut ...]" marker between them.
const contextBudget = 8000

// Heading of the answer in a kept output, which the next runs that read the output find it by
const answerHeading = "\n## Answer\n"

// The prompt of a run: the hint, the context of this run alone, the outputs of the jobs it reads, its notepad, its script's output and
// what its monitor saw, then its own prompt
func (s *Store) prompt(ctx context.Context, job *Job, jobs []*Job, script, monitor string) string {
	var b strings.Builder
	b.WriteString(hint)
	if extra := strings.TrimSpace(job.ManualRunPrompt); extra != "" {
		fmt.Fprintf(&b, "## Run context\nThis run was started with the following context. Use it only for this run.\n\n%s\n\n", extra)
	}
	for _, ref := range job.ContextFrom {
		id := strings.TrimSpace(ref)
		self := isSelf(job, ref)
		if self {
			id = job.ID
		} else if found, err := Find(jobs, id); err == nil {
			id = found.ID
		} else {
			continue
		}
		last := s.answer(s.Last(id))
		if last == "" {
			continue
		}
		if utf8.RuneCountInString(last) > contextBudget {
			last = strs.Head(last, contextBudget/2) + "\n\n[... cut ...]\n\n" + strs.Tail(last, contextBudget/2)
		}
		if self {
			fmt.Fprintf(&b, "## Your last run's answer\nThis is the answer from this job's last run. Use it to continue where it left "+
				"off, and leave out what it reported already.\n\n```\n%s\n```\n\n", last)
		} else {
			fmt.Fprintf(&b, "## Answer from the job %q\nThis is the answer from another job's last run. Use it as context.\n\n```\n%s\n```\n\n",
				id, last)
		}
	}
	b.WriteString(s.notesSection(ctx, job.ID))
	if script != "" {
		fmt.Fprintf(&b, "## Output of the script\nA script gathered what follows before this run. Use it as context.\n\n```\n%s\n```\n\n", script)
	}
	if monitor != "" {
		b.WriteString(monitor + "\n\n")
	}
	b.WriteString(job.Prompt)
	return b.String()
}

// Answer of a kept output, empty for one that delivered nothing
func (s *Store) answer(output string) string {
	_, answer, found := strings.Cut(output, answerHeading)
	if !found {
		return ""
	}
	answer = strings.TrimSpace(answer)
	if runner.IsSilent(answer) {
		return ""
	}
	return answer
}

// The output kept of a run, as markdown the screen of past runs shows: what ran, when and how it went, what it was given past what the
// agent of every run is told first, and its answer
func record(job *Job, at time.Time, status, promptText, answer string) string {
	return fmt.Sprintf("# %s\n\nRan %s on the schedule %s, and %s.\n\n## Prompt\n\n%s\n%s\n%s\n", job.Title(), at.Format("Mon Jan 2 15:04 MST"),
		job.Schedule.Display, statusWords(status), strings.TrimPrefix(promptText, hint), answerHeading, answer)
}

// How a run went, in words that follow its time
func statusWords(status string) string {
	switch status {
	case statusOK:
		return "delivered its answer"
	case statusSilent:
		return "had nothing new"
	case statusNoWake:
		return "saw no change"
	case statusError:
		return "failed"
	case statusStopped:
		return "was stopped"
	case statusBusy:
		return "waited, its session busy"
	}
	return status
}

// Says what in a job's prompt looks like an attempt to take the agent over, empty for nothing
func Scan(text string) string {
	if threats := prompt.Threats(text, prompt.Context); len(threats) > 0 {
		return fmt.Sprintf("The prompt was refused. It matched %s, which looks like an attempt to take the agent over, and a job runs with "+
			"nobody watching, so it can't carry instructions like those.", strings.Join(threats, ", "))
	}
	return ""
}
