package server

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// roomsClient serves v as RoomsService in this process and returns a client for that service.
func roomsClient(v *Verbs) roomsv1connect.RoomsServiceClient {
	services := connect.NewServer()
	roomsv1connect.RegisterRoomsServiceHandler(services, &service{config: v.config, store: v.store, verbs: v})
	return roomsv1connect.NewRoomsServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// followed receives Follow messages until one satisfies done and returns all of them, failing the test when the stream ends first.
func followed(t *testing.T, stream roomsv1connect.RoomsServiceFollowClientStream,
	done func(*roomsv1.FollowResponse) bool) []*roomsv1.FollowResponse {
	t.Helper()
	var out []*roomsv1.FollowResponse
	for {
		message, err := stream.Receive()
		if err != nil {
			t.Fatalf("follow stream ended after %d messages: %v", len(out), err)
		}
		out = append(out, message)
		if done(message) {
			return out
		}
	}
}

// eventsIn returns the log events that some Follow messages carried, in order.
func eventsIn(messages []*roomsv1.FollowResponse) []*roomsv1.Event {
	var out []*roomsv1.Event
	for _, message := range messages {
		out = append(out, message.GetEvents()...)
	}
	return out
}

// TestFollowStreamsARoomFromASnapshotAndEveryChangeAfterIt verifies that Follow sends the state, the log after the cursor with no gap,
// and the pending uploads, closes the snapshot with snapshot_end, then sends each change once, and that a client that comes back with
// its cursor never gets an event twice.
func TestFollowStreamsARoomFromASnapshotAndEveryChangeAfterIt(t *testing.T) {
	v := ownerVerbs(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ownerMade(t, v, "team", "Release")
	_, _, _, err := v.Rename(ctx, ownerFrom, "team", "Launch", "")
	testFine(t, "renaming the room", err)
	client := roomsClient(v)
	stream, err := client.Follow(ctx, &roomsv1.FollowRequest{Profile: ownerFrom.Profile, Room: "team"})
	testFine(t, "opening the follow stream", err)
	snapshot := followed(t, stream, (*roomsv1.FollowResponse).GetSnapshotEnd)
	if state := snapshot[0].GetState(); state.GetRoom().GetName() != "Launch" || state.GetSettings() == nil {
		t.Fatalf("first snapshot message: want the room state with its settings, got %v", snapshot[0])
	}
	events, end := eventsIn(snapshot), snapshot[len(snapshot)-1]
	if len(events) == 0 || int64(len(events)) != end.GetCursor() || end.GetCursor() != end.GetLatest() {
		t.Fatalf("snapshot: want every event up to the end marker, got %d events, cursor %d, latest %d", len(events), end.GetCursor(),
			end.GetLatest())
	}
	for i, event := range events {
		if event.GetSeq() != int64(i+1) {
			t.Fatalf("snapshot event %d: want seq %d, got %d", i, i+1, event.GetSeq())
		}
	}
	if !slices.ContainsFunc(snapshot, func(message *roomsv1.FollowResponse) bool {
		return message.GetUploads() != nil && len(message.GetUploads().GetUploads()) == 0
	}) {
		t.Fatal("snapshot: want the empty list of pending uploads")
	}
	// An upload changes the pending uploads, and sending it with a message adds the message event and empties them again.
	kept, err := v.Upload(ctx, ownerFrom, room.Upload{Room: "team", ID: "upload-notes", Name: "notes.txt", Data: []byte("the notes")})
	testFine(t, "uploading a file", err)
	pending := followed(t, stream, func(message *roomsv1.FollowResponse) bool { return message.GetUploads() != nil })
	if uploads := pending[len(pending)-1].GetUploads().GetUploads(); len(uploads) != 1 || uploads[0].GetUpload() != "upload-notes" ||
		uploads[0].GetFile().GetId() != kept.ID || uploads[0].GetExpires() == nil {
		t.Fatalf("pending uploads after Upload: want upload-notes with its file and expiry, got %v", uploads)
	}
	_, _, err = v.Send(ctx, ownerFrom, "team", "m1", "", "", "Read the notes.", []room.File{kept})
	testFine(t, "sending the file", err)
	var sent []*roomsv1.FollowResponse
	cursor := end.GetCursor()
	for {
		sent = append(sent, followed(t, stream, func(message *roomsv1.FollowResponse) bool {
			return len(message.GetEvents()) > 0 || message.GetUploads() != nil
		})...)
		if eventsIn(sent) != nil && slices.ContainsFunc(sent, func(message *roomsv1.FollowResponse) bool {
			return message.GetUploads() != nil && len(message.GetUploads().GetUploads()) == 0
		}) {
			break
		}
	}
	fresh := eventsIn(sent)
	if fresh[0].GetSeq() != cursor+1 || !slices.ContainsFunc(fresh, func(event *roomsv1.Event) bool {
		return event.GetKind() == room.KindMessage && len(event.GetMessage().GetFiles()) == 1
	}) {
		t.Fatalf("events after the snapshot: want the message with its file right after cursor %d, got %v", cursor, fresh)
	}
	testFine(t, "closing the first stream", stream.Close())
	current, err := v.State(ctx, ownerFrom, "team", false)
	testFine(t, "reading the room after the message", err)
	cursor = current.Room.Latest
	// A client that comes back with its cursor gets the state and the uploads again but no event it has already.
	again, err := client.Follow(ctx, &roomsv1.FollowRequest{Profile: ownerFrom.Profile, Room: "team", After: cursor})
	testFine(t, "following again from the cursor", err)
	defer again.Close()
	back := followed(t, again, (*roomsv1.FollowResponse).GetSnapshotEnd)
	if eventsIn(back) != nil || back[len(back)-1].GetCursor() != cursor || back[0].GetState() == nil {
		t.Fatalf("snapshot from cursor %d: want the state and no event, got %v", cursor, back)
	}
	// A tail asks only for the newest events.
	tailed, err := client.Follow(ctx, &roomsv1.FollowRequest{Profile: ownerFrom.Profile, Room: "team", Tail: 1})
	testFine(t, "following the newest event", err)
	defer tailed.Close()
	if newest := eventsIn(followed(t, tailed, (*roomsv1.FollowResponse).GetSnapshotEnd)); len(newest) != 1 || newest[0].GetSeq() != cursor {
		t.Fatalf("snapshot with tail 1: want only event %d, got %v", cursor, newest)
	}
	// A cursor past the end of the log is refused before the stream starts.
	beyond, err := client.Follow(ctx, &roomsv1.FollowRequest{Profile: ownerFrom.Profile, Room: "team", After: cursor + 5})
	if err == nil {
		_, err = beyond.Receive()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("following from beyond the log: want InvalidArgument, got %v", err)
	}
}

// TestFollowRefusesARoomTheCallerDoesNotOwn verifies that Follow, like State, refuses a room with another owner.
func TestFollowRefusesARoomTheCallerDoesNotOwn(t *testing.T) {
	v := ownerVerbs(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ownerMade(t, v, "theirs", "Theirs")
	ownerElse(t, v, "theirs")
	stream, err := roomsClient(v).Follow(ctx, &roomsv1.FollowRequest{Profile: ownerFrom.Profile, Room: "theirs"})
	if err == nil {
		_, err = stream.Receive()
	}
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("following a foreign-owned room: want PermissionDenied, got %v", err)
	}
}

// TestLostTellsAGoneRoomFromABrokenRead verifies that a room that stopped being readable ends a follower with words, any other read
// error ends it with that error, and that only a room the store keeps a reason for counts as recorded.
func TestLostTellsAGoneRoomFromABrokenRead(t *testing.T) {
	for gone, want := range map[error]bool{room.ErrNoRoom: false, room.ErrExpired: true, room.ErrUncopied: true,
		refuse(room.ErrOwner, "Theirs belongs to another owner."): true} {
		if words, err := lost(gone); words == "" || err != nil {
			t.Errorf("lost(%v) = %q, %v, want words and no error", gone, words, err)
		}
		if recorded(gone) != want {
			t.Errorf("recorded(%v) = %t, want %t", gone, !want, want)
		}
	}
	broken := errors.New("disk I/O error")
	if words, err := lost(broken); words != "" || !errors.Is(err, broken) || recorded(broken) {
		t.Errorf("lost(%v) = %q, %v, want the error back and no record", broken, words, err)
	}
}

// goneOnly receives the one message that a resumed Follow sends for a gone room. It fails the test unless that message is gone with
// words and nothing else, and the stream ends after it.
func goneOnly(t *testing.T, stream roomsv1connect.RoomsServiceFollowClientStream) *roomsv1.FollowResponse {
	t.Helper()
	last, err := stream.Receive()
	if err != nil {
		t.Fatalf("resuming a gone room: want the gone message, got %v", err)
	}
	if !last.GetGone() || last.GetGoneWords() == "" || last.GetState() != nil || len(last.GetEvents()) != 0 || last.GetSnapshotEnd() {
		t.Fatalf("resuming a gone room: want gone with words and nothing else, got %v", last)
	}
	if extra, err := stream.Receive(); err == nil {
		t.Fatalf("resuming a gone room: want the stream to end after gone, got %v", extra)
	}
	return last
}

// TestAResumedFollowOfAGoneRoomEndsLikeALiveOne verifies that a client that follows a room, loses its stream, and resumes from its cursor
// after the room went gets the one gone message, with the words a live follower got: for a disbanded room with an expired log, for a
// copy its host stopped sharing, and for a room another owner took. A room disbanded while the client was away still streams, and a room
// ID with no record is not found.
func TestAResumedFollowOfAGoneRoomEndsLikeALiveOne(t *testing.T) {
	v := ownerVerbs(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	client := roomsClient(v)
	// opened follows id until its snapshot ends and returns the stream with the cursor the client keeps.
	opened := func(id string, after int64) (roomsv1connect.RoomsServiceFollowClientStream, int64) {
		stream, err := client.Follow(ctx, &roomsv1.FollowRequest{Profile: ownerFrom.Profile, Room: id, After: after})
		testFine(t, "following "+id, err)
		t.Cleanup(func() { stream.Close() })
		snapshot := followed(t, stream, (*roomsv1.FollowResponse).GetSnapshotEnd)
		return stream, snapshot[len(snapshot)-1].GetCursor()
	}
	// resumed follows id again from cursor, the way a client does after its stream broke.
	resumed := func(id string, cursor int64) roomsv1connect.RoomsServiceFollowClientStream {
		stream, err := client.Follow(ctx, &roomsv1.FollowRequest{Profile: ownerFrom.Profile, Room: id, After: cursor})
		testFine(t, "resuming "+id, err)
		t.Cleanup(func() { stream.Close() })
		return stream
	}
	// ended reads a live follower to its gone message and returns the words.
	ended := func(stream roomsv1connect.RoomsServiceFollowClientStream) string {
		live := followed(t, stream, (*roomsv1.FollowResponse).GetGone)
		return live[len(live)-1].GetGoneWords()
	}

	// A hosted room disbanded while the client was away still streams from the cursor, even without disbanded in the request.
	ownerMade(t, v, "team", "Release")
	broken, cursor := opened("team", 0)
	testFine(t, "breaking the stream", broken.Close())
	_, _, err := v.Disband(ctx, ownerFrom, "team")
	testFine(t, "disbanding the room", err)
	live, _ := opened("team", cursor)
	// Once its log expires, the live follower and a resumed one end with the same words.
	ownerRewrite(t, v, `UPDATE rooms SET disbanded_at = ? WHERE id = ?`, time.Now().Add(-room.Retention-time.Hour).UnixMilli(), "team")
	_, err = v.store.Prune(ctx)
	testFine(t, "expiring the log", err)
	words := ended(live)
	if again := goneOnly(t, resumed("team", cursor)); again.GetGoneWords() != words || again.GetCursor() != cursor ||
		!strings.Contains(words, "expired") {
		t.Fatalf("resuming a room with an expired log: want gone at cursor %d with %q, got %v", cursor, words, again)
	}

	// A copy its host stopped sharing ends both ways with words that name the host.
	ownerCopy(t, v, "copy", "Copy")
	live, cursor = opened("copy", 0)
	dropped, err := v.store.DropReplica(ctx, "copy", "home")
	testFine(t, "dropping the copy", err)
	if !dropped {
		t.Fatal("dropping the copy: want it dropped")
	}
	words = ended(live)
	if again := goneOnly(t, resumed("copy", cursor)); again.GetGoneWords() != words || !strings.Contains(words, "Home stopped sharing") {
		t.Fatalf("resuming a removed copy: want gone with %q, got %v", words, again)
	}

	// A room another owner took ends both ways with the refusal words.
	ownerMade(t, v, "theirs", "Theirs")
	live, cursor = opened("theirs", 0)
	ownerElse(t, v, "theirs")
	words = ended(live)
	if again := goneOnly(t, resumed("theirs", cursor)); again.GetGoneWords() != words {
		t.Fatalf("resuming a room another owner took: want gone with %q, got %v", words, again)
	}

	// A room ID this icebath has no record of is not found, resumed or not.
	nowhere, err := client.Follow(ctx, &roomsv1.FollowRequest{Profile: ownerFrom.Profile, Room: "nowhere", After: 3})
	if err == nil {
		_, err = nowhere.Receive()
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("resuming a room never known: want NotFound, got %v", err)
	}
}

// TestWatchSendsEverySummaryThenEachChange verifies that Watch sends every room summary with snapshot_end first, then the summary of a
// changed room, and a disbanded room once as gone.
func TestWatchSendsEverySummaryThenEachChange(t *testing.T) {
	v := ownerVerbs(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ownerMade(t, v, "team", "Release")
	ownerMade(t, v, "other", "Other")
	stream, err := roomsClient(v).Watch(ctx, &roomsv1.WatchRequest{Profile: ownerFrom.Profile})
	testFine(t, "opening the watch stream", err)
	defer stream.Close()
	first, err := stream.Receive()
	testFine(t, "reading the first watch message", err)
	if !first.GetSnapshotEnd() || len(first.GetChanges()) != 2 || first.GetChanges()[0].GetSummary().GetName() != "Other" ||
		first.GetChanges()[1].GetSummary().GetName() != "Release" {
		t.Fatalf("first watch message: want both summaries and snapshot_end, got %v", first)
	}
	_, _, _, err = v.Rename(ctx, ownerFrom, "team", "Launch", "")
	testFine(t, "renaming the room", err)
	renamed, err := stream.Receive()
	testFine(t, "reading the rename", err)
	if renamed.GetSnapshotEnd() || len(renamed.GetChanges()) != 1 || renamed.GetChanges()[0].GetSummary().GetName() != "Launch" {
		t.Fatalf("watch message after a rename: want the renamed summary alone, got %v", renamed)
	}
	_, _, err = v.Disband(ctx, ownerFrom, "team")
	testFine(t, "disbanding the room", err)
	for {
		gone, err := stream.Receive()
		testFine(t, "reading the disbanding", err)
		if at := slices.IndexFunc(gone.GetChanges(), func(change *roomsv1.Change) bool { return change.GetRoom() == "team" }); at >= 0 {
			if change := gone.GetChanges()[at]; !change.GetGone() || change.GetSummary() != nil {
				t.Fatalf("watch message after disbanding: want team gone without a summary, got %v", change)
			}
			return
		}
	}
}

// TestUploadedNamesNeverLeaveTheRoomFiles verifies that an upload with a name that climbs out of its folder keeps only its last
// element, lands in the room store under a stored ID, and writes nothing under its own name anywhere in the settings folder.
func TestUploadedNamesNeverLeaveTheRoomFiles(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	ownerMade(t, v, "team", "Release")
	for i, given := range []string{"../../escape.txt", `..\..\escape.txt`, "/etc/escape.txt", `C:\Windows\escape.txt`} {
		kept, err := v.Upload(ctx, ownerFrom, room.Upload{Room: "team", Name: given, Data: []byte("payload " + given)})
		testFine(t, "uploading "+given, err)
		if kept.Name != "escape.txt" || strings.ContainsAny(kept.Name, `/\`) {
			t.Errorf("upload %d named %q: want the stored name escape.txt, got %q", i, given, kept.Name)
		}
	}
	root := filepath.Dir(v.config.Dir())
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == "escape.txt" {
			t.Errorf("an upload wrote %s under its own name", path)
		}
		return nil
	})
	testFine(t, "walking the settings folder", err)
	blobs, err := os.ReadDir(filepath.Join(v.store.Folder(), "files"))
	testFine(t, "reading the room files folder", err)
	if len(blobs) == 0 {
		t.Fatal("want the uploads stored in the room files folder, found nothing there")
	}
	staged, err := v.Uploads(ctx, ownerFrom, "team", false)
	testFine(t, "listing pending uploads", err)
	if len(staged) != 4 {
		t.Fatalf("pending uploads: want 4, got %d", len(staged))
	}
}

// TestWithdrawFreesAPendingUpload verifies that Withdraw deletes an upload that waits for a message, answers a second withdrawal with no
// upload, and refuses an upload a message took.
func TestWithdrawFreesAPendingUpload(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	ownerMade(t, v, "team", "Release")
	_, err := v.Upload(ctx, ownerFrom, room.Upload{Room: "team", ID: "upload-a", Name: "a.txt", Data: []byte("first")})
	testFine(t, "uploading a.txt", err)
	sent, err := v.Upload(ctx, ownerFrom, room.Upload{Room: "team", ID: "upload-b", Name: "b.txt", Data: []byte("second")})
	testFine(t, "uploading b.txt", err)
	gone, existed, err := v.Withdraw(ctx, ownerFrom, "team", "upload-a")
	if err != nil || !existed || gone.Name != "a.txt" {
		t.Fatalf("withdrawing upload-a = %v, %t, %v, want a.txt withdrawn", gone, existed, err)
	}
	if _, existed, err := v.Withdraw(ctx, ownerFrom, "team", "upload-a"); err != nil || existed {
		t.Fatalf("withdrawing upload-a again = %t, %v, want nothing to withdraw", existed, err)
	}
	staged, err := v.Uploads(ctx, ownerFrom, "team", false)
	testFine(t, "listing pending uploads", err)
	if len(staged) != 1 || staged[0].Upload != "upload-b" {
		t.Fatalf("pending uploads after the withdrawal: want upload-b alone, got %v", staged)
	}
	_, _, err = v.Send(ctx, ownerFrom, "team", "m1", "", "", "Here.", []room.File{sent})
	testFine(t, "sending b.txt", err)
	if _, _, err := v.Withdraw(ctx, ownerFrom, "team", "upload-b"); !errors.Is(err, room.ErrFileTaken) {
		t.Fatalf("withdrawing a sent upload: want room.ErrFileTaken, got %v", err)
	}
	said, ok, err := v.Run(ctx, ownerFrom, "uploads team")
	if err != nil || !ok || !strings.Contains(said, "No upload waits") {
		t.Fatalf("/rooms uploads after the message took the last upload = %q, %t, %v", said, ok, err)
	}
}

// TestFilesListsTheNewestFilesFirst verifies that Files pages the files room messages carry from the newest event back, and that a page
// ends between events.
func TestFilesListsTheNewestFilesFirst(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	ownerMade(t, v, "team", "Release")
	var names []string
	for _, name := range []string{"one.txt", "two.txt", "three.txt"} {
		kept, err := v.Upload(ctx, ownerFrom, room.Upload{Room: "team", Name: name, Data: []byte(name)})
		testFine(t, "uploading "+name, err)
		_, _, err = v.Send(ctx, ownerFrom, "team", "", "", "", "Here is "+name+".", []room.File{kept})
		testFine(t, "sending "+name, err)
		names = append([]string{name}, names...)
	}
	carried, cursor, more, err := v.Files(ctx, ownerFrom, "team", 0, 2, false)
	testFine(t, "listing the newest files", err)
	if len(carried) != 2 || carried[0].Name != names[0] || carried[1].Name != names[1] || !more || cursor < 1 || cursor > carried[1].Seq {
		t.Fatalf("first page of files: want %v with more and a cursor before the second event, got %v, %d, %t", names[:2], carried,
			cursor, more)
	}
	rest, cursor, more, err := v.Files(ctx, ownerFrom, "team", cursor, 2, false)
	testFine(t, "listing earlier files", err)
	if len(rest) != 1 || rest[0].Name != names[2] || more || cursor != 0 {
		t.Fatalf("second page of files: want %s alone and no more, got %v, %d, %t", names[2], rest, cursor, more)
	}
	said, ok, err := v.Run(ctx, ownerFrom, "files team")
	if err != nil || !ok || !strings.Contains(said, names[0]) || strings.Index(said, names[0]) > strings.Index(said, names[2]) {
		t.Fatalf("/rooms files team = %q, %t, %v, want the newest file first", said, ok, err)
	}
}

// TestListKeepsLiveHostedRoomsFirst verifies that List orders live rooms hosted here first, then live copies, then disbanded rooms.
func TestListKeepsLiveHostedRoomsFirst(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	old := ownerMade(t, v, "old", "Old")
	_, err := v.store.Disband(ctx, old.Binding())
	testFine(t, "disbanding the old room", err)
	ownerCopy(t, v, "copy", "Shared copy")
	ownerMade(t, v, "alpha", "Alpha")
	states, more, err := v.List(ctx, ownerFrom, true, 0, 0)
	testFine(t, "listing rooms, disbanded rooms included", err)
	if got := ownerShown(states); !slices.Equal(got, []string{"alpha", "copy", "old"}) || more {
		t.Fatalf("List(disbanded=true): want alpha, copy, old, got %v (more=%t)", got, more)
	}
	paged, more, err := v.List(ctx, ownerFrom, true, 1, 1)
	testFine(t, "listing the second room", err)
	if got := ownerShown(paged); !slices.Equal(got, []string{"copy"}) || !more {
		t.Fatalf("List(disbanded=true, limit 1, offset 1): want copy with more, got %v (more=%t)", got, more)
	}
}

// TestEveryVerbIsInTheUsageAndTheGuide verifies that the /rooms usage and help list every subcommand the catalog runs and nothing else.
func TestEveryVerbIsInTheUsageAndTheGuide(t *testing.T) {
	v := ownerVerbs(t)
	listed := strings.Split(strings.TrimSuffix(strings.TrimPrefix(Usage, "["), "] ..."), "|")
	var names []string
	for _, found := range v.catalog() {
		names = append(names, found.name)
		if !strings.Contains(guide, "`"+found.name) {
			t.Errorf("/rooms help does not list %s", found.name)
		}
	}
	if want := append(names, "help"); !slices.Equal(listed, want) {
		t.Errorf("/rooms usage lists %v, want %v", listed, want)
	}
}

// TestEveryReasonHasWords verifies that every reason code a room records has its own sentences, that an unknown code reads as words,
// that a reason in words comes back as a sentence, and that each change kind a room copy queues has a distinct phrase.
func TestEveryReasonHasWords(t *testing.T) {
	said := lang.English()
	for _, code := range []string{"auth", "rate_limit", "quota", "context_overflow", "invalid_request", "model_not_found", "server",
		"network", "content_filter", "empty_response", "turn_deadline_exceeded", "unknown", "stopped", "superseded_by_newer_message",
		"member_unavailable", "member_unreachable", "member_unseated", "outcome_unknown", "run_cut_off", "max_rounds", "max_messages",
		"silent_round", "prepare_failed", "not_configured", "invalid_configuration", "approvals_off", "too_much_work", "tasks_missing",
		"unreadable_work"} {
		if words := gloss(said, code); words == "" || strings.Contains(words, "_") || !strings.HasSuffix(words, ".") {
			t.Errorf("reason %s: want its own sentences, got %q", code, words)
		}
	}
	for given, want := range map[string]string{"": "", "  ": "", "disk_full": "Disk full.", "The peer said no": "The peer said no.",
		" max_rounds ": gloss(said, "max_rounds")} {
		if got := reasoned(said, given); got != want {
			t.Errorf("reasoned(%q) = %q, want %q", given, got, want)
		}
	}
	event := toEvent(said, room.Event{Room: "team", Seq: 3, Payload: room.Activity{Discussion: "user:1", Thread: "main",
		Status: room.ActivityBounded, Reason: "max_rounds"}})
	if event.GetActivity().GetReasonWords() != gloss(said, "max_rounds") {
		t.Errorf("activity event: want the words of max_rounds, got %q", event.GetActivity().GetReasonWords())
	}
	phrases := map[string]bool{}
	for _, op := range []string{room.OpSend, room.OpRename, room.OpStop, room.OpContinue, room.OpApprove, room.OpRetry, room.OpDiscard,
		room.OpDisband, room.OpFetch, room.OpConfigure, room.OpMembers} {
		words := changeWords(said, op)
		if words == "" || strings.EqualFold(words, op) || phrases[words] {
			t.Errorf("queued change %s: want a distinct phrase, got %q", op, words)
		}
		phrases[words] = true
	}
	if got := changeWords(said, "re_seat"); got != "Re seat" {
		t.Errorf("changeWords(re_seat) = %q, want Re seat", got)
	}
}
