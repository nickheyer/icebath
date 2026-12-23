package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// watchSettle is how close in time changes must land to go out in one message.
const watchSettle = 100 * time.Millisecond

// settle waits for the next change signal and then for watchSettle, and reports false once ctx ends.
func settle(ctx context.Context, changes, moved <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return false
	case <-changes:
	case <-moved:
	}
	timer := time.NewTimer(watchSettle)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// summaries returns the summary of every room from may list, keyed by room ID, with reasons in said's language.
func (v *Verbs) summaries(ctx context.Context, from From, said *lang.Language, disbanded bool) (map[string]*roomsv1.Room, error) {
	out := map[string]*roomsv1.Room{}
	for offset := 0; ; {
		states, more, err := v.List(ctx, from, disbanded, room.PageLimit, offset)
		if err != nil {
			return nil, err
		}
		for _, state := range states {
			out[state.Room.ID] = toRoom(said, state, false)
		}
		if !more || len(states) == 0 {
			return out, nil
		}
		offset += len(states)
	}
}

// Watch streams the summary of every room the caller can list. The first message carries all of them and sets snapshot_end. Each later
// message carries the rooms with a changed summary, and a room that stops being readable here once with gone set. It wakes on the rooms
// database change feed (writes by this process, writes by other icebath processes sharing the database, and lapsing leases) and when a
// running reply enters or leaves a tool.
func (s *service) Watch(ctx context.Context, request *roomsv1.WatchRequest, stream roomsv1connect.RoomsServiceWatchServerStream) error {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	said := lang.Of(ctx)
	var last map[string]*roomsv1.Room
	for {
		// Read the signals first, so a change during the read wakes the next pass.
		changes, moved := s.store.Changes(), s.verbs.runtime.Moved()
		seen, err := s.verbs.summaries(ctx, from, said, request.GetDisbanded())
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return failure(err)
		}
		var out []*roomsv1.Change
		for key, now := range seen {
			if before, ok := last[key]; last == nil || !ok || !proto.Equal(before, now) {
				out = append(out, &roomsv1.Change{Room: key, Summary: now})
			}
		}
		for key := range last {
			if _, ok := seen[key]; !ok {
				out = append(out, &roomsv1.Change{Room: key, Gone: true})
			}
		}
		if last == nil || len(out) > 0 {
			slices.SortFunc(out, func(a, b *roomsv1.Change) int { return cmp.Compare(a.GetRoom(), b.GetRoom()) })
			if err := stream.Send(&roomsv1.WatchResponse{Changes: out, SnapshotEnd: last == nil}); err != nil {
				log.Debug().Err(err).Msg("Room watcher disconnected")
				return nil
			}
		}
		last = seen
		if !settle(ctx, changes, moved) {
			return nil
		}
	}
}

// following records what a Follow stream sent already: the room state, the last event cursor, and the pending uploads.
type following struct {
	state   *roomsv1.StateResponse
	cursor  int64
	uploads *roomsv1.Uploads
}

