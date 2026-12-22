package icebath

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// spoke returns the event of a stored message with ID id of role, with text.
func spoke(id int64, role sessionsv1.Role, text string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Message{Message: &sessionsv1.Message{Id: id, Role: role, Text: text}}}
}

// called returns the event of an assistant message with ID id that calls calls, each a tool call ID and the tool it runs.
func called(id int64, calls ...[2]string) *agentv1.WatchResponse {
	message := &sessionsv1.Message{Id: id, Role: sessionsv1.Role_ROLE_ASSISTANT}
	for _, each := range calls {
		message.ToolCalls = append(message.ToolCalls, &sessionsv1.ToolCall{Id: each[0], Name: "tool_search",
			Labels: []*sessionsv1.ToolLabel{{Name: each[1], LatestOnly: true}}})
	}
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Message{Message: message}}
}

// answered returns the event of the result with ID id of the tool call with ID call.
func answered(id int64, call string, failed bool) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Message{Message: &sessionsv1.Message{Id: id, Role: sessionsv1.Role_ROLE_TOOL,
		ToolCallId: call, Failed: failed}}}
}

// opening returns the cursor that opens a stream, resumed or starting the session over.
func opening(epoch string, sequence uint64, resumed bool) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Cursor{Cursor: &agentv1.Cursor{Epoch: epoch, Sequence: sequence,
		Resumed: resumed}}}
}

// closing returns the end of an opening snapshot.
func closing(busy bool) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_SnapshotEnd{SnapshotEnd: &agentv1.SnapshotEnd{Busy: busy, Live: true}}}
}

// TestTheTranscriptPairsNumbersAndRewinds applies a recorded run of events: replies are numbered from each user message, each tool result
// pairs with the oldest call of its ID still waiting, the newest successful call of a tool in a reply is the latest one, an edit replaces
// a message by its ID, a question batch with no ID clears the questions, the task list with the highest revision stays, and a rewind keeps
// the notices and the first messages and gives back the first user message it dropped.
func TestTheTranscriptPairsNumbersAndRewinds(t *testing.T) {
	var tr Transcript
	for _, event := range []*agentv1.WatchResponse{
		opening("e1", 0, false),
		{Event: &agentv1.WatchResponse_Title{Title: "A session"}},
		spoke(1, sessionsv1.Role_ROLE_USER, "first"),
		called(2, [2]string{"a", "read"}, [2]string{"b", "read"}),
		answered(3, "a", false),
		answered(4, "b", true),
		{Event: &agentv1.WatchResponse_Notice{Notice: "A notice between the replies."}},
		closing(false),
		spoke(5, sessionsv1.Role_ROLE_USER, "second"),
		called(6, [2]string{"x", "read"}),
		called(7, [2]string{"x", "read"}),
		answered(8, "x", false),
		answered(9, "x", false),
	} {
		tr.Apply(event)
	}
	entries := tr.Entries()
	if len(entries) != 10 || tr.Title() != "A session" || !tr.Settled() {
		t.Fatalf("the transcript holds %d entries titled %q, settled %t, want 10 titled A session and settled", len(entries), tr.Title(),
			tr.Settled())
	}
	replies := []int{1, 1, 1, 1, 1, 2, 2, 2, 2, 2}
	for i, e := range entries {
		if e.Reply != replies[i] {
			t.Errorf("entry %d is in reply %d, want %d", i, e.Reply, replies[i])
		}
	}
	if !slices.Equal(entries[1].Results, []int{2, 3}) || !entries[2].Answered || entries[4].Notice == "" {
		t.Errorf("the calls of entry 1 paired with %v, want 2 and 3, and the notice stays between the replies", entries[1].Results)
	}
	if !slices.Equal(entries[6].Results, []int{8}) || !slices.Equal(entries[7].Results, []int{9}) {
		t.Errorf("two calls of one ID paired with %v and %v, want the oldest first: 8 then 9", entries[6].Results, entries[7].Results)
	}
	if !tr.Latest(1, 0) || tr.Latest(1, 1) || tr.Latest(6, 0) || !tr.Latest(7, 0) || tr.Latest(0, 0) {
		t.Error("the latest successful call of read in each reply is not the newest one that succeeded")
	}
	edited := &sessionsv1.Message{Id: 1, Role: sessionsv1.Role_ROLE_USER, Text: "first, edited"}
	if did := tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: edited}}); !slices.Equal(did.Changed, []int{0}) ||
		tr.Entries()[0].Message.GetText() != "first, edited" {
		t.Errorf("an edit changed %v, want the first entry replaced", did.Changed)
	}
	tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Questions{Questions: &agentv1.Questions{Id: "q"}}})
	tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Questions{Questions: &agentv1.Questions{}}})
	if tr.Questions() != nil {
		t.Error("a question batch with no ID left the questions in place")
	}
	tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Todos{Todos: &agentv1.Todos{Revision: 2}}})
	tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Todos{Todos: &agentv1.Todos{Revision: 1}}})
	if tr.Todos().GetRevision() != 2 {
		t.Errorf("the task list kept revision %d, want the highest, 2", tr.Todos().GetRevision())
	}
	did := tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Rewind{Rewind: &agentv1.Rewind{Messages: 3}}})
	entries = tr.Entries()
	if did.Taken != "second" || did.Cut != 6 || len(entries) != 4 || entries[3].Notice == "" {
		t.Errorf("a rewind to 3 messages cut %d, gave back %q and kept %d entries, want 6 cut, second given back, the notice kept", did.Cut,
			did.Taken, len(entries))
	}
	if !slices.Equal(entries[1].Results, []int{2, -1}) || !tr.Latest(1, 0) {
		t.Errorf("after the rewind the calls of entry 1 pair with %v, want the kept result and none", entries[1].Results)
	}
}

// TestASnapshotReplacesWhatItCovers verifies that a cursor that starts the session over drops the prompts, the queue and the draft at once,
// and that the end of its snapshot clears whatever the snapshot did not send, while a cursor that resumes keeps everything.
func TestASnapshotReplacesWhatItCovers(t *testing.T) {
	var tr Transcript
	for _, event := range []*agentv1.WatchResponse{
		opening("e1", 0, false),
		spoke(1, sessionsv1.Role_ROLE_USER, "hello"),
		closing(false),
		{Sequence: 1, Event: &agentv1.WatchResponse_Busy{Busy: true}},
		{Sequence: 2, Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Text: "Hel"}}},
		{Sequence: 3, Event: &agentv1.WatchResponse_Approvals{Approvals: &agentv1.Approvals{Pending: []*agentv1.Approval{{Id: "p"}}}}},
		{Sequence: 4, Event: &agentv1.WatchResponse_Activity{Activity: "Summarizing"}},
		{Sequence: 5, Event: &agentv1.WatchResponse_Queue{Queue: &agentv1.Queue{Messages: []*agentv1.Pending{{}}}}},
		{Sequence: 6, Event: &agentv1.WatchResponse_Attached{Attached: &agentv1.AttachedResponse{}}},
	} {
		tr.Apply(event)
	}
	resumed := tr.clone()
	resumed.Apply(opening("e1", 6, true))
	resumed.Apply(closing(true))
	if len(resumed.Approvals()) != 1 || resumed.Queue() == nil || resumed.Activity() == "" || resumed.Attached() == nil {
		t.Error("a stream that resumed from its cursor dropped what it held")
	}
	if text, _ := resumed.Draft(); text != "Hel" || !resumed.Busy() {
		t.Errorf("a stream that resumed holds the draft %q, busy %t, want Hel while busy", text, resumed.Busy())
	}
	if did := tr.Apply(opening("e2", 9, false)); !did.Reset || len(tr.Entries()) != 0 || len(tr.Approvals()) != 0 || tr.Queue() != nil {
		t.Error("a cursor that starts the session over kept the entries, the prompts or the queue")
	}
	if !tr.Busy() || tr.Activity() == "" {
		t.Error("a cursor that starts the session over dropped the busy state or the activity before its snapshot ended")
	}
	tr.Apply(spoke(1, sessionsv1.Role_ROLE_USER, "hello"))
	tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Busy{Busy: true}})
	tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Text: "Hello th"}}})
	if did := tr.Apply(closing(true)); !did.Settled {
		t.Error("the end of the snapshot was not told")
	}
	if text, _ := tr.Draft(); text != "Hello th" || tr.Activity() != "" || tr.Attached() != nil || !tr.Busy() || len(tr.Entries()) != 1 {
		t.Errorf("after the snapshot the transcript holds the draft %q, activity %q, staged %v, busy %t, want the snapshot's draft and nothing "+
			"it did not send", text, tr.Activity(), tr.Attached(), tr.Busy())
	}
	tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Busy{Busy: false}})
	if text, _ := tr.Draft(); text != "" || tr.Busy() {
		t.Error("a reply that ended left its draft")
	}
	renewed := tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Renewed{Renewed: "next"}})
	if !renewed.Reset || !renewed.Renewed || renewed.Session != "next" || len(tr.Entries()) != 0 || tr.Title() != "" {
		t.Errorf("a renewal applied as %+v, want the whole transcript reset for the next session", renewed)
	}
}

