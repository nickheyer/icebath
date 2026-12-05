package app

import (
	"cmp"
	"fmt"
	"strconv"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// attempts lists every attempt for the job's runs and result deliveries, newest first, from the runner's ledger: when it happened, how and
// why it ended, its tokens and cost, and where a result went. Opening an attempt shows it in full
func (j *jobs) attempts(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading attempts for " + job.GetTitle() + "...")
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
		return j.kit.PickFrom(j.hub, job.GetTitle()+" attempts", nil, "Read", choices, "", func(choice tui.Choice) tea.Cmd {
			for _, a := range attempts {
				if a.GetId() == choice.ID {
					return j.hub.Push(j.attempt(job.GetTitle()+" · "+choice.Title, a))
				}
			}
			return nil
		})
	})
}

// attempt returns a page that shows one attempt in full: its labeled values as kit facts at the page width, then its error.
func (j *jobs) attempt(title string, a *runnerv1.Attempt) *cards.Page {
	at := func(stamp *timestamppb.Timestamp) string {
		if stamp == nil {
			return ""
		}
		return stamp.AsTime().Local().Format("2006-01-02 15:04:05")
	}
	exit, tokens := "", ""
	if a.GetExited() {
		exit = strconv.Itoa(int(a.GetExit()))
	}
	if a.GetInputTokens()+a.GetOutputTokens() > 0 {
		tokens = fmt.Sprintf("%d in, %d out, cost %.4f", a.GetInputTokens(), a.GetOutputTokens(), a.GetCost())
	}
	facts := []render.Fact{{Label: "Status", Value: a.GetStatus()}, {Label: "Due", Value: at(a.GetScheduled())},
		{Label: "Started", Value: at(a.GetStarted())}, {Label: "Ended", Value: at(a.GetFinished())},
		{Label: "Exit code", Value: exit}, {Label: "Tokens", Value: tokens}, {Label: "Session", Value: a.GetSession()},
		{Label: "Delivered to", Value: a.GetAddress()}, {Label: "Outcome", Value: a.GetOutcome()}}
	var failed []string
	if a.GetError() != "" {
		failed = []string{render.Warm(strs.Full(a.GetError()), j.kit.Env.Theme)}
	}
	return cards.NewPage(j.kit.Env, cards.PageSpec{Title: title, Key: "cron.attempt", Lines: func(w int) []string {
		return render.Blocks(render.Facts(facts, w, j.kit.Env.Theme), failed)
	}})
}
