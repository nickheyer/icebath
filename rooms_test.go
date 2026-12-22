package icebath

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/profile"
	botsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1/botsv1connect"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// pausing returns options that hold the follower at every pause until the test lets it go on with the function it returns, open the
// stream again with no real wait, and tell f what happens. What the test changes while the follower holds reaches the follower only
// through the stream it opens again.
func pausing(f *followed) (FollowOptions, func()) {
	gate := make(chan struct{}, 1)
	opts := promptly(f)
	opts.Wait = func(ctx context.Context, _ time.Duration) bool {
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return false
	}
	return opts, func() { gate <- struct{}{} }
}

// scriptedClient returns a client whose calls reach the services mount registers in this process, as a server would serve them, and
// closes it when the test ends. The client says no hello, so it suits services a test scripts.
func scriptedClient(t *testing.T, mount func(services *connect.Server)) *Client {
	t.Helper()
	services := connect.NewServer()
	mount(services)
	c := newClient(ClientOptions{}, "")
	c.sw.swap(newTarget(inProcess, connect.NewClient(connectinprocess.New(services)), nil))
	t.Cleanup(func() { c.Close() })
	return c
}

// seqsOf returns the sequence numbers of events, in order.
func seqsOf(events []*roomsv1.Event) []int64 {
	seqs := make([]int64, 0, len(events))
	for _, event := range events {
		seqs = append(seqs, event.GetSeq())
	}
	return seqs
}

// countingFrom returns the numbers from first to last, in order.
func countingFrom(first, last int64) []int64 {
	var out []int64
	for n := first; n <= last; n++ {
		out = append(out, n)
	}
	return out
}

// handedOnce fails the test when the changes a room follower handed over carry an event twice, or skip one, between two changes that
// replaced what it held.
func handedOnce(t *testing.T, changes []RoomChange) {
	t.Helper()
	var next int64
	for _, change := range changes {
		for i, event := range change.Events {
			if change.Over && i == 0 {
				next = event.GetSeq()
			}
			if event.GetSeq() != next {
				t.Fatalf("the follower handed event %d where event %d was next: %v", event.GetSeq(), next, seqsOf(change.Events))
			}
			next++
		}
	}
}

// helperProfile makes the profile helper on the server c reaches, which the rooms and the bots a test makes there take as a member,
// unless an earlier test on the same server made it already.
func helperProfile(t *testing.T, ctx context.Context, c *Client) {
	t.Helper()
	_, err := profilev1connect.NewProfileServiceClient(c.Conn()).Create(ctx, &profilev1.CreateRequest{Name: "helper", NoSkills: true})
	if err != nil && connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("ProfileService.Create(helper) failed: %v", err)
	}
}