// TestTheSessionCursorFollowsTheProtocol verifies the cursor rules of a session follower: the first request carries no cursor, a
// numbered event at or below the held number is dropped, a stream opened again asks for the events after the held one, a resumed cursor
// on the held epoch keeps the follower's number while one of another epoch replaces it, a continuation and a renewal move the follower
// to the next session with no cursor, a renewal and a released session reopen at once, and a move asks for no cursor.
func TestTheSessionCursorFollowsTheProtocol(t *testing.T) {
	w := &SessionFollower{session: "s1"}
	if first := w.request(OpeningFirst); first.GetSessionId() != "s1" || first.GetAfterSequence() != 0 || first.GetEpoch() != "" {
		t.Errorf("the first request is %v, want s1 with no cursor", first)
	}
	w.take(opening("e1", 5, false))
	w.take(&agentv1.WatchResponse{Sequence: 6, Event: &agentv1.WatchResponse_Busy{Busy: true}})
	if _, ok := w.take(&agentv1.WatchResponse{Sequence: 6, Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Text: "x"}}}); ok {
		t.Error("an event at the held number was taken again")
	}
	if again := w.request(OpeningAgain); again.GetAfterSequence() != 6 || again.GetEpoch() != "e1" {
		t.Errorf("the request after a break is %v, want the events after 6 of e1", again)
	}
	w.take(opening("e1", 9, true))
	if _, sequence, _ := w.Cursor(); sequence != 6 {
		t.Errorf("a resumed cursor set the number to %d, want the follower's own 6", sequence)
	}
	w.take(&agentv1.WatchResponse{Sequence: 7, Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Text: "y"}}})
	w.request(OpeningAgain)
	w.take(opening("e2", 3, true))
	if epoch, sequence, ok := w.Cursor(); !ok || epoch != "e2" || sequence != 3 {
		t.Errorf("a cursor of another epoch left %s %d, want e2 3", epoch, sequence)
	}
	told, ok := w.take(&agentv1.WatchResponse{Sequence: 4, Event: &agentv1.WatchResponse_Continued{Continued: "s2"}})
	if _, _, numbered := w.Cursor(); !ok || told.Session != "s2" || w.Session() != "s2" || numbered {
		t.Errorf("a continuation left the follower on %s (told %s, numbered %t), want s2 with no cursor", w.Session(), told.Session, numbered)
	}
	if w.ended(connect.NewError(connect.CodeAborted, "Released.")) != AfterNow ||
		w.ended(connect.NewError(connect.CodeUnavailable, "Stopping.")) != AfterPause {
		t.Error("a released session does not reopen at once, or a stopping server does")
	}
	w.request(OpeningAgain)
	w.take(opening("e3", 1, false))
	w.take(&agentv1.WatchResponse{Sequence: 2, Event: &agentv1.WatchResponse_Renewed{Renewed: "s3"}})
	if w.ended(nil) != AfterNow {
		t.Error("a renewed session does not reopen at once")
	}
	if next := w.request(OpeningAgain); next.GetSessionId() != "s3" || next.GetAfterSequence() != 0 || next.GetEpoch() != "" {
		t.Errorf("the request after a renewal is %v, want s3 with no cursor", next)
	}
	w.take(opening("e4", 8, false))
	if moved := w.request(OpeningMoved); moved.GetAfterSequence() != 0 || moved.GetEpoch() != "" {
		t.Errorf("the request after a move is %v, want no cursor", moved)
	}
}

// TestAStoredSessionHandsOverToItsRun verifies that a stream that showed a session as stored and then hands over to the session's live
// run keeps what it showed, adds what the run sends after it, and is live from the end of the second snapshot.
func TestAStoredSessionHandsOverToItsRun(t *testing.T) {
	var tr Transcript
	for _, event := range []*agentv1.WatchResponse{
		opening("", 0, false),
		spoke(1, sessionsv1.Role_ROLE_USER, "hello"),
		spoke(2, sessionsv1.Role_ROLE_ASSISTANT, "hi"),
		{Event: &agentv1.WatchResponse_SnapshotEnd{SnapshotEnd: &agentv1.SnapshotEnd{}}},
	} {
		tr.Apply(event)
	}
	if tr.Live() || len(tr.Entries()) != 2 {
		t.Fatalf("the stored session shows %d entries, live %t, want 2 and not live", len(tr.Entries()), tr.Live())
	}
	for _, event := range []*agentv1.WatchResponse{
		opening("e1", 4, true),
		spoke(3, sessionsv1.Role_ROLE_USER, "again"),
		{Event: &agentv1.WatchResponse_Busy{Busy: true}},
		closing(true),
	} {
		if did := tr.Apply(event); did.Reset {
			t.Fatalf("the hand-over to the run started the transcript over at %v", event)
		}
	}
	if entries := tr.Entries(); len(entries) != 3 || entries[2].Reply != 2 || !tr.Live() || !tr.Busy() {
		t.Errorf("after the hand-over the transcript holds %d entries, live %t, busy %t, want 3, live and busy", len(entries), tr.Live(),
			tr.Busy())
	}
}

// TestSubagentEventsMergeIntoTheFanOut verifies that a subagent's events merge into one entry by its ID, that a progress event never
// revives one that ended, and that an event of a subagent never started is dropped.
func TestSubagentEventsMergeIntoTheFanOut(t *testing.T) {
	var tr Transcript
	for _, sub := range []*agentv1.Subagent{
		{Kind: "progress", Id: "lost"},
		{Kind: "spawn_requested", Id: "s1", Goal: "Read the code", TaskIndex: 1},
		{Kind: "start", Id: "s1"},
		{Kind: "tool", Id: "s1", Tool: "read", ToolCount: 2},
		{Kind: "complete", Id: "s1", Status: "FAILED", Summary: "It broke."},
		{Kind: "progress", Id: "s1"},
		{Kind: "start", DelegationId: "d", TaskIndex: 0},
	} {
		tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Subagent{Subagent: sub}})
	}
	agents := tr.Subagents()
	if len(agents) != 2 {
		t.Fatalf("the fan-out holds %d subagents, want 2", len(agents))
	}
	if agents[0].GetId() != "d:0" || agents[0].GetStatus() != "running" {
		t.Errorf("the subagent without an ID is %s %s, want d:0 running", agents[0].GetId(), agents[0].GetStatus())
	}
	if s := agents[1]; s.GetStatus() != "failed" || s.GetGoal() != "Read the code" || s.GetToolCount() != 2 || s.GetSummary() != "It broke." {
		t.Errorf("the merged subagent is %v, want failed with its goal, tool count and summary", s)
	}
}

