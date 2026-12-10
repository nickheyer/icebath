package server

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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

// Sentence that ends the first paragraph of a kept output with the length of its answer, which the answer is read back by from the end of
// the output, however the prompt or the answer itself is written
var answerLength = regexp.MustCompile(` (?:Its answer is (\d+) characters? long|It gave no answer)\.$`)

// The prompt of a run: the hint, the context of this run alone, the outputs of the jobs it reads, its notepad, its script's output and
// what its monitor saw, then its own prompt. The second result says whether it carries data besides what the user gave it, read in the
// same pass: data may quote commands, so such a prompt is scanned with the rows prose can't trip
func (s *Store) prompt(ctx context.Context, job *Job, jobs []*Job, script, monitor string) (string, bool) {
	var b strings.Builder
	b.WriteString(hint)
	if extra := strings.TrimSpace(job.ManualRunPrompt); extra != "" {
		fmt.Fprintf(&b, "## Run context\nThis run was started with the following context. Use it only for this run.\n\n%s\n\n", extra)
	}
	answers, notes := s.answers(job, jobs), s.notesSection(ctx, job.ID)
	b.WriteString(answers)
	b.WriteString(notes)
	if script != "" {
		fmt.Fprintf(&b, "## Output of the script\nA script gathered what follows before this run. Use it as context.\n\n```\n%s\n```\n\n", script)
	}
	if monitor != "" {
		b.WriteString(monitor + "\n\n")
	}
	b.WriteString(job.Prompt)
	return b.String(), script != "" || monitor != "" || answers != "" || notes != ""
}

// What the user gave a run, which a run scans with the strict rows: the job's prompt and the context given for this run alone
func userPrompt(job *Job) string {
	if extra := strings.TrimSpace(job.ManualRunPrompt); extra != "" {
		return job.Prompt + "\n\n## Run Context\n" + extra
	}
	return job.Prompt
}

// The answers of the jobs the job reads, the newest each gave, each under its heading, empty when none of them has one
func (s *Store) answers(job *Job, jobs []*Job) string {
	var b strings.Builder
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
		last := s.lastAnswer(id)
		if last == "" {
			continue
		}
		if utf8.RuneCountInString(last) > contextBudget {
			last = strs.Head(last, contextBudget/2) + "\n\n[... cut ...]\n\n" + strs.Tail(last, contextBudget/2)
		}
		if self {
			fmt.Fprintf(&b, "## Your last answer\nThis is the answer of this job's last run that gave one. Use it to continue where it left "+
				"off, and leave out what it reported already.\n\n```\n%s\n```\n\n", last)
		} else {
			fmt.Fprintf(&b, "## Answer from the job %q\nThis is the answer of that job's last run that gave one. Use it as context.\n\n```\n%s\n```\n\n",
				id, last)
		}
	}
	return b.String()
}

// The answer of the newest kept run of the job that has one: a run with nothing to deliver is passed over for the run before it. Empty when
// no kept run has one
func (s *Store) lastAnswer(id string) string {
	runs, _ := s.Runs(id)
	for _, run := range runs {
		data, err := os.ReadFile(run.Path)
		if err != nil {
			continue
		}
		if answer := s.answer(string(data)); answer != "" {
			return answer
		}
	}
	return ""
}

// Answer of a kept output, read from the end of the output by the length its first paragraph gives. Empty for a run that delivered
// nothing: one that had nothing new, a reply only explaining why its turn ended without an answer included (runner.Reply.Explained), a
// silent answer, and an output whose answer is not where its first paragraph says
func (s *Store) answer(output string) string {
	head, _, found := strings.Cut(output, "\n\n## Prompt\n\n")
	if !found {
		return ""
	}
	ran := head[strings.LastIndex(head, "\n")+1:]
	length := answerLength.FindStringSubmatch(ran)
	if length == nil || strings.HasSuffix(strings.TrimSuffix(ran, length[0]), ", and "+statusWords(statusSilent)+".") {
		return ""
	}
	size, _ := strconv.Atoi(length[1])
	body, ended := strings.CutSuffix(output, "\n")
	if !ended {
		return ""
	}
	start := len(body)
	for range size {
		if start == 0 {
			return ""
		}
		_, n := utf8.DecodeLastRuneInString(body[:start])
		start -= n
	}
	if !strings.HasSuffix(body[:start], answerHeading+"\n") {
		return ""
	}
	answer := strings.TrimSpace(body[start:])
	if runner.IsSilent(answer) {
		return ""
	}
	return answer
}

// The output kept of a run, as markdown the screen of past runs shows: what ran, when and how it went and how long its answer is, what it
// was given past what the agent of every run is told first, and its answer
func record(job *Job, at time.Time, status, promptText, answer string) string {
	answer = strings.ToValidUTF8(answer, "�")
	length := "It gave no answer."
	switch n := utf8.RuneCountInString(answer); n {
	case 0:
	case 1:
		length = "Its answer is 1 character long."
	default:
		length = fmt.Sprintf("Its answer is %d characters long.", n)
	}
	return fmt.Sprintf("# %s\n\nRan %s on the schedule %s, and %s. %s\n\n## Prompt\n\n%s\n%s\n%s\n", strs.Line(job.Title()),
		at.Format("Mon Jan 2 15:04 MST"), strs.Line(job.Schedule.Display), statusWords(status), length, strings.TrimPrefix(promptText, hint),
		answerHeading, answer)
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
	return scanPrompt(text)
}
