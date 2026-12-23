package icebath

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	botsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1/botsv1connect"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
)

// errRoomUnread is why Earlier reads nothing from a room follow that ended before the room arrived.
var errRoomUnread = errors.New("The room follow ended before the room arrived, so there is nothing before it to read.")

// RoomChange is one change in a room a RoomFollower hands the program, after the follower applied it to what it holds.
type RoomChange struct {
	// Over is set when the follower replaced everything it held with a snapshot of the room: as the follow starts, after the client
	// moved to another server or the window switched profile, and after the server refused the cursor the follower resumed from. The
	// program then shows the room afresh from this change
	Over bool
	// State is the room state when it changed, and always on a change with Over set. Nil when it did not change
	State *roomsv1.StateResponse
	// Events are the log events that joined the ones the follower holds, in sequence order, after them: every event of the snapshot on a
	// change with Over set
	Events []*roomsv1.Event
	// Uploads are the pending uploads when they changed, and always on a change with Over set. Nil when they did not change
	Uploads *roomsv1.Uploads
	// Cursor is the sequence number of the last event the follower holds, 0 for none
	Cursor int64
	// Latest is the sequence number of the newest event of the room's log when the server sent the change
	Latest int64
	// Gone is set on the last change, once the room stopped being readable here: disbanded and purged, out of the caller's reach, or
	// expired
	Gone bool
	// GoneWords says why the room stopped being readable, in sentences the server wrote, set with Gone
	GoneWords string
}

// RoomFollower follows one room (RoomsService.Follow) across every break and holds what the program reads of it at any moment: the room
// state, the pending uploads, and the log events it holds, in sequence order with no gap. It is safe for use by several goroutines. The
// messages it holds and hands over are shared with the program, which reads them and never changes them.
type RoomFollower struct {
	*Follower
	c       *Client
	asked   *roomsv1.FollowRequest
	changed func(RoomChange)
	// based is closed once the first snapshot was applied
	based     chan struct{}
	basedOnce sync.Once
	// earlier is held while Earlier reads, so two reads never put the same events in front
	earlier sync.Mutex
	mu      sync.Mutex
	// id is the room's ID once a snapshot named it
	id      string
	state   *roomsv1.StateResponse
	uploads *roomsv1.Uploads
	events  []*roomsv1.Event
	cursor  int64
	latest  int64
	gone    bool
	words   string
	// starts counts the snapshots that replaced everything the follower held, so Earlier never puts in front of them what it read before
	starts int
	// pageLimit is the most events one RoomsService.Log page holds on the server the follower reads, 0 until Earlier asked
	pageLimit int32
	// over is set while the next snapshot replaces everything the follower holds, and resumed while the stream open now resumes from the
	// follower's cursor
	over, resumed bool
	// pending is the snapshot the stream open now sends, until its snapshot_end
	pending roomSnapshot
}

// roomSnapshot gathers the messages of a RoomsService.Follow snapshot until the one that closes it.
type roomSnapshot struct {
	// ended is set once the snapshot closed, and later messages are changes
	ended   bool
	state   *roomsv1.StateResponse
	uploads *roomsv1.Uploads
	events  []*roomsv1.Event
	latest  int64
}

