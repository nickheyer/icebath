package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
)

// watchSettle gathers the changes that land within it of each other into one notice.
const watchSettle = 100 * time.Millisecond

// watched is the part of a room's state whose change a Watch reports.
type watched struct {
	latest, revision int64
	gone             bool
	// sig joins work counts, pending requests, stalls, replica sync, and the tools running replies are in.
	sig string
}

// look returns the watched state of every room from may list, or of room id alone when id is set.
func (v *Verbs) look(ctx context.Context, from From, id string, disbanded bool) (map[string]watched, error) {
	out := map[string]watched{}
	if id != "" {
		state, err := v.State(ctx, from, id, disbanded)
		switch {
		case errors.Is(err, room.ErrNoRoom):
			return out, nil
		case err != nil:
			return nil, err
		}
		out[state.Room.ID] = v.glance(state)
		return out, nil
	}
	for offset := 0; ; {
		states, more, err := v.List(ctx, from, disbanded, room.PageLimit, offset)
		if err != nil {
			return nil, err
		}
		for _, state := range states {
			out[state.Room.ID] = v.glance(state)
		}
		if !more || len(states) == 0 {
			return out, nil
		}
		offset += len(states)
	}
}

// glance reduces state to what a Watch compares between reads.
func (v *Verbs) glance(state State) watched {
	var sig strings.Builder
	fmt.Fprintf(&sig, "%t|%d|%t|%t|%d|%s", state.Here, state.Standing.Asks, state.Standing.Stalled, state.Standing.Held, state.Queued,
		state.Stall.Error)
	for _, status := range slices.Sorted(maps.Keys(state.Standing.Counts)) {
		fmt.Fprintf(&sig, "|%s=%d", status, state.Standing.Counts[status])
	}
	if state.Replica != nil {
		fmt.Fprintf(&sig, "|synced=%d|known=%d", state.Replica.Synced.UnixMilli(), state.Replica.Known)
	}
	activity := state.Activity
	if activity == nil && state.Here {
		activity = v.runtime.Activity(state.Room.ID)
	}
	for _, task := range slices.Sorted(maps.Keys(activity)) {
		fmt.Fprintf(&sig, "|%s:%s", task, activity[task].Tool)
	}
	return watched{latest: state.Room.Latest, revision: state.Room.Revision, gone: !state.Room.Live(), sig: sig.String()}
}

// Watch streams a notice for every watched room whose log, revision, or live work changed. The first notice lists every watched
// room, and a room that stops being readable here is reported once as gone. It wakes on the rooms database change feed (writes by
// this process, writes by other icebath processes sharing the database, and lapsing leases) and when a running reply enters or
// leaves a tool.
func (s *service) Watch(ctx context.Context, request *roomsv1.WatchRequest, stream roomsv1connect.RoomsServiceWatchServerStream) error {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	id := strings.TrimSpace(request.GetRoom())
	var last map[string]watched
	for {
		// Take the signals before reading so a change that lands during the read wakes the next pass.
		changes, moved := s.store.Changes(), s.verbs.runtime.Moved()
		seen, err := s.verbs.look(ctx, from, id, request.GetDisbanded())
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return failure(err)
		}
		var out []*roomsv1.Change
		for key, now := range seen {
			if before, ok := last[key]; last == nil || !ok || before != now {
				out = append(out, &roomsv1.Change{Room: key, Latest: now.latest, Revision: now.revision, Gone: now.gone})
			}
		}
		for key, before := range last {
			if _, ok := seen[key]; !ok {
				out = append(out, &roomsv1.Change{Room: key, Latest: before.latest, Revision: before.revision, Gone: true})
			}
		}
		if last == nil || len(out) > 0 {
			slices.SortFunc(out, func(a, b *roomsv1.Change) int { return cmp.Compare(a.GetRoom(), b.GetRoom()) })
			if err := stream.Send(&roomsv1.WatchResponse{Changes: out}); err != nil {
				log.Debug().Err(err).Msg("Room watcher disconnected")
				return nil
			}
		}
		last = seen
		select {
		case <-ctx.Done():
			return nil
		case <-changes:
		case <-moved:
		}
		settle := time.NewTimer(watchSettle)
		select {
		case <-ctx.Done():
			settle.Stop()
			return nil
		case <-settle.C:
		}
	}
}