// sessionAt returns the entries of a transcript as their messages and notices, for comparing two transcripts of one session.
func sessionAt(tr *Transcript) []Entry {
	entries := tr.Entries()
	for i := range entries {
		entries[i].Turn = nil
	}
	return entries
}

// sameEntries reports whether two transcripts hold the same messages, notices and extension messages in the same order, paired and
// numbered alike.
func sameEntries(a, b []Entry) bool {
	return slices.EqualFunc(a, b, func(x, y Entry) bool {
		return proto.Equal(x.Message, y.Message) && x.Notice == y.Notice && x.Reply == y.Reply && slices.Equal(x.Results, y.Results) &&
			x.Answered == y.Answered && (x.Posted == nil) == (y.Posted == nil) && (x.Posted == nil || *x.Posted == *y.Posted)
	})
}

// unlike says where two lists of entries first differ, for the message of a comparison that failed: the first pair sameEntries tells
// apart, written out, or how many entries each list has when one is longer.
func unlike(a, b []Entry) string {
	for i := range min(len(a), len(b)) {
		if !sameEntries(a[i:i+1], b[i:i+1]) {
			return fmt.Sprintf("entry %d is %s in the first and %s in the second", i, entryText(a[i]), entryText(b[i]))
		}
	}
	if len(a) != len(b) {
		return fmt.Sprintf("the first has %d entries and the second has %d", len(a), len(b))
	}
	return "no entry differs"
}

// entryText writes out the fields sameEntries compares in an entry.
func entryText(e Entry) string {
	posted := "none"
	if e.Posted != nil {
		posted = fmt.Sprintf("%+v", *e.Posted)
	}
	return fmt.Sprintf("{message %v, notice %q, reply %d, results %v, answered %t, posted %s}", e.Message, e.Notice, e.Reply, e.Results,
		e.Answered, posted)
}

// shown returns the event of an extension's message: a post, or an edit when edited is set.
func shown(t *testing.T, extension, id, text string, edited bool) *agentv1.WatchResponse {
	t.Helper()
	payload, err := structpb.NewStruct(map[string]any{"id": id, "text": text, "edited": edited})
	if err != nil {
		t.Fatal(err)
	}
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_ExtensionEvent{ExtensionEvent: &agentv1.ExtensionEvent{
		Extension: extension, Name: extension + ".message", Event: "message", Payload: payload}}}
}

// postedAt returns the extension message entry at shows, and fails the test when there is none.
func postedAt(t *testing.T, tr *Transcript, at int) Posted {
	t.Helper()
	entries := tr.Entries()
	if at >= len(entries) || entries[at].Posted == nil || entries[at].Message != nil {
		t.Fatalf("entry %d of %d is not an extension's message: %+v", at, len(entries), entries)
	}
	return *entries[at].Posted
}

