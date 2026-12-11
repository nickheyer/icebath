package server

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/server"
	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
)

// watchSweep is how long the event stream waits without a change signal before checking the board again, which also keeps idle streams
// alive through proxies.
const watchSweep = 30 * time.Second

// eventsOf converts board events into their protobuf form.
func eventsOf(events []board.Event, cursor int64) *kanbanv1.EventsResponse {
	response := &kanbanv1.EventsResponse{Cursor: cursor}
	for _, event := range events {
		payload := ""
		if len(event.Payload) > 0 {
			payload = jsonOf(event.Payload)
		}
		response.Events = append(response.Events, &kanbanv1.Event{Id: event.ID, Task: event.Task, Title: event.Title, Kind: event.Kind,
			Payload: payload, At: stamp(event.At), Assignee: event.Assignee, Run: event.Run})
	}
	return response
}

// WatchEvents streams board events as they are written.
func (s *service) WatchEvents(ctx context.Context, request *kanbanv1.WatchEventsRequest,
	stream kanbanv1connect.KanbanServiceWatchEventsServerStream) error {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return err
	}
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	query := board.EventQuery{Task: request.GetTask(), Assignee: request.GetAssignee(), Tenant: request.GetTenant(), Kinds: request.GetKinds(),
		After: request.GetAfter()}
	err := s.verbs.Follow(ctx, request.GetBoard(), query, request.GetRecent(), func(events []board.Event, cursor int64) error {
		return stream.Send(eventsOf(events, cursor))
	})
	if err != nil && ctx.Err() == nil {
		return invalid(err)
	}
	return nil
}

// Follow sends board events on the board slug (the current board when blank) as they are written: first the events after the query's
// cursor, or with a 0 cursor the most recent page when recent is set (a task's whole history when the query names a task) and nothing
// otherwise, then each new batch. It waits on the board's write signal and the runner's watched-file signal, so writes from this process
// and from other icebath processes on the same board arrive without polling, and returns when ctx ends or send fails.
func (v *Verbs) Follow(ctx context.Context, slug string, query board.EventQuery, recent bool,
	send func(events []board.Event, cursor int64) error) error {
	store, err := v.storeFor(slug)
	if err != nil {
		return err
	}
	if query.After == 0 {
		first := query
		if recent && query.Task != "" {
			first.Limit = everything
		}
		events, cursor, err := store.Events(ctx, first)
		if err != nil {
			return err
		}
		if recent && len(events) > 0 {
			if err := send(events, cursor); err != nil {
				return err
			}
		}
		query.After = cursor
	}
	for {
		// Take the change signals before reading so a write between the read and the wait still wakes the stream.
		stirred, shifted := v.boards.Stirred(), v.host.Shifted()
		for {
			events, cursor, err := store.Events(ctx, query)
			if err != nil {
				return err
			}
			// The cursor moves past filtered-out events too, so they are not read again.
			query.After = max(query.After, cursor)
			if len(events) == 0 {
				break
			}
			if err := send(events, cursor); err != nil {
				return err
			}
		}
		timer := time.NewTimer(watchSweep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-stirred:
		case <-shifted:
		case <-timer.C:
		}
		timer.Stop()
	}
}