// FollowRoom follows a room (RoomsService.Follow) on its own goroutine until ctx ends, and returns at once. request names the room, by its
// ID or a unique name, the profile to act for, the window's profile when empty, the cursor and the tail the follow starts from, and
// whether a disbanded room with a kept log may be followed. The follower gathers each snapshot until the message that closes it, then
// hands changed the room with Over set and holds it. After the snapshot it hands each change once, in order: the state when it differs,
// the events that follow the last one it holds, the pending uploads when they differ.
//
// A stream that broke opens again from the follower's cursor, on the room's ID, with disbanded rooms allowed, since a room disbanded
// while it is followed is followed on: the snapshot then brings what changed while the stream was down. A server that refuses that
// cursor, as one whose log no longer reaches it, and a client that moved to another server or a window that switched profile, start the
// follow over with request, the room's ID in it once known. A room that stopped being readable, while the stream was open or while it
// was down, ends the follow with a last change with Gone set, and the follower then ends with no error. A request the server refuses at
// the start (NotFound, PermissionDenied, InvalidArgument) ends the follower with that refusal. changed is called on the follower's
// goroutine, one call at a time, and must return quickly. A nil changed hands nothing, and the program reads the follower instead.
func (c *Client) FollowRoom(ctx context.Context, request *roomsv1.FollowRequest, changed func(RoomChange),
	opts FollowOptions) *RoomFollower {
	asked := proto.CloneOf(orNew(request))
	r := &RoomFollower{c: c, asked: asked, changed: changed, based: make(chan struct{}), over: true}
	r.Follower = Follow(ctx, Course[roomsv1.FollowRequest, roomsv1.FollowResponse]{Open: r.open, Request: r.request, Take: r.take,
		Ended: r.ended}, finals(c.tracking(asked.GetProfile(), opts), connect.CodeInvalidArgument))
	return r
}

// Room returns the room's ID once the first snapshot arrived, and empty before.
func (r *RoomFollower) Room() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.id
}

// State returns the room state the follower holds, nil before the first snapshot.
func (r *RoomFollower) State() *roomsv1.StateResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// Uploads returns the pending uploads the follower holds, nil before the first snapshot.
func (r *RoomFollower) Uploads() *roomsv1.Uploads {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.uploads
}

// Events returns the log events the follower holds, in sequence order with no gap: those of the snapshot, those Earlier read before them,
// and those that came after them.
func (r *RoomFollower) Events() []*roomsv1.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// Cursor returns the sequence number of the last event the follower holds, which a follow of the room resumes from.
func (r *RoomFollower) Cursor() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cursor
}

// Latest returns the sequence number of the newest event of the room's log, as the server last told it.
func (r *RoomFollower) Latest() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.latest
}

// Gone reports whether the room stopped being readable here, with the sentences the server wrote about why.
func (r *RoomFollower) Gone() (gone bool, words string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gone, r.words
}

// Earlier reads up to n log events before the first one the follower holds (RoomsService.Log) and puts them in front of the events it
// holds, which go back to the start of the log once Earlier read every earlier event. It returns the events it read, in sequence order,
// and none once the follower holds the first event of the log. Sequence numbers have no gap, so it reads forward from the sequence
// number n before the first event held, page by page, up to the page limit the server gives (CapabilitiesResponse.page_limit). It waits
// for the first snapshot, and fails when the follower ended before one arrived. A snapshot that replaced what the follower holds while it
// read makes it read again before the events held then.
func (r *RoomFollower) Earlier(ctx context.Context, n int) ([]*roomsv1.Event, error) {
	if n <= 0 {
		return nil, nil
	}
	select {
	case <-r.based:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-r.Done():
		select {
		case <-r.based:
		default:
			return nil, cmp.Or(r.Err(), errRoomUnread)
		}
	}
	r.earlier.Lock()
	defer r.earlier.Unlock()
	service := roomsv1connect.NewRoomsServiceClient(r.c.conn)
	for {
		r.mu.Lock()
		starts, id, first, pageLimit := r.starts, r.id, r.firstLocked(), r.pageLimit
		r.mu.Unlock()
		if first <= 1 {
			return nil, nil
		}
		if pageLimit == 0 {
			caps, err := service.Capabilities(ctx, &roomsv1.CapabilitiesRequest{Profile: r.asked.GetProfile()})
			if err != nil {
				return nil, err
			}
			pageLimit = caps.GetPageLimit()
			r.mu.Lock()
			if r.starts == starts {
				r.pageLimit = pageLimit
			}
			r.mu.Unlock()
		}
		read, err := r.read(ctx, service, id, max(0, first-1-int64(n)), first, pageLimit)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		if r.starts != starts || r.firstLocked() != first {
			// A snapshot replaced what the follower holds while it read, so it reads again before the events held now.
			r.mu.Unlock()
			continue
		}
		r.events = append(slices.Clone(read), r.events...)
		r.mu.Unlock()
		return read, nil
	}
}

