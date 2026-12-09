package app

import (
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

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

// apartWords says in a sentence what sets the job's next run apart from its schedule: the hold on its provider, or the retry after the
// model could not be reached. It returns empty text when neither applies
func apartWords(job *cronv1.Job) string {
	switch {
	case job.GetHeldBy() != "":
		return "The " + plain(job.GetHeldBy()) + " limit is delaying it until " + clock(job.GetHeldUntil()) +
			". When the limit lifts, its missed run follows its catch-up setting."
	case job.GetRetryAt() != nil:
		return fmt.Sprintf("The model could not be reached, so it runs again %s, try %d of %d.", strs.Relative(timeOf(job.GetRetryAt())),
			job.GetRetryAttempt(), job.GetRetries())
	}
	return ""
}

// lifting is the question asked along the bottom of the list before the provider's hold lifts
func lifting(provider string) cards.Question {
	return cards.Question{Text: "Lift the delay on " + plain(provider) + "? Its jobs run again at the next check, and fail again if its " +
		"limit has not lifted yet.", Verb: "Lift"}
}

// Lifts the provider's hold after the question, so its jobs run again at the next look
func (j *jobs) lift(provider string) tea.Cmd {
	if provider == "" {
		return nil
	}
	j.list.Confirm(lifting(provider), func() tea.Cmd {
		j.hub.Busy("Lifting...")
		return tui.Call(j.hub, func() (*cronv1.LiftResponse, error) {
			return j.service.Lift(j.kit.Env.Ctx, &cronv1.LiftRequest{Profile: j.profile, Provider: provider})
		}, func(response *cronv1.LiftResponse) tea.Cmd {
			return tea.Batch(j.hub.Done(response.GetSaid()), j.load(nil))
		})
	})
	return nil
}