// TestExtensionMessagesKeepTheirPlace applies the events an extension sends to show a message: a post appends it, an edit or a post
// again under its ID replaces it in its place, the same ID of another extension is another message, a message without an ID shows and
// cannot be edited, a post with no text and any other extension event show nothing, an edit of a message never seen shows at the end,
// a rewind keeps the messages, and a copy edits its own. A resumed stream brings the posts and edits made while it was down. A stream
// that starts the session over sends no extension events, so each message held goes back to its place as the snapshot rebuilds the
// entries around it, an edit that comes before its place lands on it, and one whose place is gone ends up last once the snapshot ended.
// A renewal drops them with the rest.
func TestExtensionMessagesKeepTheirPlace(t *testing.T) {
	var tr Transcript
	apply := func(events ...*agentv1.WatchResponse) Applied {
		var did Applied
		for _, event := range events {
			got := tr.Apply(event)
			did.Added += got.Added
			did.Changed = append(did.Changed, got.Changed...)
		}
		return did
	}
	notice := &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Notice{Notice: "A notice between the replies."}}
	apply(opening("e1", 0, false), closing(false), spoke(1, sessionsv1.Role_ROLE_USER, "first"))
	at := timestamppb.New(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC))
	first := shown(t, "demo", "message-a", "Build started.", false)
	first.GetExtensionEvent().At = at
	if did := apply(first); did.Added != 1 || len(did.Changed) != 0 {
		t.Errorf("a post changed %+v, want one entry added", did)
	}
	if got := postedAt(t, &tr, 1); got != (Posted{Extension: "demo", ID: "message-a", Text: "Build started.", At: at.AsTime()}) {
		t.Errorf("the post shows as %+v", got)
	}
	apply(notice, spoke(2, sessionsv1.Role_ROLE_ASSISTANT, "reply one"), shown(t, "demo", "message-b", "Tests queued.", false),
		spoke(3, sessionsv1.Role_ROLE_USER, "second"))
	if did := apply(shown(t, "demo", "message-a", "Build passed.", true)); did.Added != 0 || !slices.Equal(did.Changed, []int{1}) {
		t.Errorf("an edit changed %+v, want entry 1 replaced and nothing added", did)
	}
	if got := postedAt(t, &tr, 1); got.Text != "Build passed." || !got.Edited || tr.Entries()[1].Reply != 1 {
		t.Errorf("the edited message is %+v in reply %d, want the new text, edited, in reply 1", got, tr.Entries()[1].Reply)
	}
	if did := apply(shown(t, "other", "message-a", "Deploy queued.", false)); did.Added != 1 {
		t.Errorf("another extension's post under the same ID changed %+v, want it added", did)
	}
	if did := apply(shown(t, "demo", "message-a", "Build posted again.", false)); !slices.Equal(did.Changed, []int{1}) {
		t.Errorf("a post again under a held ID changed %+v, want entry 1 replaced", did)
	}
	if did := apply(shown(t, "demo", "", "No ID.", false)); did.Added != 1 || postedAt(t, &tr, 7).Text != "No ID." {
		t.Errorf("a message without an ID changed %+v, want it shown", did)
	}
	if did := apply(shown(t, "demo", "", "Another without an ID.", true)); did.Added != 1 {
		t.Errorf("an edit without an ID changed %+v, want it shown as another message", did)
	}
	saved, err := structpb.NewStruct(map[string]any{"id": "message-a", "text": "Not a message."})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []*agentv1.WatchResponse{shown(t, "demo", "message-c", " ", false), {Event: &agentv1.WatchResponse_ExtensionEvent{
		ExtensionEvent: &agentv1.ExtensionEvent{Extension: "demo", Name: "demo.saved", Event: "saved", Payload: saved}}}} {
		if did := apply(event); did.Added != 0 || len(did.Changed) != 0 {
			t.Errorf("%v changed %+v, want nothing shown", event.GetExtensionEvent().GetName(), did)
		}
	}
	if did := apply(shown(t, "demo", "message-z", "Edited before this window saw it.", true)); did.Added != 1 ||
		!postedAt(t, &tr, 9).Edited {
		t.Errorf("an edit of a message never seen changed %+v, want it shown at the end, edited", did)
	}
	// Entries: user 1, demo a, notice, reply 2, demo b, user 3, other a, no ID, no ID edited, demo z.
	if did := apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Rewind{Rewind: &agentv1.Rewind{Messages: 2}}}); did.Changed != nil {
		t.Errorf("a rewind reported changes %+v", did)
	}
	if entries := tr.Entries(); len(entries) != 9 || entries[5].Posted == nil || entries[5].Posted.Extension != "other" {
		t.Fatalf("after a rewind to 2 messages the entries are %+v, want the user's second message gone and every extension message kept",
			entries)
	}
	if did := apply(shown(t, "demo", "message-b", "Tests passed.", true)); !slices.Equal(did.Changed, []int{4}) {
		t.Errorf("an edit after the rewind changed %+v, want entry 4", did)
	}
	kept := tr.clone()
	apply(shown(t, "demo", "message-b", "After the copy.", true))
	if got := postedAt(t, kept, 4); got.Text != "Tests passed." {
		t.Errorf("the copy shows %q, want the text from before the copy", got.Text)
	}
	if did := kept.Apply(shown(t, "other", "message-a", "Edited in the copy.", true)); !slices.Equal(did.Changed, []int{5}) ||
		postedAt(t, &tr, 5).Text != "Deploy queued." {
		t.Errorf("an edit of the copy changed %+v of the copy and left %q in the original", did, postedAt(t, &tr, 5).Text)
	}

	// A resumed stream brings what the extensions did while it was down, in order.
	apply(opening("e1", 9, true), shown(t, "demo", "message-a", "Resumed edit.", true), shown(t, "demo", "message-d", "Missed post.", false),
		closing(false))
	if postedAt(t, &tr, 1).Text != "Resumed edit." || postedAt(t, &tr, 9).ID != "message-d" {
		t.Errorf("after the resume the entries are %+v, want the missed edit in place and the missed post last", tr.Entries())
	}
	apply(spoke(4, sessionsv1.Role_ROLE_USER, "third"), shown(t, "demo", "message-e", "After the third message.", false))
	wantLaid := []string{"message 1", "demo/message-a: Resumed edit.", "notice", "message 2", "demo/message-b: After the copy.",
		"other/message-a: Deploy queued.", "demo/: No ID.", "demo/: Another without an ID.",
		"demo/message-z: Edited before this window saw it.", "demo/message-d: Missed post.", "message 4",
		"demo/message-e: After the third message."}
	if got := laidOut(tr.Entries()); !slices.Equal(got, wantLaid) {
		t.Fatalf("before the start-over the entries are %q, want %q", got, wantLaid)
	}

	// A snapshot that starts the session over rebuilds the messages and notices, here without the third message, which went while the
	// stream was down, and each extension message goes back to its place.
	did := tr.Apply(opening("e2", 0, false))
	if !did.Reset || did.Added != 0 || len(tr.Entries()) != 0 {
		t.Errorf("the start-over changed %+v and holds %d entries, want a reset with nothing before the snapshot", did, len(tr.Entries()))
	}
	// An edit that comes before the message is back in its place lands on it there.
	apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Title{Title: "Build"}},
		shown(t, "demo", "message-a", "Edited during the snapshot.", true))
	if len(tr.Entries()) != 0 {
		t.Errorf("an edit of a kept message showed %+v before its place came back", tr.Entries())
	}
	if did := apply(spoke(1, sessionsv1.Role_ROLE_USER, "first")); did.Added != 2 || postedAt(t, &tr, 1).Text != "Edited during the snapshot." {
		t.Errorf("the first message of the snapshot added %d entries, %+v, want it and the demo message after it", did.Added, tr.Entries())
	}
	if did := apply(notice, spoke(2, sessionsv1.Role_ROLE_ASSISTANT, "reply one")); did.Added != 8 {
		t.Errorf("the notice and the reply added %d entries, want them and the 6 extension messages after the reply", did.Added)
	}
	if did := tr.Apply(closing(false)); did.Added != 1 || !did.Settled {
		t.Errorf("the end of the snapshot changed %+v, want the extension message whose place it did not send added last", did)
	}
	wantLaid = slices.Concat(wantLaid[:10], wantLaid[11:])
	wantLaid[1] = "demo/message-a: Edited during the snapshot."
	if got := laidOut(tr.Entries()); !slices.Equal(got, wantLaid) {
		t.Errorf("after the start-over the entries are %q, want %q", got, wantLaid)
	}
	if did := apply(shown(t, "demo", "message-b", "Placed again.", true)); !slices.Equal(did.Changed, []int{4}) {
		t.Errorf("an edit after the start-over changed %+v, want entry 4, where the message stands again", did)
	}
	if did := apply(shown(t, "demo", "message-e", "Last again.", true)); !slices.Equal(did.Changed, []int{10}) {
		t.Errorf("an edit of the message whose place went changed %+v, want entry 10, where it ended up", did)
	}
	tr.Apply(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Renewed{Renewed: "s2"}})
	if len(tr.Entries()) != 0 {
		t.Errorf("a renewal kept %+v", tr.Entries())
	}
}

// laidOut describes entries in order: "message <id>", "notice", or "<extension>/<id>: <text>" for a message an extension shows.
func laidOut(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		switch {
		case e.Posted != nil:
			out = append(out, e.Posted.Extension+"/"+e.Posted.ID+": "+e.Posted.Text)
		case e.Message != nil:
			out = append(out, fmt.Sprintf("message %d", e.Message.GetId()))
		default:
			out = append(out, "notice")
		}
	}
	return out
}

// ledgerEpoch is the epoch of the events of a ledger.
const ledgerEpoch = "ledger"

// ledger is an AgentService whose Watch keeps the agent's resume rules over a log the test writes: every event is numbered in one epoch,
// a stream that names a cursor the log still holds resumes (a resumed cursor at the newest number, the events after the cursor, the end
// of the snapshot), and any other opens with a snapshot of the messages and notices, which carries no extension event, at the newest
// number. Then each stream sends every event as it is written.
type ledger struct {
	agentv1connect.UnimplementedAgentServiceHandler
	mu  sync.Mutex
	log []*agentv1.WatchResponse
	// stored is what a snapshot sends, the messages and notices in order
	stored []*agentv1.WatchResponse
	// evicted is the highest number a stream can no longer resume from
	evicted uint64
	// resumes counts the streams that resumed, and starts those that opened with a snapshot
	resumes, starts int
	// wake is closed and replaced at every write
	wake chan struct{}
}

func (l *ledger) Mount(services *connect.Server) {
	agentv1connect.RegisterAgentServiceHandler(services, l)
}

// write numbers events and appends them to the log, the messages and notices also to what a snapshot sends.
func (l *ledger) write(events ...*agentv1.WatchResponse) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, event := range events {
		numbered := proto.CloneOf(event)
		numbered.Sequence = uint64(len(l.log)) + 1
		l.log = append(l.log, numbered)
		if event.GetMessage() != nil || event.GetNotice() != "" {
			l.stored = append(l.stored, event)
		}
	}
	close(l.wake)
	l.wake = make(chan struct{})
}

// latest returns the number of the newest event.
func (l *ledger) latest() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return uint64(len(l.log))
}

// forget makes every event written so far one no stream resumes after, as the agent does once its buffer let go of them.
func (l *ledger) forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.evicted = uint64(len(l.log))
}

