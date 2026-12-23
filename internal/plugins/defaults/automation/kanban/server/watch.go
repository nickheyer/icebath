package server

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
)

// Batch is one message of a follow of board events.
type Batch struct {
	// Events in ID order.
	Events []board.Event
	// Cursor to resume from, counted in History, the board's event history.
	Cursor  int64
	History string
	// Missed says the events after the cursor the follow resumed from could not all be read, so the follower reads the board again.
	Missed bool
}

// eventsOf converts a batch of board events into its protobuf form.
func eventsOf(batch Batch) *kanbanv1.EventsResponse {
	response := &kanbanv1.EventsResponse{Cursor: batch.Cursor, History: batch.History, Missed: batch.Missed}
	for _, event := range batch.Events {
		payload := ""
		if len(event.Payload) > 0 {
			payload = jsonOf(event.Payload)
		}
		response.Events = append(response.Events, &kanbanv1.Event{Id: event.ID, Task: event.Task, Title: event.Title, Kind: event.Kind,
			Payload: payload, At: stamp(event.At), Assignee: event.Assignee, Run: event.Run})
	}
	return response
}

// WatchEvents streams board events as they are written, resuming from a cursor the stream sent (Follow). An unknown event kind and a
// missing board are refused before the stream opens, and the stream ends without an error when the client goes away or the server
// stops.
func (s *service) WatchEvents(ctx context.Context, request *kanbanv1.WatchEventsRequest,
	stream kanbanv1connect.KanbanServiceWatchEventsServerStream) error {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return err
	}
	kinds, err := board.KindsOf(request.GetKinds())
	if err != nil {
		return invalid(err)
	}
	if _, err := s.store(request.GetBoard()); err != nil {
		return err
	}
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	query := board.EventQuery{Task: request.GetTask(), Assignee: request.GetAssignee(), Tenant: request.GetTenant(), Kinds: kinds,
		After: request.GetAfter(), Onward: request.GetResume()}
	err = s.verbs.Follow(ctx, request.GetBoard(), query, request.GetRecent(), request.GetHistory(), func(batch Batch) error {
		return stream.Send(eventsOf(batch))
	})
	if err != nil && ctx.Err() == nil {
		return invalid(err)
	}
	return nil
}

// WatchBoards streams the boards as Boards lists them: the list at once, then the list again each time it changes, whether this server
// or another icebath process made the change. A list equal to the last one sent is not sent again, and the stream ends without an error
// when the client goes away or the server stops.
func (s *service) WatchBoards(ctx context.Context, request *kanbanv1.BoardsRequest,
	stream kanbanv1connect.KanbanServiceWatchBoardsServerStream) error {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return err
	}
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	s.boards.Watched()
	release := s.boards.Watching()
	defer release()
	projects := make(chan struct{}, 1)
	stop := s.verbs.helpers.Changes.Listen(func(change hooks.Change) {
		if change.Topic != hooks.ChangedProjects {
			return
		}
		select {
		case projects <- struct{}{}:
		default:
		}
	})
	defer stop()
	var last *kanbanv1.BoardsResponse
	for {
		// Take the change signals before reading so a change between the read and the wait still wakes the stream.
		stirred, shelved, shifted := s.boards.Stirred(), s.boards.Shelved(), s.verbs.host.Shifted()
		listed, err := s.listed(ctx, request.GetArchived(), "")
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			return invalid(err)
		}
		if !proto.Equal(listed, last) {
			if err := stream.Send(listed); err != nil {
				return err
			}
			last = listed
		}
		select {
		case <-ctx.Done():
			return nil
		case <-stirred:
		case <-shelved:
		case <-shifted:
		case <-projects:
		}
	}
}

// EventKinds lists every event kind the board records, in display order, with its title and meaning.
func (s *service) EventKinds(ctx context.Context, request *kanbanv1.EventKindsRequest) (*kanbanv1.EventKindsResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	response := &kanbanv1.EventKindsResponse{}
	for _, kind := range kanbanconfig.EventKinds {
		about := kanbanconfig.EventAbout[kind]
		response.Kinds = append(response.Kinds, &kanbanv1.EventKind{Kind: kind, Title: about[0], About: about[1]})
	}
	return response, nil
}

// Follow sends board events on the board slug (the current board when blank) as they are written, every batch with the cursor to resume
// from and the board's event history.
//   - A query with a cursor, or with Onward set, resumes: when every event after the cursor, counted in history (empty for the board's
//     own), can still be read, the first batches are those events, oldest first. When they cannot (Store.Resumes), the first batch says
//     Missed, holds no events and carries the board's newest cursor, and the follow goes on from there.
//   - A query with a 0 cursor and Onward unset starts at the newest event: one first batch that carries the cursor it starts from and,
//     when recent is set, the most recent page (a task's whole history when the query names a task).
//
// Then each new batch follows, sent only when events arrive. It waits on the board's write signal and the runner's watched-file signal,
// which closes when another icebath process writes a board database, so every write reaches it without polling, and returns nil when
// ctx ends and the error when send fails. An unknown event kind in the query is refused.
func (v *Verbs) Follow(ctx context.Context, slug string, query board.EventQuery, recent bool, history string,
	send func(Batch) error) error {
	kinds, err := board.KindsOf(query.Kinds)
	if err != nil {
		return err
	}
	query.Kinds = kinds
	store, err := v.storeFor(slug)
	if err != nil {
		return err
	}
	v.boards.Watched()
	resuming := query.After > 0 || query.Onward
	at, err := store.Resumes(ctx, query.After, history)
	switch {
	case ctx.Err() != nil:
		return nil
	case err != nil:
		return err
	}
	switch {
	case resuming && !at.Whole:
		// The events after the cursor cannot all be sent, so the follower reads the board again and goes on from the newest event.
		if err := send(Batch{Cursor: at.Newest, History: at.History, Missed: true}); err != nil {
			return err
		}
		query.After = at.Newest
	case !resuming:
		first := query
		if recent && query.Task != "" {
			first.Limit = everything
		}
		events, cursor, err := store.Events(ctx, first)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			return err
		}
		if !recent {
			events = nil
		}
		// The first batch goes out also with no events, so the cursor it carries lets a client that loses the stream before the next
		// event resume from where it began. No event lies past the newest ID ever given out, so the cursor starts there at least.
		cursor = max(cursor, at.Newest)
		if err := send(Batch{Events: events, Cursor: cursor, History: at.History}); err != nil {
			return err
		}
		query.After = cursor
	}
	// Every later read is from the cursor on, oldest first, also from the cursor 0 of a board that had no events.
	query.Onward = true
	for {
		// Take the change signals before reading so a write between the read and the wait still wakes the stream.
		stirred, shifted := v.boards.Stirred(), v.host.Shifted()
		for {
			events, cursor, err := store.Events(ctx, query)
			switch {
			case ctx.Err() != nil:
				return nil
			case err != nil:
				return err
			}
			// The cursor moves past filtered-out events too, so they are not read again.
			query.After = max(query.After, cursor)
			if len(events) == 0 {
				break
			}
			if err := send(Batch{Events: events, Cursor: cursor, History: at.History}); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-stirred:
		case <-shifted:
		}
	}
}