// read returns the events of the room id after the sequence number after and before the one before, page by page, at most pageLimit
// events a page, or as many as the server pages when pageLimit is not positive.
func (r *RoomFollower) read(ctx context.Context, service roomsv1connect.RoomsServiceClient, id string, after, before int64,
	pageLimit int32) ([]*roomsv1.Event, error) {
	var out []*roomsv1.Event
	for after < before-1 {
		limit := int32(0)
		if pageLimit > 0 {
			limit = int32(min(before-1-after, int64(pageLimit)))
		}
		page, err := service.Log(ctx, &roomsv1.LogRequest{Profile: r.asked.GetProfile(), Room: id, After: after, Limit: limit,
			Disbanded: true})
		if err != nil {
			return nil, err
		}
		for _, event := range page.GetEvents() {
			if seq := event.GetSeq(); seq > after && seq < before {
				out = append(out, event)
			}
		}
		if len(page.GetEvents()) == 0 || page.GetCursor() <= after {
			break
		}
		after = page.GetCursor()
	}
	return out, nil
}

// firstLocked returns the sequence number of the first event the follower holds, or the one after its cursor when it holds none. Called
// with r.mu held.
func (r *RoomFollower) firstLocked() int64 {
	if len(r.events) > 0 {
		return r.events[0].GetSeq()
	}
	return r.cursor + 1
}

// request returns the request the next stream opens with: the program's own, for the room's ID once known, when the follow starts over,
// and otherwise the one that resumes from the cursor. A stream that resumes allows a disbanded room, since one disbanded while it is
// followed is followed on, and asks for the program's tail only while the follower holds no event, which a cursor of 0 shows.
func (r *RoomFollower) request(opening Opening) *roomsv1.FollowRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = roomSnapshot{}
	if opening == OpeningMoved {
		r.over = true
	}
	r.resumed = !r.over
	if r.over {
		return r.startLocked()
	}
	resume := &roomsv1.FollowRequest{Profile: r.asked.GetProfile(), Room: r.id, After: r.cursor, Disbanded: true}
	if r.cursor == 0 {
		resume.Tail = r.asked.GetTail()
	}
	return resume
}

// startLocked returns the request that starts the follow over: the program's own, for the room's ID once a snapshot named it, with
// disbanded rooms allowed once the room the follower holds was disbanded. Called with r.mu held.
func (r *RoomFollower) startLocked() *roomsv1.FollowRequest {
	start := proto.CloneOf(r.asked)
	if r.id != "" {
		start.Room = r.id
	}
	if r.state.GetRoom().GetDisbanded() != nil {
		start.Disbanded = true
	}
	return start
}

// open opens a stream of the room with req. A stream that resumes from the cursor shows at its first message whether the server takes
// the cursor: a room that is no longer readable here (NotFound, PermissionDenied) ends the follow as a room that goes while it is
// followed does, with the server's words, and a cursor the room's log no longer reaches (InvalidArgument) starts the follow over at once.
func (r *RoomFollower) open(ctx context.Context, req *roomsv1.FollowRequest) (Stream[roomsv1.FollowResponse], error) {
	service := roomsv1connect.NewRoomsServiceClient(r.c.conn)
	stream, err := service.Follow(ctx, req)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	resumed, cursor := r.resumed, r.cursor
	r.mu.Unlock()
	if !resumed {
		return stream, nil
	}
	first, err := stream.Receive()
	if err == nil {
		return &peekedStream[roomsv1.FollowResponse]{rest: stream, first: first}, nil
	}
	stream.Close()
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodePermissionDenied:
		// The room stopped being readable here while the stream was down.
		return &peekedStream[roomsv1.FollowResponse]{first: &roomsv1.FollowResponse{Gone: true, GoneWords: refusalWords(err),
			Cursor: cursor}}, nil
	case connect.CodeInvalidArgument:
		// The room's log no longer reaches the cursor, so the follow starts over with the program's own request.
		r.mu.Lock()
		r.over, r.resumed = true, false
		start := r.startLocked()
		r.mu.Unlock()
		restarted, err := service.Follow(ctx, start)
		if err != nil {
			return nil, err
		}
		return restarted, nil
	}
	if errors.Is(err, io.EOF) {
		return &peekedStream[roomsv1.FollowResponse]{end: io.EOF}, nil
	}
	return nil, err
}