// opened returns how many streams resumed and how many opened with a snapshot.
func (l *ledger) opened() (resumes, starts int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.resumes, l.starts
}

func (l *ledger) Watch(ctx context.Context, req *agentv1.WatchRequest, out agentv1connect.AgentServiceWatchServerStream) error {
	l.mu.Lock()
	latest := uint64(len(l.log))
	var pending []*agentv1.WatchResponse
	if after := req.GetAfterSequence(); req.GetEpoch() == ledgerEpoch && after > 0 && after >= l.evicted && after <= latest {
		l.resumes++
		pending = append([]*agentv1.WatchResponse{opening(ledgerEpoch, latest, true)}, l.log[after:]...)
	} else {
		l.starts++
		pending = append([]*agentv1.WatchResponse{opening(ledgerEpoch, latest, false)}, l.stored...)
	}
	pending = append(pending, closing(false))
	l.mu.Unlock()
	sent := latest
	var wake chan struct{}
	for {
		for _, event := range pending {
			if err := out.Send(event); err != nil {
				return err
			}
		}
		l.mu.Lock()
		pending, wake = slices.Clone(l.log[sent:]), l.wake
		l.mu.Unlock()
		sent += uint64(len(pending))
		if len(pending) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
	}
}

// TestExtensionMessagesAcrossBreaksEqualOnesWithout follows one session of a ledger through two clients while extensions post and edit
// messages: one client never breaks, the other breaks three times. Across a break the stream resumes from, the posts and edits made
// while it was down arrive and the transcript equals the one without the break. Across a break the stream cannot resume from, the
// snapshot sends no extension message, yet each one the transcript held goes back to its place, and the transcript still equals the one
// without the break, also after a later edit. A post made while a stream that cannot resume was down is never seen, and its later edit
// shows at the end.
func TestExtensionMessagesAcrossBreaksEqualOnesWithout(t *testing.T) {
	ctx := timed(t)
	l := &ledger{wake: make(chan struct{})}
	services := connect.NewServer()
	l.Mount(services)
	calmClient := scriptedClient(t, func(services *connect.Server) { l.Mount(services) })
	drops := newDropping(connect.NewClient(connectinprocess.New(services)))
	brokenClient := newClient(ClientOptions{}, "")
	brokenClient.sw.swap(newTarget(inProcess, connect.NewClient(drops), nil))
	t.Cleanup(func() { brokenClient.Close() })
	notice := func(text string) *agentv1.WatchResponse {
		return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Notice{Notice: text}}
	}
	l.write(spoke(1, sessionsv1.Role_ROLE_USER, "first"))
	calmEvents, brokenEvents := newInbox[SessionEvent](), newInbox[SessionEvent]()
	told := newFollowed()
	opts, release := pausing(told)
	calm := calmClient.FollowSession(ctx, "s1", SessionOptions{Events: calmEvents.put, Follow: promptly(newFollowed())})
	defer calm.Stop()
	broken := brokenClient.FollowSession(ctx, "s1", SessionOptions{Events: brokenEvents.put, Follow: opts})
	defer broken.Stop()
	calmEvents.fedBy(calm.Follower)
	brokenEvents.fedBy(broken.Follower)
	settled := func(e SessionEvent) bool { return e.Applied.Settled }
	calmEvents.await(t, "the end of the calm follower's snapshot", settled)
	brokenEvents.await(t, "the end of the broken follower's snapshot", settled)
	// caughtUp waits until each follower named took the newest event of the ledger.
	caughtUp := func(what string, inboxes ...*inbox[SessionEvent]) {
		t.Helper()
		latest := l.latest()
		for _, events := range inboxes {
			events.await(t, what, func(e SessionEvent) bool { return e.Event.GetSequence() == latest })
		}
	}
	same := func(when string) {
		t.Helper()
		if want, got := laidOut(calm.Transcript().Entries()), laidOut(broken.Transcript().Entries()); !slices.Equal(got, want) ||
			!sameEntries(calm.Transcript().Entries(), broken.Transcript().Entries()) {
			t.Errorf("%s the transcript holds %q, want the %q of the one without breaks, alike", when, got, want)
		}
	}
	l.write(shown(t, "demo", "message-a", "Build started.", false), spoke(2, sessionsv1.Role_ROLE_ASSISTANT, "reply one"),
		notice("A notice."), shown(t, "demo", "message-b", "Tests queued.", false))
	caughtUp("the posts before any break", calmEvents, brokenEvents)
	same("before any break")

	// A break the stream resumes from brings what the extensions did meanwhile.
	drops.cut()
	told.await(t, FollowBroke, 1)
	l.write(shown(t, "demo", "message-a", "Build passed.", true), shown(t, "demo", "message-c", "Deploy started.", false),
		spoke(3, sessionsv1.Role_ROLE_USER, "second"), shown(t, "demo", "message-b", "Tests passed.", true))
	release()
	told.await(t, FollowResumed, 1)
	caughtUp("the posts and edits made during the break", calmEvents, brokenEvents)
	same("after a break the stream resumed from")
	want := []string{"message 1", "demo/message-a: Build passed.", "message 2", "notice", "demo/message-b: Tests passed.",
		"demo/message-c: Deploy started.", "message 3"}
	if got := laidOut(broken.Transcript().Entries()); !slices.Equal(got, want) {
		t.Errorf("after the resumed break the transcript holds %q, want %q", got, want)
	}
	if resumes, _ := l.opened(); resumes != 1 {
		t.Errorf("the ledger resumed %d streams, want the one after the break", resumes)
	}

	// A break the stream cannot resume from starts the session over with a snapshot that sends no extension message.
	drops.cut()
	told.await(t, FollowBroke, 2)
	l.write(spoke(4, sessionsv1.Role_ROLE_ASSISTANT, "reply two"), notice("Another notice."))
	l.forget()
	release()
	told.await(t, FollowResumed, 2)
	startedOver := func(e SessionEvent) bool { return e.Applied.Reset }
	brokenEvents.await(t, "the cursor that starts the session over", startedOver)
	brokenEvents.await(t, "the end of the snapshot that started the session over", settled)
	calmEvents.await(t, "the reply and the notice written during the break", func(e SessionEvent) bool {
		return e.Event.GetSequence() == l.latest()
	})
	same("after a break the stream started over from")
	l.write(shown(t, "demo", "message-a", "Build shipped.", true))
	caughtUp("the edit after the start-over", calmEvents, brokenEvents)
	same("after an edit that followed the start-over")
	if _, starts := l.opened(); starts != 3 {
		t.Errorf("the ledger opened %d streams with a snapshot, want the two first ones and the one after the second break", starts)
	}

	// A post made while a stream that cannot resume was down never reaches it, and its later edit shows at the end.
	drops.cut()
	told.await(t, FollowBroke, 3)
	l.write(shown(t, "demo", "message-d", "Unseen post.", false), spoke(5, sessionsv1.Role_ROLE_USER, "third"))
	l.forget()
	release()
	told.await(t, FollowResumed, 3)
	brokenEvents.await(t, "the cursor that starts the session over again", startedOver)
	brokenEvents.await(t, "the end of the second snapshot that started the session over", settled)
	l.write(shown(t, "demo", "message-d", "Unseen post, edited.", true))
	caughtUp("the edit of the unseen post", calmEvents, brokenEvents)
	calmLaid, brokenLaid := laidOut(calm.Transcript().Entries()), laidOut(broken.Transcript().Entries())
	if n := len(calmLaid); n < 2 || calmLaid[n-2] != "demo/message-d: Unseen post, edited." || calmLaid[n-1] != "message 5" {
		t.Errorf("the calm transcript ends with %q, want the edited post in its place before the third user message", calmLaid)
	}
	if n := len(brokenLaid); n < 2 || brokenLaid[n-2] != "message 5" || brokenLaid[n-1] != "demo/message-d: Unseen post, edited." {
		t.Errorf("the broken transcript ends with %q, want the edit of the post it never saw after the third user message", brokenLaid)
	}
}

