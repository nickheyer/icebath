package app

import (
	"cmp"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Each attempt of the job's runs and of the tries of their results, newest first, as the one ledger of the runner keeps them: when, how it
// ended and why, the tokens and cost it took, where a result went; one opened to read it whole
func (j *jobs) attempts(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading the attempts of " + job.GetTitle() + "...")
	return tui.Call(j.hub, func() (*runnerv1.AttemptsResponse, error) {
		return j.runners.Attempts(j.kit.Env.Ctx, &runnerv1.AttemptsRequest{Profile: j.profile, Origin: job.GetId(), Limit: 200})
	}, func(read *runnerv1.AttemptsResponse) tea.Cmd {
		j.hub.Quiet()
		attempts := read.GetAttempts()
		if len(attempts) == 0 {
			return j.hub.Done(job.GetTitle() + " has no attempts in the ledger yet.")
		}
		choices := make([]tui.Choice, len(attempts))
		for i, a := range attempts {
			what := fmt.Sprintf("Run, attempt %d", a.GetNumber())
			if a.GetKind() == "delivery" {
				what = fmt.Sprintf("Result to %s, try %d", a.GetAddress(), a.GetNumber())
			}
			choices[i] = tui.Choice{ID: a.GetId(), Title: render.Relative(a.GetClaimed().AsTime()) + " · " + what,
				Detail: strs.Capital(cmp.Or(a.GetOutcome(), a.GetStatus()))}
		}
		return j.kit.PickFrom(j.hub, "Attempts of "+job.GetTitle(), nil, "Read", choices, "", func(choice tui.Choice) tea.Cmd {
			for _, a := range attempts {
				if a.GetId() == choice.ID {
					return j.hub.Push(j.output(job.GetTitle()+" · "+choice.Title, attemptText(a)))
				}
			}
			return nil
		})
	})
}

// An attempt as a person reads it whole
func attemptText(a *runnerv1.Attempt) string {
	lines := []string{"Status: " + a.GetStatus()}
	if a.GetScheduled() != nil {
		lines = append(lines, "Due: "+a.GetScheduled().AsTime().Local().Format("2006-01-02 15:04:05"))
	}
	if a.GetStarted() != nil {
		lines = append(lines, "Started: "+a.GetStarted().AsTime().Local().Format("2006-01-02 15:04:05"))
	}
	if a.GetFinished() != nil {
		lines = append(lines, "Ended: "+a.GetFinished().AsTime().Local().Format("2006-01-02 15:04:05"))
	}
	if a.GetExited() {
		lines = append(lines, fmt.Sprintf("Exit code: %d", a.GetExit()))
	}
	if a.GetInputTokens()+a.GetOutputTokens() > 0 {
		lines = append(lines, fmt.Sprintf("Tokens: %d in, %d out, cost %.4f", a.GetInputTokens(), a.GetOutputTokens(), a.GetCost()))
	}
	if a.GetSession() != "" {
		lines = append(lines, "Session: "+a.GetSession())
	}
	if a.GetAddress() != "" {
		lines = append(lines, "Place: "+a.GetAddress())
	}
	if a.GetOutcome() != "" {
		lines = append(lines, "Results: "+a.GetOutcome())
	}
	if a.GetError() != "" {
		lines = append(lines, "", strs.Full(a.GetError()))
	}
	return strings.Join(lines, "\n")
}
