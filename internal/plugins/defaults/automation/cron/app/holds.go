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

// clock formats a timestamp as HH:MM when within 24 hours, or with day and month otherwise.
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

// apartWords returns a sentence describing an active provider rate-limit delay or unreachable-model retry, or empty if neither applies.
func apartWords(job *cronv1.Job) string {
	switch {
	case job.GetHeldBy() != "":
		return "Delayed by " + plain(job.GetHeldBy()) + " rate limit until " + clock(job.GetHeldUntil()) +
			". Missed runs will follow the catch-up setting once the limit clears."
	case job.GetRetryAt() != nil:
		return fmt.Sprintf("Model unreachable; retrying %s (attempt %d of %d).", strs.Relative(timeOf(job.GetRetryAt())),
			job.GetRetryAttempt(), job.GetRetries())
	}
	return ""
}

// lifting returns the confirmation prompt for clearing a provider rate-limit delay.
func lifting(provider string) cards.Question {
	return cards.Question{Text: "Lift delay on " + plain(provider) + "? Queued jobs will resume on the next check and fail again if the " +
		"limit is still active.", Verb: "Lift"}
}

// lift prompts for confirmation and clears an active provider delay.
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