// take applies msg to what the follower holds and hands the program the change it made, and reports whether it changed anything.
func (r *RoomFollower) take(msg *roomsv1.FollowResponse) bool {
	r.mu.Lock()
	change, fresh := r.applyLocked(msg)
	r.mu.Unlock()
	if change.Over {
		r.basedOnce.Do(func() { close(r.based) })
	}
	if fresh && r.changed != nil {
		r.changed(change)
	}
	return fresh
}

// applyLocked applies msg and returns the change it made, and whether it made one. Called with r.mu held.
func (r *RoomFollower) applyLocked(msg *roomsv1.FollowResponse) (RoomChange, bool) {
	if msg.GetGone() {
		r.gone, r.words = true, msg.GetGoneWords()
		return RoomChange{Gone: true, GoneWords: r.words, Cursor: r.cursor, Latest: r.latest}, true
	}
	if p := &r.pending; !p.ended {
		if state := msg.GetState(); state != nil {
			p.state = state
		}
		if uploads := msg.GetUploads(); uploads != nil {
			p.uploads = uploads
		}
		p.events = append(p.events, msg.GetEvents()...)
		p.latest = max(p.latest, msg.GetLatest())
		if !msg.GetSnapshotEnd() {
			return RoomChange{}, false
		}
		p.ended = true
		return r.settleLocked(msg.GetCursor())
	}
	change, fresh := RoomChange{}, false
	if state := msg.GetState(); state != nil && !proto.Equal(state, r.state) {
		r.state, change.State, fresh = state, state, true
	}
	if added := r.appendLocked(msg.GetEvents()); len(added) > 0 {
		change.Events, fresh = added, true
	}
	if uploads := msg.GetUploads(); uploads != nil && !proto.Equal(uploads, r.uploads) {
		r.uploads, change.Uploads, fresh = uploads, uploads, true
	}
	r.latest = max(r.latest, msg.GetLatest())
	change.Cursor, change.Latest = r.cursor, r.latest
	return change, fresh
}

// settleLocked applies the snapshot the follower gathered, which the message with cursor closed: in place of everything it holds when
// the follow started over, and as the changes since its cursor when it resumed. Called with r.mu held.
func (r *RoomFollower) settleLocked(cursor int64) (RoomChange, bool) {
	p := r.pending
	if r.over {
		r.over = false
		r.starts++
		r.pageLimit = 0
		r.state, r.uploads, r.events, r.cursor, r.latest = p.state, p.uploads, nil, 0, p.latest
		if id := p.state.GetRoom().GetId(); id != "" {
			r.id = id
		}
		// Every event of the snapshot is new, and a snapshot without events leaves the cursor where it started.
		r.appendLocked(p.events)
		r.cursor = max(r.cursor, cursor)
		r.latest = max(r.latest, r.cursor)
		return RoomChange{Over: true, State: r.state, Events: slices.Clone(r.events), Uploads: r.uploads, Cursor: r.cursor,
			Latest: r.latest}, true
	}
	change, fresh := RoomChange{}, false
	if p.state != nil && !proto.Equal(p.state, r.state) {
		r.state, change.State, fresh = p.state, p.state, true
	}
	if added := r.appendLocked(p.events); len(added) > 0 {
		change.Events, fresh = added, true
	}
	if p.uploads != nil && !proto.Equal(p.uploads, r.uploads) {
		r.uploads, change.Uploads, fresh = p.uploads, p.uploads, true
	}
	r.latest = max(r.latest, p.latest)
	change.Cursor, change.Latest = r.cursor, r.latest
	return change, fresh
}