// transcriptAcrossABreak follows one session through two clients while the mock model streams a long reply: one client's stream is
// dropped in the middle of the reply and resumes from its cursor, which the server shows by resuming the stream, and the transcript it
// ends with equals the other client's, which never broke. A move to another connection then starts the session over with a snapshot
// that rebuilds the same transcript.
func transcriptAcrossABreak(t *testing.T, j *journey) {
	ctx := timed(t)
	dc, drops := droppingClient(t, j.srv, ClientOptions{})
	session, _ := opened(t, ctx, j.c, "")
	held := j.tour.hold(t, sayStory, "## Part 6")
	steadyEvents, brokenEvents := newInbox[SessionEvent](), newInbox[SessionEvent]()
	told := newFollowed()
	settled := func(e SessionEvent) bool { return e.Applied.Settled }
	// The window that shows a session first holds it, and only that window sends to it. The steady follower's window sends, so it
	// shows the session before the other window does.
	calm := j.c.FollowSession(ctx, session, SessionOptions{Events: steadyEvents.put, Follow: promptly(newFollowed())})
	steadyEvents.fedBy(calm.Follower)
	steadyEvents.await(t, "the end of the steady follower's snapshot", settled)
	broken := dc.FollowSession(ctx, session, SessionOptions{Events: brokenEvents.put, Follow: promptly(told)})
	brokenEvents.fedBy(broken.Follower)
	brokenEvents.await(t, "the end of the broken follower's snapshot", settled)
	say(t, ctx, j.c, session, sayStory)
	held.await(t)
	brokenEvents.await(t, "a piece of the reply", func(e SessionEvent) bool { return e.Event.GetDelta().GetText() != "" })
	drops.cut()
	told.await(t, FollowBroke, 1)
	if cursor := brokenEvents.await(t, "the cursor of the stream opened again", func(e SessionEvent) bool {
		return e.Event.GetCursor() != nil
	}); !cursor.Event.GetCursor().GetResumed() {
		t.Error("the stream opened again after the break did not resume from the follower's cursor")
	}
	held.letGo()
	idle := func(e SessionEvent) bool { return isBusy(e.Event) && !e.Event.GetBusy() }
	steadyEvents.await(t, "the end of the steady follower's reply", idle)
	brokenEvents.await(t, "the end of the broken follower's reply", idle)
	want, got := calm.Transcript(), broken.Transcript()
	if !sameEntries(sessionAt(want), sessionAt(got)) || got.Busy() || len(got.Entries()) < 2 {
		t.Errorf("the transcript across the break holds %d entries, want the %d of the one without it, alike: %s", len(got.Entries()),
			len(want.Entries()), unlike(sessionAt(want), sessionAt(got)))
	}
	if text, reasoning := got.Draft(); text != "" || reasoning != "" {
		t.Errorf("the transcript across the break kept the draft %q after the reply", text)
	}
	last := got.Entries()[len(got.Entries())-1].Message
	if last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || last.GetText() != exchanged(t, sayStory).reply {
		t.Errorf("the last entry after the break is %v, want the whole story", last)
	}
	if epoch, sequence, ok := broken.Cursor(); !ok || epoch == "" || sequence == 0 {
		t.Error("the follower holds no cursor of the live session")
	}
	if cursors := CursorsOf(broken); cursors.Watermarks[session] == 0 || cursors.Epochs[session] == "" {
		t.Errorf("the cursors for the hello are %+v, want the session's", cursors)
	}
	moveOn(t, dc, j.srv)
	told.await(t, FollowMoved, 1)
	brokenEvents.await(t, "the cursor of the stream on the new connection", func(e SessionEvent) bool {
		return e.Event.GetCursor() != nil && !e.Event.GetCursor().GetResumed()
	})
	brokenEvents.await(t, "the end of the snapshot on the new connection", settled)
	if steady, moved := sessionAt(calm.Transcript()), sessionAt(broken.Transcript()); !sameEntries(steady, moved) {
		t.Errorf("the transcript after the move holds %d entries, want the %d it held, alike: %s", len(moved), len(steady),
			unlike(steady, moved))
	}
	broken.Stop()
	if !errors.Is(broken.Err(), context.Canceled) {
		t.Errorf("a stopped follower ended with %v, want context.Canceled", broken.Err())
	}
	calm.Stop()
}

// conversationWatched follows a push-to-talk conversation from another window, on the voice tests' rig (a subtest of TestVoice): the
// watcher gets the ready event and the stage, a dropped stream resumes without handing the same ready event or stage twice and hands the
// stage a press moves the conversation to, and the conversation's end ends the follower with no error. A push-to-talk conversation opens
// the microphone only at a press, so the press is what has the microphone opened and let go.
func conversationWatched(t *testing.T, rig *voiceRig) {
	ctx := timed(t)
	mic, speaker, heard := newMicrophone(), newLoudspeaker(), newVoiceHeard()
	conv, err := rig.c.PushToTalk(ctx, rig.options(mic, speaker, heard))
	if err != nil {
		t.Fatalf("PushToTalk failed: %v", err)
	}
	defer conv.Close()
	watcher, drops := droppingClient(t, rig.srv, ClientOptions{})
	events := newInbox[*speechv1.DuplexEvent]()
	told := newFollowed()
	f := watcher.FollowConversation(ctx, conv.ID(), events.put, promptly(told))
	events.fedBy(f)
	events.await(t, "the conversation's ready event", func(e *speechv1.DuplexEvent) bool { return e.GetReady() != nil })
	events.await(t, "the conversation's stage", func(e *speechv1.DuplexEvent) bool { return e.GetState() != nil })
	drops.cut()
	told.await(t, FollowResumed, 1)
	must(t, "Press", conv.Press())
	heard.await(t, "listening after the press", atStage(speechv1.VoiceStage_VOICE_STAGE_LISTENING))
	events.await(t, "the listening stage after the break", atStage(speechv1.VoiceStage_VOICE_STAGE_LISTENING))
	mic.awaitOpen(t)
	stopped(t, conv, mic, heard)
	events.await(t, "the end of the conversation", func(e *speechv1.DuplexEvent) bool { return e.GetEnded() != nil })
	if err := f.Wait(); err != nil {
		t.Errorf("the follower of a conversation that ended ended with %v, want nil", err)
	}
	readies := 0
	for _, e := range events.all() {
		if e.GetReady() != nil {
			readies++
		}
	}
	if readies != 1 {
		t.Errorf("the watcher got the ready event %d times, want once across the break", readies)
	}
}

// isBusy reports whether event is a busy event.
func isBusy(event *agentv1.WatchResponse) bool {
	_, ok := event.GetEvent().(*agentv1.WatchResponse_Busy)
	return ok
}

