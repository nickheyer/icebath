package app

import (
	tea "charm.land/bubbletea/v2"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// until prompts for a timestamp to pause a scheduled job, schedule a paused job's resumption, or re-run a completed one-time job.
func (j *jobs) until(job *cronv1.Job) tea.Cmd {
	title, submit := "Pause until", "Pause"
	switch job.GetState() {
	case "paused":
		title, submit = "Resume at", "Resume"
	case "completed":
		title, submit = "Run again at", "Schedule"
	}
	return j.kit.Ask(j.hub, title, cards.Field{ID: "until", Label: "When"}, submit, func(text string) tea.Cmd {
		busy := map[string]string{"Pause": "Pausing...", "Resume": "Resuming...", "Schedule": "Scheduling..."}[submit]
		return j.call(busy, func() (*cronv1.JobResponse, error) {
			request := &cronv1.JobRequest{Profile: j.profile, Id: job.GetId(), Until: text}
			if job.GetState() == "scheduled" {
				return j.service.Pause(j.kit.Env.Ctx, request)
			}
			return j.service.Resume(j.kit.Env.Ctx, request)
		})
	})
}

// pausedWords returns detail lines describing any scheduled resume time or pinned model configuration.
func pausedWords(job *cronv1.Job) []string {
	var lines []string
	if until := job.GetResumeAt(); until != nil && job.GetState() == "paused" {
		lines = append(lines, "Paused until "+clock(until)+", then resuming automatically.")
	}
	if job.GetPinned() {
		held := plain(job.GetModel())
		switch {
		case held == "":
			held = "the default model on " + plain(job.GetProvider())
		case job.GetProvider() != "":
			held += " on " + plain(job.GetProvider())
		}
		lines = append(lines, "Pinned to "+held+" with no fallback models, ignoring main model changes.")
	}
	return lines
}
