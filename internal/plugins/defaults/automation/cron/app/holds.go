package app

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Line above the rows: why the scheduler the settings name does not decide, and each provider whose limit holds jobs, with when it lifts
func (j *jobs) banner() string {
	lines := []string{}
	if j.unheld != "" {
		lines = append(lines, j.unheld)
	}
	for _, h := range j.holds {
		if h.GetHeld() == 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("The limit of %s holds %s until %s.", h.GetProvider(), strs.Count(int(h.GetHeld()), "job"),
			clock(h.GetUntil())))
	}
	return strings.Join(lines, " ")
}

// Time of day the moment comes at, with its day when it is not within a day of now
func clock(stamp *timestamppb.Timestamp) string {
	at := timeOf(stamp)
	if at.IsZero() {
		return ""
	}
	if d := time.Until(at); d > -24*time.Hour && d < 24*time.Hour {
		return at.Local().Format("15:04")
	}
	return at.Local().Format("Mon Jan 2 15:04")
}

// What sets the job's next run apart from its schedule, in a sentence: the hold on its provider, or the run again its ladder waits for;
// empty for neither
func apartWords(job *cronv1.Job) string {
	switch {
	case job.GetHeldBy() != "":
		return "The limit of " + job.GetHeldBy() + " holds it until " + clock(job.GetHeldUntil()) +
			". Its missed run goes as its catch-up says once the limit lifts."
	case job.GetRetryAt() != nil:
		return fmt.Sprintf("The model could not be reached, so it runs again %s, try %d of %d.", render.Relative(timeOf(job.GetRetryAt())),
			job.GetRetryAttempt(), job.GetRetries())
	}
	return ""
}

// Lifts the provider's hold after the question, so its jobs run again at the next look
func (j *jobs) lift(provider string) tea.Cmd {
	if provider == "" {
		return nil
	}
	j.list.Confirm(cards.Question{Text: "Lift the hold on " + provider + "? Its jobs run again at the next look, and fail again if its limit " +
		"did not lift yet.", Verb: "Lift"}, func() tea.Cmd {
		j.hub.Busy("Lifting...")
		return tui.Call(j.hub, func() (*cronv1.LiftResponse, error) {
			return j.service.Lift(j.kit.Env.Ctx, &cronv1.LiftRequest{Profile: j.profile, Provider: provider})
		}, func(response *cronv1.LiftResponse) tea.Cmd {
			return tea.Batch(j.hub.Done(response.GetSaid()), j.load(nil))
		})
	})
	return nil
}