// deletedSessionEndsItsFollower verifies that a follower of a session that is deleted ends with NotFound and opens nothing again.
func deletedSessionEndsItsFollower(t *testing.T, j *journey) {
	ctx := timed(t)
	c := clientOf(t, j.srv)
	session, _ := opened(t, ctx, c, "")
	events := newInbox[SessionEvent]()
	w := c.FollowSession(ctx, session, SessionOptions{Events: events.put, Follow: promptly(newFollowed())})
	events.fedBy(w.Follower)
	events.await(t, "the end of the snapshot", func(e SessionEvent) bool { return e.Applied.Settled })
	if _, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Delete(ctx, &sessionsv1.DeleteRequest{Id: session}); err != nil {
		t.Fatal(err)
	}
	if err := w.Wait(); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("the follower of a deleted session ended with %v, want NotFound", err)
	}
}

// sessionListsAndSignalsFollowed verifies the followers of the live sessions, the change signals and the stored sessions: each hands
// what its stream sends first, a change, and after a dropped stream the opening message again, which tells the program to fetch what it
// lists, while the live sessions come again only when they changed.
func sessionListsAndSignalsFollowed(t *testing.T, j *journey) {
	ctx := timed(t)
	c, drops := droppingClient(t, j.srv, ClientOptions{Label: Label{Name: "notes"}})
	live, changes, stored := newInbox[[]*agentv1.LiveSession](), newInbox[*agentv1.Change](), newInbox[*sessionsv1.WatchResponse]()
	toldLive, toldChanges, toldStored := newFollowed(), newFollowed(), newFollowed()
	live.fedBy(c.FollowOngoing(ctx, live.put, promptly(toldLive)).Follower)
	changes.fedBy(c.FollowChanges(ctx, &agentv1.ChangesRequest{Topics: []string{"languages"}}, changes.put, promptly(toldChanges)))
	stored.fedBy(c.FollowSessions(ctx, stored.put, promptly(toldStored)))
	live.await(t, "the live sessions as the follow starts", func([]*agentv1.LiveSession) bool { return true })
	opens := func(change *agentv1.Change) bool { return change.GetSequence() == 0 && change.GetTopic() == "" }
	changes.await(t, "the signal that opens the change stream", opens)
	refetch := func(changed *sessionsv1.WatchResponse) bool { return changed.GetOpened() }
	if first := stored.await(t, "the message that opens the session stream", refetch); len(first.GetIds()) > 0 {
		t.Errorf("the message that opens the session stream names %v, want no ID", first.GetIds())
	}
	if _, err := c.Carry(ctx, notebook()); err != nil {
		t.Fatal(err)
	}
	changes.await(t, "the languages signal", func(change *agentv1.Change) bool { return change.GetTopic() == "languages" })
	session, _ := opened(t, ctx, c, "")
	if changed := stored.await(t, "the new session", func(changed *sessionsv1.WatchResponse) bool {
		return slices.Contains(changed.GetIds(), session)
	}); changed.GetOpened() {
		t.Error("a change after the stream opened sets opened")
	}
	say(t, ctx, j.c, session, sayHello)
	live.await(t, "the session that runs", func(sessions []*agentv1.LiveSession) bool {
		return slices.ContainsFunc(sessions, func(s *agentv1.LiveSession) bool { return s.GetSessionId() == session })
	})
	drops.cut()
	for _, told := range []*followed{toldLive, toldChanges, toldStored} {
		told.await(t, FollowResumed, 1)
	}
	changes.await(t, "the signal that opens the change stream again", opens)
	stored.await(t, "the message that opens the session stream again", refetch)
	streams := 1 + toldStored.count(FollowResumed)
	if n := len(slices.DeleteFunc(stored.all(), func(changed *sessionsv1.WatchResponse) bool { return !changed.GetOpened() })); n != streams {
		t.Errorf("the session streams sent %d messages that set opened, want one for each of the %d streams", n, streams)
	}
	for i, list := range live.all() {
		if i > 0 && slices.EqualFunc(list, live.all()[i-1], func(a, b *agentv1.LiveSession) bool { return proto.Equal(a, b) }) {
			t.Error("the follower of the live sessions handed the same list twice in a row")
		}
	}
}

// desk answers the asks streams of the sudo, browser code and MCP connection services with a script: each open plays the next turn,
// the last one for every later open, and the requests they opened with are kept in order.
type desk struct {
	terminalv1connect.UnimplementedSudoServiceHandler
	browserv1connect.UnimplementedBrowserServiceHandler
	mcpv1connect.UnimplementedMcpServiceHandler
	mu        sync.Mutex
	sudo      []func(terminalv1connect.SudoServiceAsksServerStream) error
	codes     []func(browserv1connect.BrowserServiceCodesServerStream) error
	ops       []func(mcpv1connect.McpServiceWatchServerStream) error
	asked     []*terminalv1.SudoAsksRequest
	opened    map[string]int
	snapshots map[string]*mcpv1.Operation
}

func (d *desk) Mount(services *connect.Server) {
	terminalv1connect.RegisterSudoServiceHandler(services, d)
	browserv1connect.RegisterBrowserServiceHandler(services, d)
	mcpv1connect.RegisterMcpServiceHandler(services, d)
}

// turn returns the turn of the next open of the stream named what.
func deskTurn[S any](d *desk, what string, turns []S) S {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.opened == nil {
		d.opened = map[string]int{}
	}
	at := min(d.opened[what], len(turns)-1)
	d.opened[what]++
	return turns[at]
}

func (d *desk) Asks(_ context.Context, request *terminalv1.SudoAsksRequest, out terminalv1connect.SudoServiceAsksServerStream) error {
	d.mu.Lock()
	d.asked = append(d.asked, proto.CloneOf(request))
	d.mu.Unlock()
	return deskTurn(d, "sudo", d.sudo)(out)
}

func (d *desk) Codes(_ context.Context, _ *browserv1.CodesRequest, out browserv1connect.BrowserServiceCodesServerStream) error {
	return deskTurn(d, "codes", d.codes)(out)
}

func (d *desk) Watch(_ context.Context, _ *mcpv1.WatchRequest, out mcpv1connect.McpServiceWatchServerStream) error {
	return deskTurn(d, "ops", d.ops)(out)
}

func (d *desk) Snapshot(_ context.Context, request *mcpv1.SnapshotRequest) (*mcpv1.Operation, error) {
	if op := d.snapshots[request.GetId()]; op != nil {
		return op, nil
	}
	return nil, connect.NewError(connect.CodeNotFound, "No connection prompt has that ID.")
}

