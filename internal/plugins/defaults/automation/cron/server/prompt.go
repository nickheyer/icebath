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

// Failure is the sentinel prefix on the first line of a job response that marks the run as failed.
const Failure = "[CRON_FAILURE]"

// hint is prepended to every scheduled job prompt to explain delivery, silence, failure, and scheduling rules.
const hint = "You are running a scheduled job. Your final answer is delivered automatically, so do not send it yourself with send_message or " +
	"any other tool. Write the report as your final answer. If there is nothing new to report, reply with " +
	"only " + runner.Silent + ", which suppresses delivery. Do not translate, reword, or add anything to that control token. If " +
	"this run failed, write only " + Failure + " on the first line and the reason on the following lines. Execute this existing job " +
	"now. Do not create or modify scheduled jobs if the task mentions future times like each " +
	"Monday or every day at 9; treat that text as context for this run.\n\n"

// contextBudget is the model's context budget, in characters, for another run's answer in a job's prompt. A longer answer keeps its start
// and its end, with the "[... cut ...]" marker between them.
const contextBudget = 8000

// answerHeading marks the start of the answer section in saved run output files.
const answerHeading = "\n## Answer\n"

// answerLength parses the answer length line in saved run outputs so answers can be extracted reliably from the end of the file.
var answerLength = regexp.MustCompile(` (?:Its answer is (\d+) characters? long|It gave no answer)\.$`)

// runTime states the wall-clock time of a run in the job's zone, so a morning run can tell itself from an evening retry: the system prompt
// carries only the date.
func runTime(now time.Time, loc *time.Location) string {
	now = now.In(loc)
	return "[CURRENT RUN TIME: " + now.Format("Monday, 2006-01-02 15:04 MST") + " (UTC" + now.Format("-07:00") + ")]\n\n"
}

// prompt assembles the full prompt for a job run and reports whether it includes external data beyond the user prompt. script is the
// output of the job's pre-run script, or broken the error and output of one that failed, which the run is asked to report. when is the
// run-time line, kept after the hint so the hint stays the same on every run.
func (s *Store) prompt(ctx context.Context, job *Job, jobs []*Job, script, broken, monitor, unseen, when string) (string, bool) {
	var b strings.Builder
	b.WriteString(hint)
	b.WriteString(when)
	if extra := strings.TrimSpace(job.ManualRunPrompt); extra != "" {
		fmt.Fprintf(&b, "## Run context\nThis run was started with the following context. Use it only for this run.\n\n%s\n\n", extra)
	}
	answers, notes := s.answers(job, jobs, unseen), s.notesSection(ctx, job.ID)
	b.WriteString(answers)
	b.WriteString(notes)
	if script != "" {
		fmt.Fprintf(&b, "## Script output\nA pre-run script produced the following output. Use it as context.\n\n```\n%s\n```\n\n", script)
	}
	if broken != "" {
		fmt.Fprintf(&b, "## Script error\nThe pre-run script that collects this job's data failed. Report this to the user.\n\n```\n%s\n```\n\n",
			broken)
	}
	if monitor != "" {
		b.WriteString(monitor)
		b.WriteString("\n\n")
	}
	b.WriteString(job.Prompt)
	return b.String(), script != "" || broken != "" || monitor != "" || answers != "" || notes != ""
}

// userPrompt returns the user-authored portion of the job prompt for strict threat scanning.
func userPrompt(job *Job) string {
	if extra := strings.TrimSpace(job.ManualRunPrompt); extra != "" {
		return job.Prompt + "\n\n## Run Context\n" + extra
	}
	return job.Prompt
}

// answers formats the latest non-empty answers from jobs listed in job.ContextFrom. unseen is the caveat added to the job's own last
// answer when that answer was not delivered (Scheduler.unseen).
func (s *Store) answers(job *Job, jobs []*Job, unseen string) string {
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
			intro := "This is the previous answer from this job. Continue from where it left off and omit items already reported."
			if unseen != "" {
				intro = "This is the previous answer from this job. " + unseen + " Continue from where it left off."
			}
			fmt.Fprintf(&b, "## Your last answer\n%s\n\n```\n%s\n```\n\n", intro, last)
		} else {
			fmt.Fprintf(&b, "## Answer from job %q\nThis is the latest answer from that job. Use it as context.\n\n```\n%s\n```\n\n",
				id, last)
		}
	}
	return b.String()
}

// lastAnswer returns the most recent non-silent answer from saved outputs for job id.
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

// answer extracts the answer text from a saved run output file, or returns empty if the run produced no deliverable answer.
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

// record formats a job run summary, prompt, and answer as markdown for disk storage.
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

// statusWords returns a short phrase describing a run outcome status.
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
	case statusMissed:
		return "was missed"
	}
	return status
}

// Scan checks a job prompt for injection or exfiltration patterns and returns a block reason if matched.
func Scan(text string) string {
	return scanPrompt(text)
}