// appendLocked adds the events that follow the cursor to those the follower holds and returns them, and drops those it holds already.
// Called with r.mu held.
func (r *RoomFollower) appendLocked(events []*roomsv1.Event) []*roomsv1.Event {
	var added []*roomsv1.Event
	for _, event := range events {
		if event.GetSeq() > r.cursor {
			r.events = append(r.events, event)
			r.cursor = event.GetSeq()
			added = append(added, event)
		}
	}
	return added
}

// ended completes the follow once the room stopped being readable, and otherwise opens the stream again after the pause.
func (r *RoomFollower) ended(error) After {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gone {
		return AfterDone
	}
	return AfterPause
}

// refusalWords returns the sentences a server refused a call with, without the code a Connect error puts before them.
func refusalWords(err error) string {
	if refused, ok := errors.AsType[*connect.Error](err); ok && refused.Message() != "" {
		return refused.Message()
	}
	return err.Error()
}

// peekedStream is a stream whose first message, or the end it met before one, a follower read already. rest is the stream that goes
// on, nil when nothing follows the first message.
type peekedStream[Resp any] struct {
	rest  Stream[Resp]
	first *Resp
	end   error
	taken bool
}

// Receive returns the message read already, then what the stream that goes on sends, and io.EOF when nothing goes on.
func (p *peekedStream[Resp]) Receive() (*Resp, error) {
	if !p.taken {
		p.taken = true
		return p.first, p.end
	}
	if p.rest == nil {
		return nil, io.EOF
	}
	return p.rest.Receive()
}

// Close releases the stream that goes on.
func (p *peekedStream[Resp]) Close() error {
	if p.rest == nil {
		return nil
	}
	return p.rest.Close()
}

// RoomsFollower follows the summaries of every room a profile can list (RoomsService.Watch) across every break and holds them by room
// ID. It is safe for use by several goroutines, and the summaries it holds and hands over are shared with the program, which reads them
// and never changes them.
type RoomsFollower struct {
	*Follower
	changed func(*roomsv1.WatchResponse)
	mu      sync.Mutex
	rooms   map[string]*roomsv1.Room
	// told is set once the program got the first snapshot
	told bool
}

// FollowRooms follows the room list of request (RoomsService.Watch) on its own goroutine until ctx ends, and returns at once. request
// names the profile, the window's profile when empty, and whether disbanded rooms with kept logs count. changed gets the first snapshot
// with snapshot_end set, which lists every room, and then each change once: a room with a new summary, and a room that stopped being
// readable here with gone set. Every stream opens with a whole snapshot, which the follower holds in place of the summaries it held: after
// a break, a move to another server or a switch of the window's profile, changed gets only what that snapshot changed, as changes, and
// nothing when it changed nothing. changed is called on the follower's goroutine, one call at a time, and must return quickly. A nil
// changed hands nothing, and the program reads the follower instead.
func (c *Client) FollowRooms(ctx context.Context, request *roomsv1.WatchRequest, changed func(*roomsv1.WatchResponse),
	opts FollowOptions) *RoomsFollower {
	asked := proto.CloneOf(orNew(request))
	f := &RoomsFollower{changed: changed, rooms: map[string]*roomsv1.Room{}}
	f.Follower = Follow(ctx, Course[roomsv1.WatchRequest, roomsv1.WatchResponse]{
		Open:    Opens[roomsv1.WatchRequest, roomsv1.WatchResponse](roomsv1connect.NewRoomsServiceClient(c.conn).Watch),
		Request: func(Opening) *roomsv1.WatchRequest { return asked },
		Take:    f.take,
	}, c.tracking(asked.GetProfile(), opts))
	return f
}