// lingering holds a stream open until the client ends it.
func lingering(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

// dropped is the error of a scripted stream that breaks.
var dropped = connect.NewError(connect.CodeUnavailable, "The server dropped the stream.")

// broadcaster answers ExtensionService.Events with the opening event and one broadcast, and breaks the first stream after them.
type broadcaster struct {
	extensionsv1connect.UnimplementedExtensionServiceHandler
	mu    sync.Mutex
	opens int
}

func (b *broadcaster) Mount(services *connect.Server) {
	extensionsv1connect.RegisterExtensionServiceHandler(services, b)
}

func (b *broadcaster) Events(ctx context.Context, _ *extensionsv1.EventsRequest,
	out extensionsv1connect.ExtensionServiceEventsServerStream) error {
	b.mu.Lock()
	b.opens++
	first := b.opens == 1
	b.mu.Unlock()
	out.Send(&extensionsv1.ExtensionEvent{})
	out.Send(&extensionsv1.ExtensionEvent{Name: "notes.saved", Extension: "notes", Event: "saved", Sequence: 1})
	if first {
		return dropped
	}
	return lingering(ctx)
}

// TestAScriptedServersEventsAndAsksAreFollowed follows, over a connection to one server on another computer that scripts them, the
// extension events and the asks a client answers, a subtest each.
func TestAScriptedServersEventsAndAsksAreFollowed(t *testing.T) {
	isolated(t)
	d := scriptedDesk(t)
	far := remoteServing(t, "secret-password-c01a", listing{names: []string{"default"}}, &broadcaster{}, d)
	t.Run("extension events", func(t *testing.T) { extensionEventsFollowed(t, far) })
	t.Run("asks", func(t *testing.T) { asksFollowed(t, far, d) })
}

// extensionEventsFollowed verifies that the follower of extension events hands the event that opens each stream, so after a break the
// program learns that broadcasts sent meanwhile are lost, and every broadcast after it.
func extensionEventsFollowed(t *testing.T, far *distant) {
	ctx := timed(t)
	c, err := Remote(ctx, far.link(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	events := newInbox[*extensionsv1.ExtensionEvent]()
	told := newFollowed()
	f := c.FollowExtensionEvents(ctx, &extensionsv1.EventsRequest{Names: []string{"notes."}}, events.put, promptly(told))
	defer f.Stop()
	events.fedBy(f)
	for round := range 2 {
		events.await(t, fmt.Sprintf("the event that opens stream %d", round+1), func(e *extensionsv1.ExtensionEvent) bool {
			return e.GetSequence() == 0
		})
		events.await(t, fmt.Sprintf("the broadcast of stream %d", round+1), func(e *extensionsv1.ExtensionEvent) bool {
			return e.GetName() == "notes.saved"
		})
	}
	told.await(t, FollowResumed, 1)
}

// scriptedDesk returns the desk that scripts the asks of asksFollowed. Its streams that stay open end when t ends.
func scriptedDesk(t *testing.T) *desk {
	ask := func(id string) *terminalv1.SudoAsksResponse {
		return &terminalv1.SudoAsksResponse{Event: &terminalv1.SudoAsksResponse_Ask{Ask: &terminalv1.SudoAsk{Id: id, Command: "ls " + id}}}
	}
	code := func(id string) *browserv1.CodeAsk { return &browserv1.CodeAsk{Id: id, Site: "example.org"} }
	op := func(id string, seq int32) *mcpv1.Operation { return &mcpv1.Operation{Id: id, Session: "s", Seq: seq} }
	return &desk{
		sudo: []func(terminalv1connect.SudoServiceAsksServerStream) error{
			func(out terminalv1connect.SudoServiceAsksServerStream) error {
				out.Send(ask("a"))
				out.Send(ask("b"))
				return dropped
			},
			func(out terminalv1connect.SudoServiceAsksServerStream) error {
				out.Send(&terminalv1.SudoAsksResponse{Event: &terminalv1.SudoAsksResponse_Settled{Settled: "b"}})
				out.Send(ask("a"))
				out.Send(ask("c"))
				return lingering(t.Context())
			},
		},
		codes: []func(browserv1connect.BrowserServiceCodesServerStream) error{
			func(out browserv1connect.BrowserServiceCodesServerStream) error {
				out.Send(code("x"))
				return dropped
			},
			func(out browserv1connect.BrowserServiceCodesServerStream) error {
				out.Send(code("y"))
				return lingering(t.Context())
			},
		},
		ops: []func(mcpv1connect.McpServiceWatchServerStream) error{
			func(out mcpv1connect.McpServiceWatchServerStream) error {
				out.Send(op("o1", 1))
				out.Send(op("o2", 1))
				out.Send(&mcpv1.Operation{Listed: true})
				out.Send(op("o1", 2))
				return dropped
			},
			func(out mcpv1connect.McpServiceWatchServerStream) error {
				out.Send(op("o1", 2))
				out.Send(&mcpv1.Operation{Listed: true})
				out.Send(op("o3", 1))
				return lingering(t.Context())
			},
		},
		snapshots: map[string]*mcpv1.Operation{"o2": {Id: "o2", Session: "s", Seq: 4, Settled: "deadline"}},
	}
}

// asksFollowed verifies the followers of sudo prompts, one-time code requests and MCP connection prompts over a connection to the server
// d scripts: a sudo follower resumes with the prompts it shows and drops what the server settled, a code follower ends the requests that
// moved away with its stream, and a prompt follower drops a frame it holds and ends a prompt the stream did not send again before its
// listed frame, with that prompt's last frame.
func asksFollowed(t *testing.T, far *distant, d *desk) {
	ctx := timed(t)
	c, err := Remote(ctx, far.link(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	sudo := newInbox[*terminalv1.SudoAsksResponse]()
	prompts := c.FollowSudo(ctx, nil, sudo.put, promptly(newFollowed()))
	sudo.fedBy(prompts.Follower)
	sudo.await(t, "the new prompt after the break", func(e *terminalv1.SudoAsksResponse) bool { return e.GetAsk().GetId() == "c" })
	d.mu.Lock()
	asked := slices.Clone(d.asked)
	d.mu.Unlock()
	if len(asked) < 2 || !slices.Equal(asked[1].GetShown(), []string{"a", "b"}) {
		t.Errorf("the sudo stream opened again with %v, want the prompts it showed, a and b", asked)
	}
	var handed []string
	for _, e := range sudo.all() {
		handed = append(handed, e.GetAsk().GetId()+e.GetSettled())
	}
	if !slices.Equal(handed, []string{"a", "b", "b", "c"}) {
		t.Errorf("the sudo follower handed %v, want a, b, b settled and c, and a once", handed)
	}
	if pending := prompts.Pending(); len(pending) != 2 || pending[0].GetId() != "a" || pending[1].GetId() != "c" {
		t.Errorf("the pending prompts are %v, want a and c", pending)
	}

	codes := newInbox[*browserv1.CodeAsk]()
	asks := c.FollowCodes(ctx, &browserv1.CodesRequest{Session: "s"}, codes.put, promptly(newFollowed()))
	codes.fedBy(asks.Follower)
	codes.await(t, "the first request", func(a *browserv1.CodeAsk) bool { return a.GetId() == "x" && !a.GetEnded() })
	codes.await(t, "the first request ended with its stream", func(a *browserv1.CodeAsk) bool { return a.GetId() == "x" && a.GetEnded() })
	codes.await(t, "the request after the break", func(a *browserv1.CodeAsk) bool { return a.GetId() == "y" })
	if pending := asks.Pending(); len(pending) != 1 || pending[0].GetId() != "y" {
		t.Errorf("the pending code requests are %v, want y alone", pending)
	}

	type frame struct {
		op    *mcpv1.Operation
		ended bool
	}
	frames := newInbox[frame]()
	ops := c.FollowConnections(ctx, &mcpv1.WatchRequest{Session: "s"}, func(op *mcpv1.Operation, ended bool) {
		frames.put(frame{op, ended})
	}, promptly(newFollowed()))
	frames.fedBy(ops.Follower)
	frames.await(t, "the new prompt after the break", func(f frame) bool { return f.op.GetId() == "o3" })
	var seen []string
	for _, f := range frames.all() {
		seen = append(seen, fmt.Sprintf("%s/%d/%t/%s", f.op.GetId(), f.op.GetSeq(), f.ended, f.op.GetSettled()))
	}
	if want := []string{"o1/1/false/", "o2/1/false/", "o1/2/false/", "o2/4/true/deadline", "o3/1/false/"}; !slices.Equal(seen, want) {
		t.Errorf("the prompt follower handed %v, want %v", seen, want)
	}
	if open := ops.Open(); len(open) != 2 || open[0].GetId() != "o1" || open[1].GetId() != "o3" {
		t.Errorf("the open prompts are %v, want o1 and o3", open)
	}
}
