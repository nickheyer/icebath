package app

import (
	tea "charm.land/bubbletea/v2"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// Asks the time the job resumes at and sends it: a running job is paused until then, a paused one resumes then, and a one-time job that
// ran runs once more then
func (j *jobs) until(job *cronv1.Job) tea.Cmd {
	title, submit := "Pause until", "Pause"
	switch job.GetState() {
	case "paused":
		title, submit = "Resume at", "Resume"
	case "completed":
		title, submit = "Run again at", "Schedule"
	}
	return j.kit.Ask(j.hub, title, cards.Field{ID: "until", Label: "When", Placeholder: "3h, 9am, tomorrow 9am or 2026-12-02T09:00",
		Help: "A length from now, a time of day at its next coming, or a date and time."}, submit, func(text string) tea.Cmd {
		busy := map[string]string{"Pause": "Pausing…", "Resume": "Resuming…", "Schedule": "Scheduling…"}[submit]
		return j.call(busy, func() (*cronv1.JobResponse, error) {
			request := &cronv1.JobRequest{Profile: j.profile, Id: job.GetId(), Until: text}
			if job.GetState() == "scheduled" {
				return j.service.Pause(j.kit.Env.Ctx, request)
			}
			return j.service.Resume(j.kit.Env.Ctx, request)
		})
	})
}

// What the job's pause and its pin say, a line each: paused until when, and the model it is held to; none for neither
func pausedWords(job *cronv1.Job) []string {
	var lines []string
	if until := job.GetResumeAt(); until != nil && job.GetState() == "paused" {
		lines = append(lines, "Paused until "+clock(until)+", when it resumes by itself.")
	}
	if job.GetPinned() {
		held := job.GetModel()
		switch {
		case held == "":
			held = "the default model of " + job.GetProvider()
		case job.GetProvider() != "":
			held += " on " + job.GetProvider()
		}
		lines = append(lines, "Pinned to "+held+", whatever the main model becomes, with no fallback models.")
	}
	return lines
}