// Rooms returns the summaries the follower holds in the order RoomsService.List gives: live rooms hosted here, then live rooms copied
// from other icebaths, then disbanded rooms hosted here, then disbanded copies, each group by latest change, newest first.
func (f *RoomsFollower) Rooms() []*roomsv1.Room {
	f.mu.Lock()
	rooms := slices.Collect(maps.Values(f.rooms))
	f.mu.Unlock()
	slices.SortFunc(rooms, func(a, b *roomsv1.Room) int {
		return cmp.Or(cmp.Compare(roomGroup(a), roomGroup(b)), b.GetUpdated().AsTime().Compare(a.GetUpdated().AsTime()),
			cmp.Compare(a.GetId(), b.GetId()))
	})
	return rooms
}

// Room returns the summary of the room id the follower holds, nil when it holds none.
func (f *RoomsFollower) Room(id string) *roomsv1.Room {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rooms[id]
}

// roomGroup returns the place of room's group in the list order: live rooms hosted here, live copies, disbanded rooms hosted here,
// disbanded copies.
func roomGroup(room *roomsv1.Room) int {
	group := 0
	if room.GetReplica() {
		group = 1
	}
	if room.GetDisbanded() != nil {
		group += 2
	}
	return group
}

// take applies msg to the summaries the follower holds and hands the program what changed, and reports whether anything did.
func (f *RoomsFollower) take(msg *roomsv1.WatchResponse) bool {
	f.mu.Lock()
	out := &roomsv1.WatchResponse{}
	if msg.GetSnapshotEnd() {
		seen := map[string]*roomsv1.Room{}
		for _, change := range msg.GetChanges() {
			if !change.GetGone() && change.GetSummary() != nil {
				seen[change.GetRoom()] = change.GetSummary()
			}
		}
		for _, id := range slices.Sorted(maps.Keys(seen)) {
			if before, ok := f.rooms[id]; !ok || !proto.Equal(before, seen[id]) {
				out.Changes = append(out.Changes, &roomsv1.Change{Room: id, Summary: seen[id]})
			}
		}
		for _, id := range slices.Sorted(maps.Keys(f.rooms)) {
			if _, ok := seen[id]; !ok {
				out.Changes = append(out.Changes, &roomsv1.Change{Room: id, Gone: true})
			}
		}
		f.rooms = seen
		out.SnapshotEnd = !f.told
		f.told = true
	} else {
		for _, change := range msg.GetChanges() {
			id := change.GetRoom()
			switch _, ok := f.rooms[id]; {
			case change.GetGone():
				if ok {
					delete(f.rooms, id)
					out.Changes = append(out.Changes, change)
				}
			case change.GetSummary() != nil && !proto.Equal(f.rooms[id], change.GetSummary()):
				f.rooms[id] = change.GetSummary()
				out.Changes = append(out.Changes, change)
			}
		}
	}
	f.mu.Unlock()
	if !out.GetSnapshotEnd() && len(out.GetChanges()) == 0 {
		return false
	}
	if f.changed != nil {
		f.changed(out)
	}
	return true
}

// BotsFollower follows the bot roster and, when its request names a bot, that bot with its newest messages (BotsService.Watch) across
// every break, and holds both. It is safe for use by several goroutines, and the messages it holds and hands over are shared with the
// program, which reads them and never changes them.
type BotsFollower struct {
	*Follower
	changed func(*botsv1.WatchResponse)
	mu      sync.Mutex
	roster  *botsv1.RosterResponse
	bot     *botsv1.BotResponse
	// told is set once the program got the first snapshot
	told bool
}

// FollowBots follows the bot roster of request (BotsService.Watch) on its own goroutine until ctx ends, and returns at once. request names
// the profile, the window's profile when empty, and a bot to follow with up to messages of its newest messages, none when empty.
// changed gets the first snapshot with snapshot_end set, then each part that changed once: the roster, the bot, or both. Every stream
// opens with a whole snapshot, which the follower compares with what it holds: after a break, a move to another server or a switch of
// the window's profile, changed gets only the parts that differ, and nothing when none does. A bot the server does not know, also one
// removed while it is followed, ends the follower with NotFound. changed is called on the follower's goroutine, one call at a time, and
// must return quickly. A nil changed hands nothing, and the program reads the follower instead.
func (c *Client) FollowBots(ctx context.Context, request *botsv1.WatchRequest, changed func(*botsv1.WatchResponse),
	opts FollowOptions) *BotsFollower {
	asked := proto.CloneOf(orNew(request))
	f := &BotsFollower{changed: changed}
	f.Follower = Follow(ctx, Course[botsv1.WatchRequest, botsv1.WatchResponse]{
		Open:    Opens[botsv1.WatchRequest, botsv1.WatchResponse](botsv1connect.NewBotsServiceClient(c.conn).Watch),
		Request: func(Opening) *botsv1.WatchRequest { return asked },
		Take:    f.take,
	}, c.tracking(asked.GetProfile(), opts))
	return f
}

