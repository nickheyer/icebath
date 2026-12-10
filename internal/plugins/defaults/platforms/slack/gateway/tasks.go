package gateway

import (
	"context"
	"errors"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// cardTitle is Slack's 256-character limit for a plan_update or task_update chunk. Longer titles are truncated with "...".
const cardTitle = 256

// taskStatus maps gateway task states to Slack task card statuses.
var taskStatus = map[string]slack.TaskCardStatus{gateway.TaskRunning: slack.TaskCardStatusInProgress,
	gateway.TaskDone: slack.TaskCardStatusComplete, gateway.TaskFailed: slack.TaskCardStatusError}

// Tasks streams a plan card in the thread showing the plan title and current task states. Cards require a thread and streaming support.
func (a *app) Tasks(ctx context.Context, place gateway.Chat, title string, tasks []gateway.Task) error {
	if place.Thread == "" {
		return gateway.ErrNoCard
	}
	if a.unstreamed.Load() {
		return errors.New("Slack streaming is unavailable for this app; task cards require it.")
	}
	chunks := []slack.StreamChunk{slack.NewPlanUpdateChunk(strs.Fit(strs.Line(title), cardTitle, "..."))}
	for _, task := range tasks {
		chunk := slack.NewTaskUpdateChunk(strs.Filled(task.ID, "task"), strs.Fit(strs.Filled(strs.Line(task.Title), task.ID, "task"), cardTitle, "..."))
		status, known := taskStatus[task.Status]
		if !known {
			status = slack.TaskCardStatusInProgress
		}
		chunk.Status = status
		chunks = append(chunks, chunk)
	}
	w := a.at(place)
	a.mu.Lock()
	card, shown := a.cards.get(spot(place))
	a.mu.Unlock()
	for try := 0; ; try++ {
		if !shown {
			options := []slack.MsgOption{slack.MsgOptionTS(place.Thread), slack.MsgOptionTaskDisplayMode(slack.TaskDisplayModePlan)}
			_, ts, err := w.api.StartStreamContext(ctx, place.ID, append(options, a.recipients(w, place)...)...)
			if err != nil {
				a.streamless(err)
				return err
			}
			card, shown = ts, true
			a.mu.Lock()
			a.cards.put(spot(place), card, threadKept)
			a.mu.Unlock()
		}
		_, _, err := w.api.AppendStreamContext(ctx, place.ID, card, slack.MsgOptionChunks(chunks...))
		if refused, ok := errors.AsType[slack.SlackErrorResponse](err); ok && refused.Err == "message_not_in_streaming_state" && try == 0 {
			// Slack closed the card stream; continue in a new card.
			shown = false
			continue
		}
		return err
	}
}

// TasksDone stops the active task card stream for a completed reply.
func (a *app) TasksDone(ctx context.Context, place gateway.Chat) {
	a.mu.Lock()
	card, shown := a.cards.get(spot(place))
	a.cards.forget(spot(place))
	a.mu.Unlock()
	if !shown {
		return
	}
	_, _, err := a.at(place).api.StopStreamContext(ctx, place.ID, card)
	if refused, ok := errors.AsType[slack.SlackErrorResponse](err); err != nil && !(ok && refused.Err == "message_not_in_streaming_state") {
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to finalize Slack task card")
	}
}