// Follow streams one room from a snapshot onward: its state, its log after the request cursor in contiguous pages, and its pending
// uploads, then a message with snapshot_end set, then each change as it happens. It wakes on the same signals as Watch, sends only what
// changed, and ends after a message with gone set when the room stops being readable here. A client that resumes from a cursor followed
// the room before, so the room reads as it would have on the stream it lost: a room disbanded while the client was away still streams,
// and a room that stopped being readable gets that one gone message, with the same words, while the store still records why.
func (s *service) Follow(ctx context.Context, request *roomsv1.FollowRequest, stream roomsv1connect.RoomsServiceFollowServerStream) error {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	said := lang.Of(ctx)
	resumed := request.GetAfter() > 0
	named := request.GetRoom()
	if !resumed {
		// A follow that starts names the room by its ID or a unique name. A resume names it by the ID its stream gave, since the cursor
		// counts the events of that room's log.
		if named, err = s.verbs.identified(ctx, named); err != nil {
			return failure(err)
		}
	}
	state, err := s.verbs.State(ctx, from, named, request.GetDisbanded() || resumed)
	if err != nil {
		if words, rest := lost(err); resumed && rest == nil && recorded(err) {
			if err := stream.Send(&roomsv1.FollowResponse{Gone: true, GoneWords: words, Cursor: request.GetAfter()}); err != nil {
				log.Debug().Err(err).Str("room", request.GetRoom()).Msg("Room follower disconnected")
			}
			return nil
		}
		return failure(err)
	}
	id, after, tail := state.Room.ID, request.GetAfter(), request.GetTail()
	switch {
	case after < 0 || tail < 0:
		return failure(refuse(room.ErrInvalid, "The follow cursor and the tail cannot be negative."))
	case after > state.Room.Latest:
		return failure(refuse(room.ErrInvalid, "The log in %s ends at event %d, before cursor %d. Follow it again from cursor %d or "+
			"an earlier cursor.", state.Room.Name, state.Room.Latest, after, state.Room.Latest))
	case after == 0 && tail > 0:
		after = max(0, state.Room.Latest-int64(tail))
	}
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	sent := following{cursor: after}
	for first := true; ; first = false {
		// Read the signals first, so a change during the read wakes the next pass.
		changes, moved := s.store.Changes(), s.verbs.runtime.Moved()
		gone, err := s.step(ctx, from, said, id, &sent, stream)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			return failure(err)
		case gone != "":
			if err := stream.Send(&roomsv1.FollowResponse{Gone: true, GoneWords: gone, Cursor: sent.cursor}); err != nil {
				log.Debug().Err(err).Str("room", id).Msg("Room follower disconnected")
			}
			return nil
		case first:
			if err := stream.Send(&roomsv1.FollowResponse{SnapshotEnd: true, Cursor: sent.cursor,
				Latest: sent.state.GetRoom().GetLatest()}); err != nil {
				return err
			}
		}
		if !settle(ctx, changes, moved) {
			return nil
		}
	}
}

// step sends what changed in the room since sent: its state when it differs, every log event after the cursor, and the pending uploads
// when they differ. It returns the words for a room that stopped being readable here, or the error that broke the read or the stream.
func (s *service) step(ctx context.Context, from From, said *lang.Language, id string, sent *following,
	stream roomsv1connect.RoomsServiceFollowServerStream) (string, error) {
	state, err := s.verbs.State(ctx, from, id, true)
	if err != nil {
		return lost(err)
	}
	shown, err := s.stated(ctx, from, said, state)
	if err != nil {
		return lost(err)
	}
	if !proto.Equal(shown, sent.state) {
		if err := stream.Send(&roomsv1.FollowResponse{State: shown, Cursor: sent.cursor, Latest: state.Room.Latest}); err != nil {
			return "", err
		}
		sent.state = shown
	}
	for {
		page, err := s.verbs.Log(ctx, from, id, sent.cursor, room.PageLimit, false, true)
		if err != nil {
			return lost(err)
		}
		if len(page.Events) == 0 || page.Cursor <= sent.cursor {
			break
		}
		if err := stream.Send(&roomsv1.FollowResponse{Events: toEvents(said, page.Events), Cursor: page.Cursor,
			Latest: page.Latest}); err != nil {
			return "", err
		}
		sent.cursor = page.Cursor
		if !page.More {
			break
		}
	}
	staged, err := s.verbs.Uploads(ctx, from, id, true)
	if err != nil {
		return lost(err)
	}
	if uploads := toUploads(staged); !proto.Equal(uploads, sent.uploads) {
		if err := stream.Send(&roomsv1.FollowResponse{Uploads: uploads, Cursor: sent.cursor, Latest: state.Room.Latest}); err != nil {
			return "", err
		}
		sent.uploads = uploads
	}
	return "", nil
}

// lost sorts a read error for a followed room. A room that stopped being readable here (gone, expired, removed as a copy, or out of
// reach for the caller) gives words for its follower, and any other error comes back unchanged.
func lost(err error) (string, error) {
	for _, gone := range []error{room.ErrNoRoom, room.ErrExpired, room.ErrOwner} {
		if errors.Is(err, gone) {
			return strs.Full(worded(err)), nil
		}
	}
	return "", err
}

// recorded reports whether the store still knows why a room is not readable here: disbanded with an expired log, a copy this icebath
// removed (with the reason), or a room the caller cannot act for. A room ID it has no record of is plain not found.
func recorded(err error) bool {
	return errors.Is(err, room.ErrExpired) || errors.Is(err, room.ErrUncopied) || errors.Is(err, room.ErrOwner)
}