// Roster returns the bot roster the follower holds, nil before the first snapshot.
func (f *BotsFollower) Roster() *botsv1.RosterResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.roster
}

// Bot returns the followed bot with its newest messages, nil before the first snapshot and when the request names no bot.
func (f *BotsFollower) Bot() *botsv1.BotResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bot
}

// take keeps the parts of msg that differ from those the follower holds and hands them to the program, and reports whether any did.
func (f *BotsFollower) take(msg *botsv1.WatchResponse) bool {
	f.mu.Lock()
	out := &botsv1.WatchResponse{}
	if roster := msg.GetRoster(); roster != nil && !proto.Equal(roster, f.roster) {
		f.roster, out.Roster = roster, roster
	}
	if bot := msg.GetBot(); bot != nil && !proto.Equal(bot, f.bot) {
		f.bot, out.Bot = bot, bot
	}
	if msg.GetSnapshotEnd() && !f.told {
		f.told, out.SnapshotEnd = true, true
	}
	f.mu.Unlock()
	if !out.GetSnapshotEnd() && out.GetRoster() == nil && out.GetBot() == nil {
		return false
	}
	if f.changed != nil {
		f.changed(out)
	}
	return true
}

// OutboxFollower follows the counts of the relayed messages that wait for a relaying client (BotsService.Outbox) across every break and
// holds the last counts. It is safe for use by several goroutines.
type OutboxFollower struct {
	*Follower
	mu     sync.Mutex
	counts *botsv1.OutboxResponse
}

// FollowOutbox follows the relayed message counts of request (BotsService.Outbox) on its own goroutine until ctx ends, and returns at once.
// request names the profile, the window's profile when empty. changed gets the counts as the follow starts and each time they differ
// from the last counts it got, so counts a stream opened again sends unchanged are not told twice. A relaying client drains
// (BotsService.Drain) when pending or stopping is above zero. changed is called on the follower's goroutine, one call at a time, and
// must return quickly. A nil changed hands nothing, and the program reads the follower instead.
func (c *Client) FollowOutbox(ctx context.Context, request *botsv1.OutboxRequest, changed func(*botsv1.OutboxResponse),
	opts FollowOptions) *OutboxFollower {
	asked := proto.CloneOf(orNew(request))
	f := &OutboxFollower{}
	f.Follower = latest(ctx, Opens[botsv1.OutboxRequest, botsv1.OutboxResponse](botsv1connect.NewBotsServiceClient(c.conn).Outbox), asked,
		func(counts *botsv1.OutboxResponse) {
			f.mu.Lock()
			f.counts = counts
			f.mu.Unlock()
			if changed != nil {
				changed(counts)
			}
		}, c.tracking(asked.GetProfile(), opts))
	return f
}

// Counts returns the last counts the follower got, nil before the first.
func (f *OutboxFollower) Counts() *botsv1.OutboxResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts
}

