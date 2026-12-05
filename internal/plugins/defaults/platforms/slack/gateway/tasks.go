package gateway

import (
	"context"
	"errors"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// cardTitle is Slack's documented 256 character limit for a plan_update or task_update chunk. A title can't be split, so a longer one is
// cut at the limit with "...".
const cardTitle = 256

// How a task of a card shows in Slack, by how the host says it stands
var taskStatus = map[string]slack.TaskCardStatus{gateway.TaskRunning: slack.TaskCardStatusInProgress,
	gateway.TaskDone: slack.TaskCardStatusComplete, gateway.TaskFailed: slack.TaskCardStatusError}

// Shows the tasks of the reply under way as the plan of a card Slack streams in the thread: begun with the first of them, then given
// the plan's title and every task as it stands now each time. A card Slack ended goes on in a new one, once. Slack shows cards in
// threads alone, so a chat outside one has no place for a card, and only for an app it streams for
func (a *app) Tasks(ctx context.Context, place gateway.Chat, title string, tasks []gateway.Task) error {
	if place.Thread == "" {
		return gateway.ErrNoCard
	}
	if a.unstreamed.Load() {
		return errors.New("Slack streaming is unavailable for the app, and task cards need it.")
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
			// Slack ended the stream of the card, so the tasks go on in a new card
			shown = false
			continue
		}
		return err
	}
}

// Settles the card of the reply that ended: its stream ends, and the card stays as it was last shown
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
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("A Slack task card could not be finalized")
	}
}