// roomsFollowed follows rooms of a real embedded server: one room from a tail of its log, with the events before it read on demand, its
// changes, a break while the room changed, a move that starts the follow over, then the room list with its changes, a break and a move,
// and last a file sent to a room from this computer and saved back to it. The room is disbanded once it ended.
func roomsFollowed(t *testing.T, j *journey) {
	srv := j.srv
	ctx := timed(t)
	setup := clientOf(t, srv)
	helperProfile(t, ctx, setup)
	rooms := roomsv1connect.NewRoomsServiceClient(setup.Conn())
	if _, err := rooms.Create(ctx, &roomsv1.CreateRequest{Id: "team", Name: "Release", Members: []*roomsv1.Member{
		{Profile: profile.Default}, {Profile: "helper"}}}); err != nil {
		t.Fatalf("RoomsService.Create(team) failed: %v", err)
	}
	undoLater(t, func(ctx context.Context) {
		roomsv1connect.NewRoomsServiceClient(j.c.Conn()).Disband(ctx, &roomsv1.DisbandRequest{Room: "team"})
	})
	// rename renames the room id to name, as a step of t.
	rename := func(t *testing.T, id, name string) {
		t.Helper()
		if _, err := rooms.Rename(timed(t), &roomsv1.RenameRequest{Room: id, Name: name}); err != nil {
			t.Fatalf("RoomsService.Rename(%s, %s) failed: %v", id, name, err)
		}
	}
	for _, name := range []string{"R1", "R2", "R3"} {
		rename(t, "team", name)
	}

	// Each subtest bounds its own steps, so one that fails leaves the next its whole bound.
	t.Run("the room", func(t *testing.T) {
		ctx := timed(t)
		c, drops := droppingClient(t, srv, ClientOptions{})
		changes := newInbox[RoomChange]()
		told := newFollowed()
		opts, release := pausing(told)
		f := c.FollowRoom(ctx, &roomsv1.FollowRequest{Room: "R3", Tail: 2}, changes.put, opts)
		changes.fedBy(f.Follower)
		first := changes.await(t, "the snapshot of the room", func(change RoomChange) bool { return change.Over })
		latest := first.Latest
		if f.Room() != "team" || first.State.GetRoom().GetName() != "R3" || !slices.Equal(seqsOf(first.Events), countingFrom(latest-1, latest)) ||
			f.Cursor() != latest || first.Uploads == nil {
			t.Fatalf("the snapshot holds room %q named %q with events %v and cursor %d, want team named R3 with its last two events, "+
				"the cursor at %d and the pending uploads", f.Room(), first.State.GetRoom().GetName(), seqsOf(first.Events), f.Cursor(), latest)
		}
		// The events before the tail are read on demand, and none once the follower holds the first event of the log.
		if read, err := f.Earlier(ctx, 1); err != nil || !slices.Equal(seqsOf(read), []int64{latest - 2}) {
			t.Fatalf("Earlier(1) read %v (%v), want event %d", seqsOf(read), err, latest-2)
		}
		if _, err := f.Earlier(ctx, 1000); err != nil {
			t.Fatalf("Earlier(1000) failed: %v", err)
		}
		if read, err := f.Earlier(ctx, 5); err != nil || len(read) != 0 {
			t.Fatalf("Earlier at the start of the log read %v (%v), want nothing", seqsOf(read), err)
		}
		if holds := seqsOf(f.Events()); !slices.Equal(holds, countingFrom(1, latest)) {
			t.Fatalf("the follower holds events %v, want every event from 1 to %d", holds, latest)
		}
		// A change reaches the follower once, as the new state and the event, in whichever message each comes.
		rename(t, "team", "R4")
		changes.await(t, "the rename to R4", func(RoomChange) bool {
			return f.Cursor() > latest && f.State().GetRoom().GetName() == "R4"
		})
		// The room changes while the stream is down, and the stream that opens again brings that change from the cursor.
		cursor := f.Cursor()
		drops.cut()
		told.await(t, FollowBroke, 1)
		rename(t, "team", "R5")
		release()
		told.await(t, FollowResumed, 1)
		missed := changes.await(t, "the rename made while the stream was down", func(change RoomChange) bool {
			return change.Cursor > cursor
		})
		if missed.Over || len(missed.Events) == 0 || missed.Events[0].GetSeq() != cursor+1 || missed.State.GetRoom().GetName() != "R5" {
			t.Fatalf("the stream that opened again handed %+v, want the state named R5 and the events from %d on", missed, cursor+1)
		}
		if holds := seqsOf(f.Events()); !slices.Equal(holds, countingFrom(1, f.Cursor())) {
			t.Fatalf("after the break the follower holds events %v, want every event from 1 to %d once", holds, f.Cursor())
		}
		// A move starts the follow over with the program's tail, on the room's ID, which the renames did not change.
		moveOn(t, c, srv)
		told.await(t, FollowMoved, 1)
		over := changes.await(t, "the snapshot after the move", func(change RoomChange) bool { return change.Over })
		if !slices.Equal(seqsOf(over.Events), countingFrom(over.Latest-1, over.Latest)) || over.State.GetRoom().GetName() != "R5" {
			t.Fatalf("after the move the follower holds %v of room %q, want the last two events of R5", seqsOf(over.Events),
				over.State.GetRoom().GetName())
		}
		handedOnce(t, changes.all())
		if broke := told.count(FollowBroke); broke != 1 {
			t.Errorf("the follower broke %d times, want once", broke)
		}
		f.Stop()
		if !errors.Is(f.Err(), context.Canceled) {
			t.Errorf("a stopped room follower ended with %v, want context.Canceled", f.Err())
		}
	})

	t.Run("the list", func(t *testing.T) {
		ctx := timed(t)
		current, err := rooms.State(ctx, &roomsv1.StateRequest{Room: "team"})
		if err != nil {
			t.Fatalf("RoomsService.State(team) failed: %v", err)
		}
		named := current.GetRoom().GetName()
		c, drops := droppingClient(t, srv, ClientOptions{})
		lists := newInbox[*roomsv1.WatchResponse]()
		told := newFollowed()
		opts, release := pausing(told)
		f := c.FollowRooms(ctx, &roomsv1.WatchRequest{}, lists.put, opts)
		lists.fedBy(f.Follower)
		first := lists.await(t, "the first list", (*roomsv1.WatchResponse).GetSnapshotEnd)
		if len(first.GetChanges()) != 1 || first.GetChanges()[0].GetSummary().GetName() != named || f.Room("team") == nil {
			t.Fatalf("the first list is %v, want team named %s", first.GetChanges(), named)
		}
		if _, err := rooms.Create(ctx, &roomsv1.CreateRequest{Id: "other", Name: "Other", Members: []*roomsv1.Member{
			{Profile: profile.Default}, {Profile: "helper"}}}); err != nil {
			t.Fatalf("RoomsService.Create(other) failed: %v", err)
		}
		undoLater(t, func(ctx context.Context) {
			roomsv1connect.NewRoomsServiceClient(j.c.Conn()).Disband(ctx, &roomsv1.DisbandRequest{Room: "other"})
		})
		lists.await(t, "the new room", func(list *roomsv1.WatchResponse) bool {
			return slices.ContainsFunc(list.GetChanges(), func(change *roomsv1.Change) bool { return change.GetRoom() == "other" })
		})
		// While the stream is down one room is renamed and the other disbanded, which a list of live rooms no longer holds.
		drops.cut()
		told.await(t, FollowBroke, 1)
		rename(t, "team", "R6")
		if _, err := rooms.Disband(ctx, &roomsv1.DisbandRequest{Room: "other"}); err != nil {
			t.Fatalf("RoomsService.Disband(other) failed: %v", err)
		}
		release()
		told.await(t, FollowResumed, 1)
		missed := lists.await(t, "what the list missed", func(list *roomsv1.WatchResponse) bool {
			return slices.ContainsFunc(list.GetChanges(), func(change *roomsv1.Change) bool { return change.GetGone() })
		})
		if missed.GetSnapshotEnd() || !slices.ContainsFunc(missed.GetChanges(), func(change *roomsv1.Change) bool {
			return change.GetRoom() == "team" && change.GetSummary().GetName() == "R6"
		}) {
			t.Fatalf("after the break the follower handed %v, want team renamed R6 and other gone, as changes", missed.GetChanges())
		}
		moveOn(t, c, srv)
		told.await(t, FollowMoved, 1)
		told.await(t, FollowResumed, 2)
		rename(t, "team", "R7")
		lists.await(t, "the rename after the move", func(list *roomsv1.WatchResponse) bool {
			return slices.ContainsFunc(list.GetChanges(), func(change *roomsv1.Change) bool { return change.GetSummary().GetName() == "R7" })
		})
		// Each summary was handed once: no change repeats the summary the follower handed last for its room.
		last := map[string]*roomsv1.Room{}
		for i, list := range lists.all() {
			if list.GetSnapshotEnd() != (i == 0) {
				t.Errorf("handed list %d has snapshot_end %t, want it on the first alone", i, list.GetSnapshotEnd())
			}
			for _, change := range list.GetChanges() {
				if before, ok := last[change.GetRoom()]; ok && proto.Equal(before, change.GetSummary()) {
					t.Errorf("the follower handed the summary of %s twice: %v", change.GetRoom(), before)
				}
				last[change.GetRoom()] = change.GetSummary()
			}
		}
		listed, err := rooms.List(ctx, &roomsv1.ListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var want, got []string
		for _, room := range listed.GetRooms() {
			want = append(want, room.GetId()+" "+room.GetName())
		}
		for _, room := range f.Rooms() {
			got = append(got, room.GetId()+" "+room.GetName())
		}
		if !slices.Equal(got, want) {
			t.Errorf("the follower holds %v, want what RoomsService.List lists: %v", got, want)
		}
	})

	t.Run("a file", func(t *testing.T) {
		ctx := timed(t)
		folder := t.TempDir()
		notes := filepath.Join(folder, "notes.txt")
		if err := os.WriteFile(notes, []byte("the notes"), 0o600); err != nil {
			t.Fatal(err)
		}
		empty := filepath.Join(folder, "empty.txt")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{folder, empty, filepath.Join(folder, "missing.txt")} {
			if _, err := setup.UploadRoomFile(ctx, "", "team", path); err == nil || !strings.HasSuffix(err.Error(), ".") {
				t.Errorf("UploadRoomFile(%s) = %v, want a refusal in a sentence", path, err)
			}
		}
		uploaded, err := setup.UploadRoomFile(ctx, "", "team", notes)
		if err != nil {
			t.Fatalf("UploadRoomFile(notes.txt) failed: %v", err)
		}
		if uploaded.GetFile().GetName() != "notes.txt" || len(uploaded.GetUploads().GetUploads()) != 1 {
			t.Fatalf("UploadRoomFile stored %v with pending uploads %v, want notes.txt pending", uploaded.GetFile(),
				uploaded.GetUploads().GetUploads())
		}
		if _, err := rooms.Send(ctx, &roomsv1.SendRequest{Room: "team", Text: "Read the notes.", Files: []*roomsv1.File{
			uploaded.GetFile()}}); err != nil {
			t.Fatalf("RoomsService.Send with the file failed: %v", err)
		}
		saved := t.TempDir()
		for _, want := range []string{"notes.txt", "notes-2.txt"} {
			path, err := setup.SaveRoomFile(ctx, "", "team", uploaded.GetFile().GetId(), saved)
			if err != nil || path != filepath.Join(saved, want) {
				t.Fatalf("SaveRoomFile wrote %q (%v), want %s in the folder, next to the file saved before", path, err, want)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "the notes" {
				t.Fatalf("the saved file holds %q (%v), want the notes", data, err)
			}
		}
	})
}

// roomScript answers RoomsService.Follow with its turns in order, the last one for every later open, and keeps the requests.
type roomScript struct {
	roomsv1connect.UnimplementedRoomsServiceHandler
	mu    sync.Mutex
	asked []*roomsv1.FollowRequest
	turns []func(stream roomsv1connect.RoomsServiceFollowServerStream) error
}

func (s *roomScript) Follow(_ context.Context, req *roomsv1.FollowRequest, stream roomsv1connect.RoomsServiceFollowServerStream) error {
	s.mu.Lock()
	turn := s.turns[min(len(s.asked), len(s.turns)-1)]
	s.asked = append(s.asked, proto.CloneOf(req))
	s.mu.Unlock()
	return turn(stream)
}

// requests returns the requests the script was opened with, in order.
func (s *roomScript) requests() []*roomsv1.FollowRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

// client returns a client of the script.
func (s *roomScript) client(t *testing.T) *Client {
	return scriptedClient(t, func(services *connect.Server) { roomsv1connect.RegisterRoomsServiceHandler(services, s) })
}

// roomSends returns a turn that sends messages in order and then ends the stream with end.
func roomSends(end error, messages ...*roomsv1.FollowResponse) func(roomsv1connect.RoomsServiceFollowServerStream) error {
	return func(stream roomsv1connect.RoomsServiceFollowServerStream) error {
		for _, message := range messages {
			if err := stream.Send(message); err != nil {
				return err
			}
		}
		return end
	}
}

// roomState is the state of the scripted room under name.
func roomState(name string) *roomsv1.FollowResponse {
	return &roomsv1.FollowResponse{State: &roomsv1.StateResponse{Room: &roomsv1.Room{Id: "team", Name: name}}}
}

// roomEvents is a message of the scripted room with its events from first to last.
func roomEvents(first, last int64) *roomsv1.FollowResponse {
	message := &roomsv1.FollowResponse{Cursor: last, Latest: last}
	for seq := first; seq <= last; seq++ {
		message.Events = append(message.Events, &roomsv1.Event{Room: "team", Seq: seq, Kind: "room.renamed"})
	}
	return message
}

// TestARoomFollowEndsWhenTheRoomGoesAndStartsOverWhenItsCursorIsRefused verifies, against a scripted server, that a refused cursor
// starts the follow over with the program's request on the room's ID, that a room that went, while the stream was open or while it was
// down, ends the follow with its words and no error, that a resume with no event held keeps the program's tail, and that a request the
// server refuses at the start ends the follower with that refusal.
func TestARoomFollowEndsWhenTheRoomGoesAndStartsOverWhenItsCursorIsRefused(t *testing.T) {
	broke := connect.NewError(connect.CodeUnavailable, "The server restarted.")
	snapshotEnd := func(cursor int64) *roomsv1.FollowResponse {
		return &roomsv1.FollowResponse{SnapshotEnd: true, Cursor: cursor, Latest: cursor}
	}
	uploads := &roomsv1.FollowResponse{Uploads: &roomsv1.Uploads{}}
	t.Run("a refused cursor and a room that goes", func(t *testing.T) {
		words := "The room was disbanded and its log has expired."
		script := &roomScript{turns: []func(roomsv1connect.RoomsServiceFollowServerStream) error{
			roomSends(broke, roomState("Release"), roomEvents(1, 2), uploads, snapshotEnd(2), roomEvents(3, 3)),
			roomSends(connect.NewError(connect.CodeInvalidArgument, "The log in Release ends at event 1, before cursor 3.")),
			roomSends(nil, roomState("Release again"), roomEvents(1, 1), uploads, snapshotEnd(1),
				&roomsv1.FollowResponse{Gone: true, GoneWords: words, Cursor: 1}),
		}}
		changes := newInbox[RoomChange]()
		told := newFollowed()
		f := script.client(t).FollowRoom(timed(t), &roomsv1.FollowRequest{Room: "Release"}, changes.put, promptly(told))
		if err := f.Wait(); err != nil {
			t.Fatalf("the follow of a room that went ended with %v, want no error", err)
		}
		asked := script.requests()
		want := []*roomsv1.FollowRequest{{Room: "Release"}, {Room: "team", After: 3, Disbanded: true}, {Room: "team"}}
		if !slices.EqualFunc(asked, want, func(a, b *roomsv1.FollowRequest) bool { return proto.Equal(a, b) }) {
			t.Errorf("the follower opened with %v, want %v", asked, want)
		}
		handed := changes.all()
		if len(handed) != 4 || !handed[0].Over || !slices.Equal(seqsOf(handed[0].Events), []int64{1, 2}) ||
			!slices.Equal(seqsOf(handed[1].Events), []int64{3}) || !handed[2].Over || !slices.Equal(seqsOf(handed[2].Events), []int64{1}) ||
			!handed[3].Gone || handed[3].GoneWords != words {
			t.Fatalf("the follower handed %+v, want the snapshot, event 3, the snapshot that started over, and the end", handed)
		}
		if gone, said := f.Gone(); !gone || said != words || !slices.Equal(seqsOf(f.Events()), []int64{1}) {
			t.Errorf("the follower holds gone %t (%q) with events %v, want the room gone with its words and event 1", gone, said,
				seqsOf(f.Events()))
		}
		wantTold := []FollowKind{FollowOpened, FollowBroke, FollowResumed, FollowEnded}
		if kinds := told.kinds(); !slices.Equal(kinds, wantTold) {
			t.Errorf("the follower told %v, want %v", kinds, wantTold)
		}
	})
	t.Run("a room that went while the stream was down", func(t *testing.T) {
		words := "Room not found. Use /rooms to list available rooms."
		script := &roomScript{turns: []func(roomsv1connect.RoomsServiceFollowServerStream) error{
			roomSends(broke, roomState("Release"), uploads, snapshotEnd(0)),
			roomSends(nil, roomState("Release"), roomEvents(1, 1), uploads, snapshotEnd(1), roomEvents(2, 2)),
			roomSends(broke),
			roomSends(connect.NewError(connect.CodeNotFound, words)),
		}}
		changes := newInbox[RoomChange]()
		f := script.client(t).FollowRoom(timed(t), &roomsv1.FollowRequest{Room: "team", Tail: 5}, changes.put, promptly(newFollowed()))
		if err := f.Wait(); err != nil {
			t.Fatalf("the follow of a room that went while the stream was down ended with %v, want no error", err)
		}
		asked := script.requests()
		want := []*roomsv1.FollowRequest{{Room: "team", Tail: 5}, {Room: "team", Tail: 5, Disbanded: true},
			{Room: "team", After: 2, Disbanded: true}, {Room: "team", After: 2, Disbanded: true}}
		if !slices.EqualFunc(asked, want, func(a, b *roomsv1.FollowRequest) bool { return proto.Equal(a, b) }) {
			t.Errorf("the follower opened with %v, want %v", asked, want)
		}
		handed := changes.all()
		if len(handed) == 0 || !handed[len(handed)-1].Gone || handed[len(handed)-1].GoneWords != words {
			t.Fatalf("the follower handed %+v, want the end with the server's words last", handed)
		}
		if holds := seqsOf(f.Events()); !slices.Equal(holds, []int64{1, 2}) {
			t.Errorf("the follower holds events %v, want 1 and 2", holds)
		}
	})
	t.Run("a request the server refuses", func(t *testing.T) {
		for _, code := range []connect.Code{connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodePermissionDenied} {
			script := &roomScript{turns: []func(roomsv1connect.RoomsServiceFollowServerStream) error{
				roomSends(connect.NewError(code, "Refused.")),
			}}
			f := script.client(t).FollowRoom(timed(t), &roomsv1.FollowRequest{Room: "team", After: 9}, nil, promptly(newFollowed()))
			if err := f.Wait(); connect.CodeOf(err) != code || len(script.requests()) != 1 {
				t.Errorf("a follow refused with %s ended with %v after %d opens, want that refusal after one", code, err,
					len(script.requests()))
			}
			if gone, _ := f.Gone(); gone {
				t.Errorf("a follow refused with %s at the start reads as a room that went", code)
			}
			if _, err := f.Earlier(timed(t), 5); err == nil {
				t.Errorf("Earlier on a follow refused with %s read the room, want the refusal", code)
			}
		}
	})
}

// botsFollowed follows the bot roster with one bot, and the relayed message counts, of a real embedded server through a change, a break
// while they changed, and a move, and verifies that a bot removed while it is followed ends the follower with NotFound.
func botsFollowed(t *testing.T, j *journey) {
	srv := j.srv
	ctx := timed(t)
	setup := clientOf(t, srv)
	helperProfile(t, ctx, setup)
	bots := botsv1connect.NewBotsServiceClient(setup.Conn())
	// retitle gives the bot helper title, as a step of t.
	retitle := func(t *testing.T, title string) {
		t.Helper()
		if _, err := bots.Add(timed(t), &botsv1.AddRequest{Name: "helper", Title: proto.String(title)}); err != nil {
			t.Fatalf("BotsService.Add(helper, %s) failed: %v", title, err)
		}
	}
	retitle(t, "Helper one")
	undoLater(t, func(ctx context.Context) {
		botsv1connect.NewBotsServiceClient(j.c.Conn()).Remove(ctx, &botsv1.RemoveRequest{Bot: "helper"})
	})
	titled := func(watched *botsv1.WatchResponse) string {
		return watched.GetBot().GetBot().GetTitle()
	}

	t.Run("the roster and a bot", func(t *testing.T) {
		ctx := timed(t)
		c, drops := droppingClient(t, srv, ClientOptions{})
		watched := newInbox[*botsv1.WatchResponse]()
		told := newFollowed()
		opts, release := pausing(told)
		f := c.FollowBots(ctx, &botsv1.WatchRequest{Bot: "helper", Messages: 5}, watched.put, opts)
		watched.fedBy(f.Follower)
		first := watched.await(t, "the first roster", (*botsv1.WatchResponse).GetSnapshotEnd)
		if first.GetRoster() == nil || titled(first) != "Helper one" {
			t.Fatalf("the first snapshot is %v, want the roster and the bot titled Helper one", first)
		}
		retitle(t, "Helper two")
		watched.await(t, "the bot titled Helper two", func(w *botsv1.WatchResponse) bool { return titled(w) == "Helper two" })
		drops.cut()
		told.await(t, FollowBroke, 1)
		retitle(t, "Helper three")
		release()
		told.await(t, FollowResumed, 1)
		watched.await(t, "the title given while the stream was down", func(w *botsv1.WatchResponse) bool {
			return titled(w) == "Helper three"
		})
		moveOn(t, c, srv)
		told.await(t, FollowMoved, 1)
		told.await(t, FollowResumed, 2)
		retitle(t, "Helper four")
		watched.await(t, "the title given after the move", func(w *botsv1.WatchResponse) bool { return titled(w) == "Helper four" })
		var roster *botsv1.RosterResponse
		var bot *botsv1.BotResponse
		for i, w := range watched.all() {
			if w.GetSnapshotEnd() != (i == 0) {
				t.Errorf("handed message %d has snapshot_end %t, want it on the first alone", i, w.GetSnapshotEnd())
			}
			if w.GetRoster() != nil && proto.Equal(w.GetRoster(), roster) || w.GetBot() != nil && proto.Equal(w.GetBot(), bot) {
				t.Errorf("the follower handed a part it had handed already: %v", w)
			}
			roster, bot = cmp.Or(w.GetRoster(), roster), cmp.Or(w.GetBot(), bot)
		}
		if titled(&botsv1.WatchResponse{Bot: f.Bot()}) != "Helper four" || f.Roster() == nil {
			t.Errorf("the follower holds the bot %v, want it titled Helper four with the roster", f.Bot())
		}
		if _, err := bots.Remove(ctx, &botsv1.RemoveRequest{Bot: "helper"}); err != nil {
			t.Fatalf("BotsService.Remove(helper) failed: %v", err)
		}
		if err := f.Wait(); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("the follower of a bot that was removed ended with %v, want NotFound", err)
		}
	})

	t.Run("the outbox", func(t *testing.T) {
		ctx := timed(t)
		c, drops := droppingClient(t, srv, ClientOptions{})
		counts := newInbox[*botsv1.OutboxResponse]()
		told := newFollowed()
		opts, release := pausing(told)
		f := c.FollowOutbox(ctx, &botsv1.OutboxRequest{}, counts.put, opts)
		counts.fedBy(f.Follower)
		counts.await(t, "the first counts", func(*botsv1.OutboxResponse) bool { return true })
		if _, err := bots.Sync(ctx, &botsv1.SyncRequest{Agents: []*botsv1.Agent{{Profile: "writer", Handle: "writer",
			Connection: "desk"}}}); err != nil {
			t.Fatalf("BotsService.Sync failed: %v", err)
		}
		if _, err := bots.Send(ctx, &botsv1.SendRequest{Bot: "writer@desk", Text: "Draft the notes."}); err != nil {
			t.Fatalf("BotsService.Send to a relayed bot failed: %v", err)
		}
		counts.await(t, "a message waiting for the relaying client", func(o *botsv1.OutboxResponse) bool { return o.GetPending() == 1 })
		drops.cut()
		told.await(t, FollowBroke, 1)
		if _, err := bots.Drain(ctx, &botsv1.DrainRequest{}); err != nil {
			t.Fatalf("BotsService.Drain failed: %v", err)
		}
		release()
		told.await(t, FollowResumed, 1)
		counts.await(t, "the message claimed while the stream was down", func(o *botsv1.OutboxResponse) bool {
			return o.GetPending() == 0 && o.GetClaimed() == 1
		})
		moveOn(t, c, srv)
		told.await(t, FollowMoved, 1)
		told.await(t, FollowResumed, 2)
		handed := counts.all()
		for i := 1; i < len(handed); i++ {
			if proto.Equal(handed[i], handed[i-1]) {
				t.Errorf("the follower handed the same counts twice in a row: %v", handed[i])
			}
		}
		if f.Counts().GetClaimed() != 1 {
			t.Errorf("the follower holds %v, want one claimed message", f.Counts())
		}
	})
}