// UploadRoomFile sends the file at path on this computer to room, its ID, in profile, the window's profile when empty, for a later
// message (RoomsService.Upload), and returns the stored file, which SendRequest.files names by its ID, with the pending uploads after
// it. It refuses before it reads the file what the server would refuse: a path with no file, a folder, a file that is not a regular
// file, an empty file and a file larger than the room's file limit (CapabilitiesResponse.file_bytes), and it never reads more than that
// limit. The file goes under its own name, and the server picks the upload ID, keeps only the last path element of the name and reads
// the media type from the content.
func (c *Client) UploadRoomFile(ctx context.Context, profile, room, path string) (*roomsv1.UploadResponse, error) {
	service := roomsv1connect.NewRoomsServiceClient(c.conn)
	caps, err := service.Capabilities(ctx, &roomsv1.CapabilitiesRequest{Profile: profile})
	if err != nil {
		return nil, err
	}
	data, err := roomFileData(path, caps.GetFileBytes())
	if err != nil {
		return nil, err
	}
	return service.Upload(ctx, &roomsv1.UploadRequest{Profile: profile, Room: room, Name: filepath.Base(path), Data: data})
}

// roomFileData reads the file at path for a room upload of at most most bytes, no bound when most is not positive, and refuses what a
// room refuses before it reads more than that: a path with no file, a folder, a file that is not a regular file, an empty file and a file
// past the bound.
func roomFileData(path string, most int64) ([]byte, error) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("No file was found at %s.", path)
	case err != nil:
		return nil, fmt.Errorf("The file %s could not be read: %v.", path, err)
	case info.IsDir():
		return nil, fmt.Errorf("%s is a folder. Send the files in it one at a time.", path)
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file, so it cannot be sent to a room.", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("The file %s could not be read: %v.", path, err)
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s changed while it was opened, so it was not sent. Send it again.", path)
	}
	var data []byte
	if most > 0 {
		data, err = io.ReadAll(io.LimitReader(f, most+1))
	} else {
		data, err = io.ReadAll(f)
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("The file %s could not be read: %v.", path, err)
	case len(data) == 0:
		return nil, fmt.Errorf("%s is empty, so it cannot be sent to a room.", path)
	case most > 0 && int64(len(data)) > most:
		return nil, fmt.Errorf("%s is larger than the %d bytes a room file may hold.", path, most)
	}
	return data, nil
}

// SaveRoomFile downloads a file a room message carried (RoomsService.Download) into folder on this computer, this process's working
// folder when empty, and returns the path it wrote. room is the room's ID and file the file's ID, in profile, the window's profile when
// empty. The file takes the name the server keeps for it, with the characters a file name cannot hold on any system replaced, and a name
// a file in folder has already takes a number before its extension, as notes-2.txt, so nothing is overwritten. A copied room without the
// bytes answers NotFound until its host sent them, and the call can be made again then.
func (c *Client) SaveRoomFile(ctx context.Context, profile, room, file, folder string) (string, error) {
	got, err := roomsv1connect.NewRoomsServiceClient(c.conn).Download(ctx, &roomsv1.DownloadRequest{Profile: profile, Room: room,
		File: file})
	if err != nil {
		return "", err
	}
	return roomFilePlace(folder, cmp.Or(got.GetFile().GetName(), file), got.GetData())
}

// roomFileUnsafe are the characters a file name cannot hold on some system this program runs on.
const roomFileUnsafe = `<>:"/\|?*`

// roomFilePlace writes data into folder under name, made safe to use as one file name on every system, with a number before its extension
// when a file has the name already, and returns the path it wrote. It never writes over a file or through a link.
func roomFilePlace(folder, name string, data []byte) (string, error) {
	name = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || strings.ContainsRune(roomFileUnsafe, r) {
			return '_'
		}
		return r
	}, filepath.Base(strings.TrimSpace(name)))
	name = strings.TrimRight(name, ". ")
	if name == "" || !filepath.IsLocal(name) {
		name = "file"
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for n := 1; ; n++ {
		path := filepath.Join(folder, name)
		if n > 1 {
			path = filepath.Join(folder, stem+"-"+strconv.Itoa(n)+ext)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("The file could not be saved in %s: %v.", cmp.Or(folder, "the working folder"), err)
		}
		_, wrote := f.Write(data)
		if err := cmp.Or(wrote, f.Close()); err != nil {
			os.Remove(path)
			return "", fmt.Errorf("The file could not be saved as %s: %v.", path, err)
		}
		return path, nil
	}
}
