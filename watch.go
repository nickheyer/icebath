package icebath

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// Entry is one item of a Transcript: a message of the session, a notice the session told between its messages, or a message an extension
// shows in the session.
type Entry struct {
	// Message is the message, nil for a notice. A tool result carries its typed result in Message.Result
	Message *sessionsv1.Message
	// Notice is the words of a notice, empty for a message
	Notice string
	// Noted is the typed notice a notice entry came from as it happened, nil for a notice an opening snapshot sent as words, which keeps no
	// kind
	Noted *agentv1.Notice
	// Stopped is set on the notice of a reply that was stopped before it finished
	Stopped *agentv1.TurnStopped
	// Posted is the message an extension shows in the session, nil on every other entry. An edit replaces it in its place
	Posted *Posted
	// Turn is the end of the turn a user message started, once that turn ended while the transcript was followed
	Turn *agentv1.TurnBoundary
	// Reply numbers the replies: 1 from the first user message on, 2 from the second, and 0 before any user message
	Reply int
	// Results holds, for each tool call of the message, the index of the entry that holds its result, -1 while it has none
	Results []int
	// Answered is set on a tool result paired with a call of an earlier entry
	Answered bool
}

// Posted is a message an extension shows in a session no chat app is linked to: the AgentService.Watch event "<extension>.message"
// (WatchResponse.extension_event), with the id, text and edited fields of its payload. The extension may edit the message later, and the
// edit replaces it in its place. A Transcript keeps it by extension and ID.
type Posted struct {
	// Extension is the extension that shows the message
	Extension string
	// ID is the message's ID, which its edits carry. A message without one cannot be edited
	ID string
	// Text is the message's text as its latest post or edit gave it
	Text string
	// Edited is set when the latest event was an edit of the text the extension posted first
	Edited bool
	// At is when the extension posted or last edited it, zero when the event did not say
	At time.Time
}

// postKey names a message an extension shows: the extension and the message's ID.
type postKey struct {
	extension, id string
}

// keptPost is a message an extension showed that a start-over took out of the entries, with the place it held: after the stored message
// after (0 before any) and skip entries other than extension messages after it.
type keptPost struct {
	posted *Posted
	after  int64
	skip   int
}

// Applied is what one event of AgentService.Watch changed in a Transcript.
type Applied struct {
	// Reset is set when the transcript started over: the stream could not continue from where the last one stopped, so the messages,
	// notices, prompts, queue, draft, task list and fan-out were dropped and the session's opening snapshot follows. A renewal resets the
	// whole transcript. The messages extensions showed are kept, since no snapshot sends them again: each goes back to its place as the
	// snapshot rebuilds the entries around it, and to the end once the snapshot ended when its place is gone
	Reset bool
	// Added counts the entries the event appended at the end
	Added int
	// Changed lists the entries the event replaced or completed: a message edited or retracted, a tool call whose result arrived, a user
	// message whose turn ended, a message an extension edited
	Changed []int
	// Cut counts the entries a rewind dropped from the end
	Cut int
	// Taken is the text of the first user message a rewind dropped, which a program may give back to the person to edit and send again
	Taken string
	// Settled is set when the opening snapshot ended: whatever it did not send is empty from here on
	Settled bool
	// Session is the session the transcript follows from here on, after a compaction continued the session or /new renewed it
	Session string
	// Renewed is set when /new replaced the session with Session, a new conversation the transcript shows from its start
	Renewed bool
}

// callAt is one tool call of a transcript: the entry that holds it and its place among the entry's calls.
type callAt struct {
	entry, call int
}

// toolInReply keys the newest successful call of a tool in one reply.
type toolInReply struct {
	reply int
	tool  string
}

// Transcript is a session as a client shows it, built from the events of AgentService.Watch by the rules of the agent protocol: the
// messages, the notices and the messages extensions show, in order, each reply numbered and each tool call paired with its result, the
// reply's draft, the prompts waiting for an answer, the queue, the task list, the fan-out of subagents and the session's state. Apply
// builds it from the events in the order a stream sends them, and the zero Transcript is empty and ready for it. The protos and the
// Posted values it hands out are shared and must not be changed. A Transcript is not safe for use by several goroutines:
// SessionFollower.Transcript hands each caller a copy of its own.
type Transcript struct {
	entries []Entry
	// text and reasoning are the draft of the reply that runs
	text, reasoning []byte
	approvals       []*agentv1.Approval
	questions       *agentv1.Questions
	state           *agentv1.State
	title           string
	busy            bool
	// live says the stream follows the session's run, settled that an opening snapshot ended since the last reset
	live, settled bool
	// turn is the turn that runs, as turn_started named it
	turn string
	// latency and rate are the last finished reply's seconds per call and tokens per second, kept across idle states
	latency, rate float64
	progress      map[string]*agentv1.Progress
	activity      string
	queue         *agentv1.Queue
	todos         *agentv1.Todos
	attached      *agentv1.AttachedResponse
	exhausted     *agentv1.AccountExhausted
	failure       *agentv1.Failure
	signIn        *agentv1.SignIn
	control       *agentv1.SessionControl
	mixture       *agentv1.Mixture
	risks         map[string]*agentv1.ToolRisk
	subagents     []*agentv1.Subagent
	sides         []*agentv1.SideResult
	// waiting maps a tool call ID to the calls still waiting for their result, oldest first
	waiting map[string][]callAt
	// newest maps a tool in a reply to its newest successful call
	newest map[toolInReply]callAt
	// ids maps a stored message ID to the entries that hold it
	ids map[int64][]int
	// posts maps each message an extension shows that has an ID to its entry
	posts map[postKey]int
	// kept holds the messages extensions showed that the last start-over took out of the entries, in order, until each is back in its
	// place
	kept []keptPost
	// replyFrom is the entry of the user message the last reply started from
	replyFrom int
	// snapshot is set from a cursor that starts the session over until its snapshot ends, and the sent flags say what the snapshot sent
	snapshot                              bool
	sentActivity, sentAttached, sentLimit bool
}

// Apply applies one event of AgentService.Watch, or of AgentService.Run's watched events, and returns what it changed.
func (t *Transcript) Apply(event *agentv1.WatchResponse) Applied {
	var did Applied
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Cursor:
		if !e.Cursor.GetResumed() {
			t.startOver()
			did.Reset = true
		}
	case *agentv1.WatchResponse_SnapshotEnd:
		t.settle(e.SnapshotEnd, &did)
		did.Settled = true
	case *agentv1.WatchResponse_Message:
		t.text, t.reasoning = nil, nil
		delete(t.progress, e.Message.GetToolCallId())
		if t.snapshot {
			// The extension messages kept after the message before come before this one, also when fewer notices came between.
			after, skip := t.tail()
			t.putBack(func(k keptPost) bool { return k.after == after && k.skip > skip }, &did)
		}
		t.add(Entry{Message: e.Message}, &did)
	case *agentv1.WatchResponse_Notice:
		t.add(Entry{Notice: e.Notice}, &did)
	case *agentv1.WatchResponse_Noted:
		t.add(Entry{Notice: e.Noted.GetText(), Noted: e.Noted}, &did)
	case *agentv1.WatchResponse_Stopped:
		t.add(Entry{Notice: e.Stopped.GetNotice(), Stopped: e.Stopped}, &did)
	case *agentv1.WatchResponse_Delta:
		if e.Delta.GetRestart() {
			t.text, t.reasoning = nil, nil
		}
		t.text = append(t.text, e.Delta.GetText()...)
		t.reasoning = append(t.reasoning, e.Delta.GetReasoning()...)
	case *agentv1.WatchResponse_Progress:
		if t.progress == nil {
			t.progress = map[string]*agentv1.Progress{}
		}
		t.progress[e.Progress.GetToolCallId()] = e.Progress
	case *agentv1.WatchResponse_Questions:
		t.questions = e.Questions
		if e.Questions.GetId() == "" {
			t.questions = nil
		}
	case *agentv1.WatchResponse_Approvals:
		t.approvals = e.Approvals.GetPending()
	case *agentv1.WatchResponse_Withdrawn:
		switch e.Withdrawn.GetKind() {
		case "questions":
			if t.questions.GetId() == e.Withdrawn.GetId() {
				t.questions = nil
			}
		default:
			withdrawn := e.Withdrawn.GetId()
			t.approvals = slices.DeleteFunc(slices.Clone(t.approvals), func(a *agentv1.Approval) bool { return a.GetId() == withdrawn })
		}
	case *agentv1.WatchResponse_State:
		t.state = steady(t.state, e.State)
		if !t.busy {
			t.latency = cmp.Or(t.state.GetLatency(), t.latency)
			t.rate = cmp.Or(t.state.GetTokensPerSecond(), t.rate)
		}
	case *agentv1.WatchResponse_Title:
		t.title = e.Title
	case *agentv1.WatchResponse_TurnStarted:
		t.turn = e.TurnStarted.GetTurnId()
	case *agentv1.WatchResponse_Turn:
		// A summary or the next turn's setup that runs after it is stopped without naming a turn.
		if e.Turn.GetTurnId() == t.turn {
			t.turn = ""
		}
		if at := t.turnOf(e.Turn.GetUserRow()); at >= 0 {
			t.entries[at].Turn = e.Turn
			did.Changed = append(did.Changed, at)
		}
	case *agentv1.WatchResponse_Busy:
		if e.Busy && !t.busy {
			// A new reply leaves the failure, the sign-in and the account limit of the one before behind.
			t.failure, t.signIn, t.exhausted = nil, nil, nil
		}
		t.working(e.Busy)
	case *agentv1.WatchResponse_Activity:
		t.activity, t.sentActivity = e.Activity, true
	case *agentv1.WatchResponse_Queue:
		t.queue = e.Queue
	case *agentv1.WatchResponse_Changed:
		for _, at := range t.ids[e.Changed.GetId()] {
			t.entries[at].Message = e.Changed
			did.Changed = append(did.Changed, at)
		}
	case *agentv1.WatchResponse_Rewind:
		did.Cut, did.Taken = t.rewind(int(e.Rewind.GetMessages()))
	case *agentv1.WatchResponse_Continued:
		did.Session = e.Continued
	case *agentv1.WatchResponse_Renewed:
		*t = Transcript{}
		did.Reset, did.Session, did.Renewed = true, e.Renewed, true
	case *agentv1.WatchResponse_Subagent:
		t.subagents = fannedOut(t.subagents, e.Subagent)
	case *agentv1.WatchResponse_Exhausted:
		t.exhausted, t.sentLimit = e.Exhausted, true
	case *agentv1.WatchResponse_SignIn:
		t.signIn = e.SignIn
	case *agentv1.WatchResponse_Failure:
		t.failure = e.Failure
	case *agentv1.WatchResponse_Control:
		t.control = e.Control
	case *agentv1.WatchResponse_Attached:
		t.attached, t.sentAttached = e.Attached, true
	case *agentv1.WatchResponse_ToolRisk:
		if t.risks == nil {
			t.risks = map[string]*agentv1.ToolRisk{}
		}
		t.risks[e.ToolRisk.GetToolCallId()] = e.ToolRisk
	case *agentv1.WatchResponse_Mixture:
		t.mixture = e.Mixture
	case *agentv1.WatchResponse_Todos:
		// The task list with the highest revision is the newest.
		if t.todos == nil || e.Todos.GetRevision() >= t.todos.GetRevision() {
			t.todos = e.Todos
		}
	case *agentv1.WatchResponse_Side:
		t.sides = slices.DeleteFunc(slices.Clone(t.sides), func(s *agentv1.SideResult) bool { return s.GetTaskId() == e.Side.GetTaskId() })
		t.sides = append(t.sides, e.Side)
	case *agentv1.WatchResponse_ExtensionEvent:
		if posted, ok := postedOf(e.ExtensionEvent); ok {
			t.post(posted, &did)
		}
	}
	if t.snapshot && len(t.kept) > 0 {
		// The extension messages kept from before the start-over whose place the snapshot reached go back there.
		after, skip := t.tail()
		t.putBack(func(k keptPost) bool { return k.after == after && k.skip == skip }, &did)
	}
	return did
}

// startOver drops what an opening snapshot sends again, and keeps the busy state, the activity, the progress and the state until the
// snapshot ends. The messages extensions showed are kept with their places, since no snapshot sends them.
func (t *Transcript) startOver() {
	t.kept = append(t.placed(), t.kept...)
	t.entries, t.approvals, t.questions, t.queue, t.todos, t.subagents, t.risks, t.mixture = nil, nil, nil, nil, nil, nil, nil, nil
	t.text, t.reasoning = nil, nil
	t.waiting, t.newest, t.ids, t.posts, t.replyFrom = nil, nil, nil, nil, 0
	t.settled, t.snapshot = false, true
	t.sentActivity, t.sentAttached, t.sentLimit = false, false, false
}

// settle ends an opening snapshot: the session is busy as the snapshot says, and after a snapshot that started the session over,
// whatever it did not send is empty, and the extension messages whose place it did not send go to the end.
func (t *Transcript) settle(end *agentv1.SnapshotEnd, did *Applied) {
	t.live, t.settled = end.GetLive(), true
	t.working(end.GetBusy())
	if t.snapshot {
		if !t.sentActivity {
			t.activity = ""
		}
		if !t.sentAttached {
			t.attached = nil
		}
		if !t.sentLimit {
			t.exhausted = nil
		}
	}
	t.snapshot = false
	t.putBack(func(keptPost) bool { return true }, did)
}

// placed returns the messages extensions show among the entries, in order, each with its place.
func (t *Transcript) placed() []keptPost {
	var kept []keptPost
	var after int64
	skip := 0
	for _, e := range t.entries {
		switch {
		case e.Posted != nil:
			kept = append(kept, keptPost{posted: e.Posted, after: after, skip: skip})
		case e.Message.GetId() != 0:
			after, skip = e.Message.GetId(), 0
		default:
			skip++
		}
	}
	return kept
}

// tail returns the place of the next entry: after the stored message after (0 before any) and skip entries other than extension
// messages after it.
func (t *Transcript) tail() (after int64, skip int) {
	for i := len(t.entries) - 1; i >= 0; i-- {
		switch e := t.entries[i]; {
		case e.Posted != nil:
		case e.Message.GetId() != 0:
			return e.Message.GetId(), skip
		default:
			skip++
		}
	}
	return 0, skip
}

// putBack appends the kept extension messages that back accepts, in order, and keeps the others.
func (t *Transcript) putBack(back func(keptPost) bool, did *Applied) {
	var still []keptPost
	for _, k := range t.kept {
		if back(k) {
			t.show(k.posted, did)
		} else {
			still = append(still, k)
		}
	}
	t.kept = still
}

// post applies a message an extension posted or edited: it replaces the message held under the same extension and ID in its place, also
// one a start-over keeps until its place comes back, and otherwise appends it, as for an edit of a message the transcript never saw.
func (t *Transcript) post(posted *Posted, did *Applied) {
	if posted.ID != "" {
		key := postKey{extension: posted.Extension, id: posted.ID}
		if at, ok := t.posts[key]; ok {
			t.entries[at].Posted = posted
			did.Changed = append(did.Changed, at)
			return
		}
		if at := slices.IndexFunc(t.kept, func(k keptPost) bool {
			return postKey{extension: k.posted.Extension, id: k.posted.ID} == key
		}); at >= 0 {
			t.kept = slices.Clone(t.kept)
			t.kept[at].posted = posted
			return
		}
	}
	t.show(posted, did)
}

// show appends a message an extension shows, and indexes it when it has an ID.
func (t *Transcript) show(posted *Posted, did *Applied) {
	if posted.ID != "" {
		if t.posts == nil {
			t.posts = map[postKey]int{}
		}
		t.posts[postKey{extension: posted.Extension, id: posted.ID}] = len(t.entries)
	}
	t.add(Entry{Posted: posted}, did)
}

// postedOf reads the event an extension sends to show a message ("<extension>.message"): the extension, which the name names when the
// event leaves it out, and the id, text and edited fields of the payload. It reports false for every other event, and for a post with no
// text, which shows nothing. An edit to no text replaces the message all the same.
func postedOf(event *agentv1.ExtensionEvent) (*Posted, bool) {
	name := strings.TrimSpace(event.GetName())
	if event.GetEvent() != "message" && !strings.HasSuffix(name, ".message") {
		return nil, false
	}
	fields := event.GetPayload().GetFields()
	posted := &Posted{Extension: cmp.Or(strings.TrimSpace(event.GetExtension()), strings.TrimSuffix(name, ".message")),
		ID: strings.TrimSpace(fields["id"].GetStringValue()), Text: fields["text"].GetStringValue(), Edited: fields["edited"].GetBoolValue()}
	if at, ok := knownTime(event.GetAt()); ok {
		posted.At = at
	}
	if strings.TrimSpace(posted.Text) == "" && !posted.Edited {
		return nil, false
	}
	return posted, true
}

// working sets whether a reply runs. A reply that ended leaves no draft, progress, activity, mixture step or turn.
func (t *Transcript) working(busy bool) {
	t.busy = busy
	if !busy {
		t.text, t.reasoning = nil, nil
		t.progress, t.activity, t.mixture, t.turn = nil, "", nil, ""
	}
}

// add appends e, numbers its reply and pairs a tool result with the oldest call of its ID still waiting for one.
func (t *Transcript) add(e Entry, did *Applied) {
	at := len(t.entries)
	if at > 0 {
		e.Reply = t.entries[at-1].Reply
	}
	if e.Message.GetRole() == sessionsv1.Role_ROLE_USER {
		e.Reply++
		t.replyFrom = at
	}
	if calls := e.Message.GetToolCalls(); len(calls) > 0 {
		if t.waiting == nil {
			t.waiting = map[string][]callAt{}
		}
		e.Results = make([]int, len(calls))
		for k, call := range calls {
			e.Results[k] = -1
			t.waiting[call.GetId()] = append(t.waiting[call.GetId()], callAt{entry: at, call: k})
		}
	}
	if id := e.Message.GetId(); id != 0 {
		if t.ids == nil {
			t.ids = map[int64][]int{}
		}
		t.ids[id] = append(t.ids[id], at)
	}
	var answered *callAt
	if e.Message.GetRole() == sessionsv1.Role_ROLE_TOOL {
		id := e.Message.GetToolCallId()
		if calls := t.waiting[id]; len(calls) > 0 {
			first := calls[0]
			if len(calls) == 1 {
				delete(t.waiting, id)
			} else {
				t.waiting[id] = calls[1:]
			}
			t.entries[first.entry].Results[first.call] = at
			e.Answered = true
			answered = &first
		}
	}
	t.entries = append(t.entries, e)
	did.Added++
	if answered != nil {
		did.Changed = append(did.Changed, answered.entry)
		if !e.Message.GetFailed() {
			t.lead(*answered)
		}
	}
}

// lead records at as the newest successful call of its tool in its reply.
func (t *Transcript) lead(at callAt) {
	e := t.entries[at.entry]
	key := toolInReply{reply: e.Reply, tool: toolOf(e.Message.GetToolCalls()[at.call])}
	if was, ok := t.newest[key]; ok && (was.entry > at.entry || was.entry == at.entry && was.call > at.call) {
		return
	}
	if t.newest == nil {
		t.newest = map[toolInReply]callAt{}
	}
	t.newest[key] = at
}

// toolOf returns the name of the tool a call ran: the name its first label gives, which a bridged call carries, else its own.
func toolOf(call *sessionsv1.ToolCall) string {
	for _, label := range call.GetLabels() {
		if name := label.GetName(); name != "" {
			return name
		}
	}
	return call.GetName()
}

// turnOf returns the entry of the user message with the stored row row, or of the last user message when row is 0, -1 when there is none.
func (t *Transcript) turnOf(row int64) int {
	if row != 0 {
		for _, at := range t.ids[row] {
			if t.entries[at].Message.GetRole() == sessionsv1.Role_ROLE_USER {
				return at
			}
		}
		return -1
	}
	if t.replyFrom < len(t.entries) && t.entries[t.replyFrom].Message.GetRole() == sessionsv1.Role_ROLE_USER {
		return t.replyFrom
	}
	return -1
}

// rewind keeps the notices, the messages extensions show and the first kept messages, and returns how many entries it dropped and the
// text of the first user message among them.
func (t *Transcript) rewind(kept int) (int, string) {
	var taken string
	entries := t.entries[:0:0]
	for _, e := range t.entries {
		switch {
		case e.Message == nil:
			entries = append(entries, e)
		case kept > 0:
			kept--
			entries = append(entries, e)
		case taken == "" && e.Message.GetRole() == sessionsv1.Role_ROLE_USER:
			taken = e.Message.GetText()
		}
	}
	cut := len(t.entries) - len(entries)
	t.reindex(entries)
	return cut, taken
}

// reindex rebuilds the reply numbers, the pairs of calls and results, the message index and the index of the messages extensions show
// over entries.
func (t *Transcript) reindex(entries []Entry) {
	t.entries, t.waiting, t.newest, t.ids, t.posts, t.replyFrom = make([]Entry, 0, len(entries)), nil, nil, nil, nil, 0
	var ignored Applied
	for _, e := range entries {
		if e.Posted != nil {
			t.show(e.Posted, &ignored)
			continue
		}
		t.add(Entry{Message: e.Message, Notice: e.Notice, Noted: e.Noted, Stopped: e.Stopped, Turn: e.Turn}, &ignored)
	}
}

// Entries returns the messages, the notices and the messages extensions show, in order.
func (t *Transcript) Entries() []Entry {
	entries := slices.Clone(t.entries)
	for i := range entries {
		entries[i].Results = slices.Clone(entries[i].Results)
	}
	return entries
}

// Draft returns the text and the reasoning the running reply streamed so far, empty once its message arrived.
func (t *Transcript) Draft() (text, reasoning string) {
	return string(t.text), string(t.reasoning)
}

// Latest reports whether call, the call-th tool call of the entry at index entry, is the newest call of its tool in its reply that
// succeeded. A client that shows only the newest result of a tool whose label says latest_only hides the others.
func (t *Transcript) Latest(entry, call int) bool {
	if entry < 0 || entry >= len(t.entries) {
		return false
	}
	calls := t.entries[entry].Message.GetToolCalls()
	if call < 0 || call >= len(calls) {
		return false
	}
	newest, ok := t.newest[toolInReply{reply: t.entries[entry].Reply, tool: toolOf(calls[call])}]
	return ok && newest == callAt{entry: entry, call: call}
}

// Progress returns the newest progress of each tool call that runs, by tool call ID.
func (t *Transcript) Progress() map[string]*agentv1.Progress {
	return maps.Clone(t.progress)
}

// Approvals returns the approval prompts waiting for an answer, oldest first.
func (t *Transcript) Approvals() []*agentv1.Approval {
	return slices.Clone(t.approvals)
}

// Questions returns the batch of questions waiting for answers, nil when none waits.
func (t *Transcript) Questions() *agentv1.Questions {
	return t.questions
}

// Queue returns the messages waiting to be read, nil when none waits.
func (t *Transcript) Queue() *agentv1.Queue {
	return t.queue
}

// State returns the session's state, each new one merged with what the one before knew and the new one left out.
func (t *Transcript) State() *agentv1.State {
	return t.state
}

// Title returns the session's title.
func (t *Transcript) Title() string {
	return t.title
}

// Busy reports whether a reply runs.
func (t *Transcript) Busy() bool {
	return t.busy
}

// Live reports whether the stream follows the session's run in the server, whose events carry sequence numbers, rather than the session
// as it is stored.
func (t *Transcript) Live() bool {
	return t.live
}

// Settled reports whether the opening snapshot ended since the transcript last started over.
func (t *Transcript) Settled() bool {
	return t.settled
}

// Activity returns what the session does beside a reply, such as summarizing older messages, empty when nothing.
func (t *Transcript) Activity() string {
	return t.activity
}

// Turn returns the ID of the turn that runs, empty when none runs or the turn did not name itself, which Stop takes to stop only it.
func (t *Transcript) Turn() string {
	return t.turn
}

// Pace returns the last finished reply's seconds per model call and output tokens per second, 0 until known.
func (t *Transcript) Pace() (latency, rate float64) {
	return t.latency, t.rate
}

// Todos returns the session's task list as the agent last wrote it, nil when it has none.
func (t *Transcript) Todos() *agentv1.Todos {
	return t.todos
}

// Attached returns the attachments staged for the session's next message, nil when none is staged.
func (t *Transcript) Attached() *agentv1.AttachedResponse {
	return t.attached
}

// Exhausted returns the account limit that holds the reply, nil when none does.
func (t *Transcript) Exhausted() *agentv1.AccountExhausted {
	return t.exhausted
}

// Failure returns the failure of the last reply, nil when it did not fail or a new reply started.
func (t *Transcript) Failure() *agentv1.Failure {
	return t.failure
}

// SignIn returns the sign-in the last reply failed for, nil when it did not or a new reply started.
func (t *Transcript) SignIn() *agentv1.SignIn {
	return t.signIn
}

// Control returns the session's goal and automations, nil until the server sent them.
func (t *Transcript) Control() *agentv1.SessionControl {
	return t.control
}

// Mixture returns the step of the mixture of agents that runs, nil when none runs.
func (t *Transcript) Mixture() *agentv1.Mixture {
	return t.mixture
}

// Risk returns the finding on the output of the tool call with ID id, nil when it has none.
func (t *Transcript) Risk(id string) *agentv1.ToolRisk {
	return t.risks[id]
}

// Subagents returns the fan-out of subagents of the session's reply, each the merge of every event it sent, shallowest first.
func (t *Transcript) Subagents() []*agentv1.Subagent {
	return slices.Clone(t.subagents)
}

// Sides returns the answers of side questions and the results of background tasks, one per task, oldest first.
func (t *Transcript) Sides() []*agentv1.SideResult {
	return slices.Clone(t.sides)
}

// clone returns a copy of t that shares nothing a later Apply changes.
func (t *Transcript) clone() *Transcript {
	c := &Transcript{entries: t.Entries(), text: slices.Clone(t.text), reasoning: slices.Clone(t.reasoning),
		approvals: slices.Clone(t.approvals), questions: t.questions, state: t.state, title: t.title,
		busy: t.busy, live: t.live, settled: t.settled, turn: t.turn, latency: t.latency, rate: t.rate, progress: maps.Clone(t.progress),
		activity: t.activity, queue: t.queue, todos: t.todos, attached: t.attached, exhausted: t.exhausted, failure: t.failure,
		signIn: t.signIn, control: t.control, mixture: t.mixture, risks: maps.Clone(t.risks), subagents: slices.Clone(t.subagents),
		sides: slices.Clone(t.sides), newest: maps.Clone(t.newest), ids: map[int64][]int{}, waiting: map[string][]callAt{},
		posts: maps.Clone(t.posts), kept: slices.Clone(t.kept), replyFrom: t.replyFrom, snapshot: t.snapshot,
		sentActivity: t.sentActivity, sentAttached: t.sentAttached, sentLimit: t.sentLimit}
	for id, at := range t.ids {
		c.ids[id] = slices.Clone(at)
	}
	for id, calls := range t.waiting {
		c.waiting[id] = slices.Clone(calls)
	}
	return c
}

// steady merges a new state with the one before: the earliest start, the highest cost and count of compressions, and what the new state
// leaves out, which a state built from a stored session does (its project, folder, context window, model and account).
func steady(old, now *agentv1.State) *agentv1.State {
	if old == nil || now == nil {
		return now
	}
	kept := proto.CloneOf(now)
	if was, known := knownTime(old.GetStarted()); known {
		if at, set := knownTime(kept.GetStarted()); !set || was.Before(at) {
			kept.Started = old.GetStarted()
		}
	}
	kept.Cost = max(kept.GetCost(), old.GetCost())
	kept.Compressions = max(kept.GetCompressions(), old.GetCompressions())
	if kept.GetProject() == "" && kept.GetDirectory() == "" {
		kept.Project, kept.Directory = old.GetProject(), old.GetDirectory()
		kept.Goal, kept.CacheHit, kept.Owner = cmp.Or(kept.GetGoal(), old.GetGoal()), cmp.Or(kept.GetCacheHit(), old.GetCacheHit()),
			cmp.Or(kept.GetOwner(), old.GetOwner())
		kept.Relation, kept.ParentId = cmp.Or(kept.GetRelation(), old.GetRelation()), cmp.Or(kept.GetParentId(), old.GetParentId())
		kept.ConversationId = cmp.Or(kept.GetConversationId(), old.GetConversationId())
	}
	if kept.GetContextMax() == 0 {
		kept.ContextMax, kept.ContextMarker = old.GetContextMax(), old.GetContextMarker()
	}
	if kept.GetModel() == "" {
		kept.Model, kept.Provider, kept.ProviderTitle = old.GetModel(), old.GetProvider(), old.GetProviderTitle()
	}
	if kept.GetAccount() == "" && kept.GetProvider() == old.GetProvider() {
		kept.Account = old.GetAccount()
	}
	if kept.GetProfile() == "" {
		kept.Profile = old.GetProfile()
	}
	return kept
}

// knownTime returns the time at holds and whether it holds one.
func knownTime(at *timestamppb.Timestamp) (time.Time, bool) {
	if at == nil || at.GetSeconds() == 0 && at.GetNanos() == 0 || !at.IsValid() {
		return time.Time{}, false
	}
	return at.AsTime(), true
}

// The statuses of a subagent of a fan-out.
const (
	subagentQueued    = "queued"
	subagentRunning   = "running"
	subagentCompleted = "completed"
)

// subagentStatuses lists every status a subagent of a fan-out may have.
var subagentStatuses = []string{subagentCompleted, "error", "failed", "interrupted", subagentQueued, subagentRunning, "timeout",
	"waiting_to_resume"}

// fannedOut merges a subagent event into the fan-out agents, as the server merges it: by the subagent's ID, or the delegation and task it
// ran for. An event of a subagent the fan-out does not hold yet starts one only when it says the subagent was asked for or started, a
// late progress event never revives one that ended, and the fan-out stays ordered shallowest first, then by task.
func fannedOut(agents []*agentv1.Subagent, event *agentv1.Subagent) []*agentv1.Subagent {
	id, kind := cmp.Or(event.GetId(), fmt.Sprintf("%s:%d", event.GetDelegationId(), event.GetTaskIndex())), event.GetKind()
	at := slices.IndexFunc(agents, func(a *agentv1.Subagent) bool { return a.GetId() == id })
	var base *agentv1.Subagent
	switch {
	case at >= 0:
		base = agents[at]
	case kind != "spawn_requested" && kind != "start":
		return agents
	default:
		base = &agentv1.Subagent{Id: id, Status: subagentRunning, TaskCount: 1, Started: cmp.Or(event.GetStarted(), timestamppb.Now())}
	}
	next := mergedSubagent(base, event)
	next.Id = id
	switch kind {
	case "spawn_requested", "start":
		if !subagentEnded(base.GetStatus()) {
			next.Status = subagentQueued
			if kind == "start" {
				next.Status = subagentRunning
			}
		}
	case "thinking", "progress", "tool":
		if !subagentEnded(base.GetStatus()) {
			next.Status = subagentRunning
		}
	case "complete":
		next.Status = subagentCompleted
		if lowered := strings.ToLower(event.GetStatus()); slices.Contains(subagentStatuses, lowered) {
			next.Status = lowered
		}
		next.Summary = cmp.Or(event.GetSummary(), event.GetText(), base.GetSummary())
		if event.GetDurationSeconds() == 0 {
			next.DurationSeconds = base.GetDurationSeconds()
		}
	}
	agents = slices.Clone(agents)
	if at >= 0 {
		agents[at] = next
		return agents
	}
	agents = append(agents, next)
	slices.SortStableFunc(agents, func(x, y *agentv1.Subagent) int {
		return cmp.Or(cmp.Compare(x.GetDepth(), y.GetDepth()), cmp.Compare(x.GetTaskIndex(), y.GetTaskIndex()))
	})
	return agents
}

// subagentEnded reports whether status says a subagent ended.
func subagentEnded(status string) bool {
	return status != "" && status != subagentRunning && status != subagentQueued
}

// mergedSubagent returns base with every field event sets.
func mergedSubagent(base, event *agentv1.Subagent) *agentv1.Subagent {
	next := proto.CloneOf(base)
	for _, field := range []struct {
		to   *string
		from string
	}{{&next.DelegationId, event.GetDelegationId()}, {&next.ParentId, event.GetParentId()}, {&next.SessionId, event.GetSessionId()},
		{&next.Goal, event.GetGoal()}, {&next.Model, event.GetModel()}, {&next.Role, event.GetRole()},
		{&next.Transcript, event.GetTranscript()}, {&next.FailureReason, event.GetFailureReason()},
		{&next.FailureWords, event.GetFailureWords()}, {&next.Kind, event.GetKind()}, {&next.Tool, event.GetTool()},
		{&next.Preview, event.GetPreview()}, {&next.Text, event.GetText()}} {
		if field.from != "" {
			*field.to = field.from
		}
	}
	for _, field := range []struct {
		to   *int32
		from int32
	}{{&next.Depth, event.GetDepth()}, {&next.TaskIndex, event.GetTaskIndex()}, {&next.TaskCount, event.GetTaskCount()},
		{&next.ToolCount, event.GetToolCount()}, {&next.ApiCalls, event.GetApiCalls()}} {
		if field.from != 0 {
			*field.to = field.from
		}
	}
	for _, field := range []struct {
		to   *int64
		from int64
	}{{&next.InputTokens, event.GetInputTokens()}, {&next.OutputTokens, event.GetOutputTokens()},
		{&next.ReasoningTokens, event.GetReasoningTokens()}} {
		if field.from != 0 {
			*field.to = field.from
		}
	}
	if event.GetDurationSeconds() != 0 {
		next.DurationSeconds = event.GetDurationSeconds()
	}
	if event.GetCost() != 0 {
		next.Cost = event.GetCost()
	}
	if event.GetFilesRead() != nil {
		next.FilesRead = event.GetFilesRead()
	}
	if event.GetFilesWritten() != nil {
		next.FilesWritten = event.GetFilesWritten()
	}
	if event.GetOutputTail() != nil {
		next.OutputTail = event.GetOutputTail()
	}
	if event.GetStarted() != nil {
		next.Started = event.GetStarted()
	}
	return next
}

// SessionEvent is one event of a followed session, with what it changed in the transcript.
type SessionEvent struct {
	// Session is the session the event belongs to
	Session string
	// Event is the event as the server sent it
	Event *agentv1.WatchResponse
	// Applied is what the event changed in the transcript
	Applied Applied
	// Snapshot is set for the events of an opening snapshot, which rebuild what the transcript holds and tell nothing that just happened
	Snapshot bool
}

// SessionOptions say how FollowSession follows a session.
type SessionOptions struct {
	// Profile is the profile the session belongs to. Empty takes the window's profile, else the server's active profile
	Profile string
	// Events receives each event of the session as it comes, with what it changed in the transcript, in order, on the follower's goroutine,
	// and must return quickly. An event a stream opened again sends a second time never reaches it
	Events func(SessionEvent)
	// Follow says how the follower waits after a break and tells what happens to its stream
	Follow FollowOptions
}

// SessionFollower follows one session through AgentService.Watch across every break, keeping the transcript a program reads at any
// moment and handing each event to SessionOptions.Events as it comes. It follows the session to the session a compaction continued it in
// and to the session /new renewed it with. Done, Err, Wait and Stop are its Follower's.
type SessionFollower struct {
	*Follower
	mu      sync.Mutex
	profile string
	session string
	// epoch and sequence are the cursor the stream resumes from, numbered once a sequence is known
	epoch    string
	sequence uint64
	numbered bool
	// cursored is set once the stream under way sent its cursor, and opening from that cursor until the end of its snapshot
	cursored, opening bool
	// renewed is set once the stream under way told the session's renewal, after which the next session opens at once
	renewed    bool
	transcript Transcript
}

// FollowSession follows the session with ID session on the server the client reaches (AgentService.Watch): it builds the session's
// transcript from the opening snapshot and every event after it, which the program reads with Transcript at any moment, and hands each
// event with what it changed to opts.Events. When the stream breaks it opens again after the pause from the cursor of the last event it
// took, so the server sends only what it missed, or the whole session again when it no longer holds those events, which then replaces
// what the transcript held. A stream the server released (Aborted) opens again at once. On a client made with Connect that moved, it
// opens the session on the new server and starts over. It ends when ctx ends, when the client closes, when the session is gone
// (NotFound), when the caller may not see it (PermissionDenied), and when the window has as many sessions open as it may
// (ResourceExhausted). A program that ends a session stops its follower first, so the follower does not open what it is ending.
func (c *Client) FollowSession(ctx context.Context, session string, opts SessionOptions) *SessionFollower {
	w := &SessionFollower{profile: opts.Profile, session: session}
	agents := agentv1connect.NewAgentServiceClient(c.conn)
	w.Follower = Follow(ctx, Course[agentv1.WatchRequest, agentv1.WatchResponse]{
		Open:    Opens[agentv1.WatchRequest, agentv1.WatchResponse](agents.Watch),
		Request: w.request,
		Take: func(event *agentv1.WatchResponse) bool {
			told, ok := w.take(event)
			if ok && opts.Events != nil {
				opts.Events(told)
			}
			return ok
		},
		Ended: w.ended,
	}, finals(opts.Follow, connect.CodeResourceExhausted))
	return w
}

// request returns the watch request for opening: the session alone at first and on another server, and the cursor of the last event
// taken after a break.
func (w *SessionFollower) request(opening Opening) *agentv1.WatchRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	if opening == OpeningMoved {
		w.epoch, w.sequence, w.numbered = "", 0, false
	}
	w.cursored, w.opening, w.renewed = false, false, false
	request := &agentv1.WatchRequest{SessionId: w.session, Profile: w.profile}
	if opening != OpeningFirst && w.numbered && w.epoch != "" {
		request.AfterSequence, request.Epoch = w.sequence, w.epoch
	}
	return request
}

// take applies event to the follower's cursor and transcript, and reports what it changed and false for an event the follower already
// took.
func (w *SessionFollower) take(event *agentv1.WatchResponse) (SessionEvent, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cursor, sequence := event.GetCursor(), event.GetSequence()
	switch {
	case event.GetContinued() != "" && !w.cursored:
		// Only a continuation comes before the cursor, which then opens the session it continued in.
	case cursor != nil:
		w.cursored, w.opening = true, true
		before := w.epoch
		w.epoch = cursor.GetEpoch()
		switch {
		case w.epoch == "":
			w.sequence, w.numbered = 0, false
		case !cursor.GetResumed() || before != w.epoch || !w.numbered:
			w.sequence, w.numbered = cursor.GetSequence(), true
		}
	case sequence > 0:
		if w.numbered && sequence <= w.sequence {
			return SessionEvent{}, false
		}
		w.sequence, w.numbered = sequence, true
	}
	told := SessionEvent{Session: w.session, Event: event, Snapshot: w.opening && sequence == 0}
	if event.GetSnapshotEnd() != nil {
		w.opening = false
	}
	told.Applied = w.transcript.Apply(event)
	if profile := event.GetState().GetProfile(); profile != "" {
		// The session belongs to its profile whatever the window switches to, so the streams that follow name it.
		w.profile = profile
	}
	if next := told.Applied.Session; next != "" && next != w.session {
		// The session continued or was renewed: its events are numbered anew, so the next stream opens the new session from its start.
		w.session, w.epoch, w.sequence, w.numbered = next, "", 0, false
		told.Session = next
	}
	if told.Applied.Renewed {
		w.renewed = true
	}
	return told, true
}

// ended opens the stream again at once after the server released the session and after a renewal, and after the pause otherwise.
func (w *SessionFollower) ended(err error) After {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.renewed || connect.CodeOf(err) == connect.CodeAborted {
		return AfterNow
	}
	return AfterPause
}

// Session returns the ID of the session the follower follows now.
func (w *SessionFollower) Session() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.session
}

// Cursor returns the epoch and sequence of the last event the follower took, which the hello after a reconnect carries (Cursors), and
// false while the session's events carry no numbers.
func (w *SessionFollower) Cursor() (epoch string, sequence uint64, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.epoch, w.sequence, w.numbered && w.epoch != ""
}

// Transcript returns a copy of the session's transcript as the follower holds it now, which the program reads while the follower goes
// on.
func (w *SessionFollower) Transcript() *Transcript {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.transcript.clone()
}

// CursorsOf returns the cursors of the sessions followers follow, which Client.Hello sends after a reconnect so the server tells only
// what changed in them.
func CursorsOf(followers ...*SessionFollower) Cursors {
	cursors := Cursors{Watermarks: map[string]int64{}, Epochs: map[string]string{}, Profiles: map[string]string{}}
	for _, w := range followers {
		w.mu.Lock()
		if w.numbered && w.epoch != "" {
			cursors.Watermarks[w.session], cursors.Epochs[w.session] = int64(w.sequence), w.epoch
			if w.profile != "" {
				cursors.Profiles[w.session] = w.profile
			}
		}
		w.mu.Unlock()
	}
	return cursors
}

// FollowOngoing hands each the sessions the server runs for the window's profile, at once and again whenever the list or the state of one
// of them changes (AgentService.Ongoing). A list equal to the last one handed over is dropped, so after a break each gets the list only
// when it changed meanwhile, and Answers.Last holds the last one. It follows the window's new profile at once when the window switches,
// and ends when ctx ends, when the client closes, or when the server has no such stream.
func (c *Client) FollowOngoing(ctx context.Context, each func([]*agentv1.LiveSession),
	opts FollowOptions) *Answers[agentv1.OngoingResponse] {
	agents := agentv1connect.NewAgentServiceClient(c.conn)
	return wholeAnswers(ctx, Opens[agentv1.OngoingRequest, agentv1.OngoingResponse](agents.Ongoing), &agentv1.OngoingRequest{},
		func(answer *agentv1.OngoingResponse) {
			if each != nil {
				each(answer.GetSessions())
			}
		}, answerCourse[agentv1.OngoingResponse]{}, c.tracking("", opts))
}

// FollowChanges hands each every change signal of the topics and profile request names (AgentService.Changes), so the program fetches
// again what it lists. Every stream opens with a signal with no topic and sequence 0, which tells the program to fetch everything it lists
// once more: after a break that covers whatever changed while the stream was down. It ends when ctx ends, when the client closes, or when
// the server has no such stream.
func (c *Client) FollowChanges(ctx context.Context, request *agentv1.ChangesRequest, each func(*agentv1.Change),
	opts FollowOptions) *Follower {
	agents := agentv1connect.NewAgentServiceClient(c.conn)
	return signals(ctx, Opens[agentv1.ChangesRequest, agentv1.Change](agents.Changes), orNew(request), each, opts)
}

// FollowSessions hands each every change of the stored sessions of the window's profile (SessionService.Watch): the IDs of the sessions
// created, updated or deleted, and no ID when the program fetches the whole list again. Every stream opens with a message that sets
// opened (WatchResponse.opened) and names no ID, and no later message sets it: the program fetches the list once on it, so after a break
// or a move it fetches the list once more and misses nothing that changed while the stream was down. It ends when ctx ends, when the
// client closes, or when the server has no such stream.
func (c *Client) FollowSessions(ctx context.Context, each func(*sessionsv1.WatchResponse), opts FollowOptions) *Follower {
	sessions := sessionsv1connect.NewSessionServiceClient(c.conn)
	return signals(ctx, Opens[sessionsv1.WatchRequest, sessionsv1.WatchResponse](sessions.Watch), &sessionsv1.WatchRequest{}, each,
		c.tracking("", opts))
}

// SudoFollower follows the sudo password prompts a window answers, keeping the prompts that wait for an answer. Done, Err, Wait and Stop
// are its Follower's.
type SudoFollower struct {
	*Follower
	mu      sync.Mutex
	pending []*terminalv1.SudoAsk
}

// FollowSudo follows the sudo password prompts of request's profile that this window may answer (SudoService.Asks) and hands each every
// prompt issued and every prompt settled, which the program answers with SudoService.Answer. After a break it opens the stream again
// with the IDs of the prompts it holds in SudoAsksRequest.shown, so the server settles at once those no longer pending and sends a prompt
// it holds only when it changed. On a client made with Connect that moved, the prompts of the server it left are settled for each and the
// stream starts over. It ends when ctx ends, when the client closes, and when the window does not answer sudo prompts (FailedPrecondition:
// ClientOptions.Answers with the sudo kind).
func (c *Client) FollowSudo(ctx context.Context, request *terminalv1.SudoAsksRequest, each func(*terminalv1.SudoAsksResponse),
	opts FollowOptions) *SudoFollower {
	w, request := &SudoFollower{}, orNew(request)
	sudo := terminalv1connect.NewSudoServiceClient(c.conn)
	w.Follower = Follow(ctx, Course[terminalv1.SudoAsksRequest, terminalv1.SudoAsksResponse]{
		Open: Opens[terminalv1.SudoAsksRequest, terminalv1.SudoAsksResponse](sudo.Asks),
		Request: func(opening Opening) *terminalv1.SudoAsksRequest {
			asked := proto.CloneOf(request)
			switch opening {
			case OpeningAgain:
				asked.Shown = w.shown()
			case OpeningMoved:
				asked.Shown = nil
				for _, id := range w.shown() {
					w.settled(id)
					each(&terminalv1.SudoAsksResponse{Event: &terminalv1.SudoAsksResponse_Settled{Settled: id}})
				}
			}
			return asked
		},
		Take: func(event *terminalv1.SudoAsksResponse) bool {
			if id := event.GetSettled(); id != "" {
				if !w.settled(id) {
					return false
				}
			} else if !w.asked(event.GetAsk()) {
				return false
			}
			each(event)
			return true
		},
	}, finals(c.tracking(request.GetProfile(), opts), connect.CodeFailedPrecondition))
	return w
}

// Pending returns the prompts that wait for an answer, oldest first.
func (w *SudoFollower) Pending() []*terminalv1.SudoAsk {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.pending)
}

// shown returns the IDs of the prompts the follower holds.
func (w *SudoFollower) shown() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var ids []string
	for _, ask := range w.pending {
		ids = append(ids, ask.GetId())
	}
	return ids
}

// asked keeps ask and reports whether it is new or changed.
func (w *SudoFollower) asked(ask *terminalv1.SudoAsk) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	at := slices.IndexFunc(w.pending, func(held *terminalv1.SudoAsk) bool { return held.GetId() == ask.GetId() })
	switch {
	case at < 0:
		w.pending = append(w.pending, ask)
	case proto.Equal(w.pending[at], ask):
		return false
	default:
		w.pending = slices.Clone(w.pending)
		w.pending[at] = ask
	}
	return true
}

// settled drops the prompt with ID id and reports whether the follower held it.
func (w *SudoFollower) settled(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	at := slices.IndexFunc(w.pending, func(held *terminalv1.SudoAsk) bool { return held.GetId() == id })
	if at < 0 {
		return false
	}
	w.pending = slices.Delete(slices.Clone(w.pending), at, at+1)
	return true
}

// CodesFollower follows the one-time code requests of an agent session's browser that this client offers to answer, keeping the
// requests that wait for a code. Done, Err, Wait and Stop are its Follower's.
type CodesFollower struct {
	*Follower
	mu      sync.Mutex
	pending []*browserv1.CodeAsk
}

// FollowCodes offers this client as the prompt for the one-time codes the browser of request's session asks for, for as long as it
// follows (BrowserService.Codes), and hands each every request and every end of one, which the program answers with
// BrowserService.Code. The requests waiting on a stream that breaks move to the session's other prompts, so the follower ends each of them
// for the program (CodeAsk.ended) before it opens the stream again. It ends when ctx ends, when the client closes, when the session is not
// named (InvalidArgument), and when the window does not answer code requests (FailedPrecondition: ClientOptions.Answers with the
// browser code kind).
func (c *Client) FollowCodes(ctx context.Context, request *browserv1.CodesRequest, each func(*browserv1.CodeAsk),
	opts FollowOptions) *CodesFollower {
	w, request := &CodesFollower{}, orNew(request)
	browser := browserv1connect.NewBrowserServiceClient(c.conn)
	w.Follower = Follow(ctx, Course[browserv1.CodesRequest, browserv1.CodeAsk]{
		Open: Opens[browserv1.CodesRequest, browserv1.CodeAsk](browser.Codes),
		Request: func(opening Opening) *browserv1.CodesRequest {
			if opening != OpeningFirst {
				for _, ask := range w.moved() {
					each(ask)
				}
			}
			return request
		},
		Take: func(ask *browserv1.CodeAsk) bool {
			if !w.took(ask) {
				return false
			}
			each(ask)
			return true
		},
	}, finals(c.tracking(request.GetProfile(), opts), connect.CodeFailedPrecondition, connect.CodeInvalidArgument))
	return w
}

// Pending returns the code requests that wait for a code, oldest first.
func (w *CodesFollower) Pending() []*browserv1.CodeAsk {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.pending)
}

// took keeps ask, or drops it once it ended, and reports whether it told something new.
func (w *CodesFollower) took(ask *browserv1.CodeAsk) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	at := slices.IndexFunc(w.pending, func(held *browserv1.CodeAsk) bool { return held.GetId() == ask.GetId() })
	switch {
	case ask.GetEnded():
		if at < 0 {
			return false
		}
		w.pending = slices.Delete(slices.Clone(w.pending), at, at+1)
	case at < 0:
		w.pending = append(w.pending, ask)
	case proto.Equal(w.pending[at], ask):
		return false
	default:
		w.pending = slices.Clone(w.pending)
		w.pending[at] = ask
	}
	return true
}

// moved drops every request the follower holds and returns each as ended.
func (w *CodesFollower) moved() []*browserv1.CodeAsk {
	w.mu.Lock()
	defer w.mu.Unlock()
	var ended []*browserv1.CodeAsk
	for _, ask := range w.pending {
		gone := proto.CloneOf(ask)
		gone.Ended = true
		ended = append(ended, gone)
	}
	w.pending = nil
	return ended
}

// ConnectionsFollower follows the MCP connection prompts of a session, or of every session of a profile, keeping the prompts that are
// open. Done, Err, Wait and Stop are its Follower's.
type ConnectionsFollower struct {
	*Follower
	mu   sync.Mutex
	open []*mcpv1.Operation
	// resent holds the prompts the stream under way sent again before its listed frame, nil once that frame came
	resent map[string]bool
}

// FollowConnections follows the MCP connection prompts of request's session, or of every session of its profile, and starts the profile's
// servers connecting (McpService.Watch). It hands each every frame of a prompt with ended set once the prompt is no longer open, which the
// program answers with McpService.Respond. A frame no newer than the one it holds of the same prompt (Operation.seq) is dropped. Every
// stream opens with the prompts open then and a frame that sets listed: after a break, a prompt the follower held that the stream did not
// send again ended meanwhile, and the follower hands each its last frame (McpService.Snapshot), or the one it held when the server forgot
// it, with ended set. It ends when ctx ends, when the client closes, and when the session is not the caller's (NotFound,
// PermissionDenied).
func (c *Client) FollowConnections(ctx context.Context, request *mcpv1.WatchRequest, each func(op *mcpv1.Operation, ended bool),
	opts FollowOptions) *ConnectionsFollower {
	w, request := &ConnectionsFollower{}, orNew(request)
	mcp := mcpv1connect.NewMcpServiceClient(c.conn)
	w.Follower = Follow(ctx, Course[mcpv1.WatchRequest, mcpv1.Operation]{
		Open: Opens[mcpv1.WatchRequest, mcpv1.Operation](mcp.Watch),
		Request: func(Opening) *mcpv1.WatchRequest {
			w.mu.Lock()
			w.resent = map[string]bool{}
			w.mu.Unlock()
			return request
		},
		Take: func(op *mcpv1.Operation) bool {
			if op.GetListed() {
				// The mark after the open prompts: every prompt held from an earlier stream that this one did not send ended meanwhile.
				gone := w.listed()
				for _, held := range gone {
					last := held
					if frame, err := mcp.Snapshot(ctx, &mcpv1.SnapshotRequest{Id: held.GetId(), Profile: request.GetProfile(),
						Session: held.GetSession()}); err == nil {
						last = frame
					}
					if each != nil {
						each(last, true)
					}
				}
				return len(gone) > 0
			}
			ended, fresh := w.took(op)
			if fresh && each != nil {
				each(op, ended)
			}
			return fresh
		},
	}, c.tracking(request.GetProfile(), opts))
	return w
}

// Open returns the prompts that are open, in the order they opened.
func (w *ConnectionsFollower) Open() []*mcpv1.Operation {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.open)
}

// took keeps a frame newer than the one held of its prompt, dropping the prompt once it settled, and reports whether the prompt ended and
// whether the frame was new.
func (w *ConnectionsFollower) took(op *mcpv1.Operation) (ended, fresh bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.resent != nil {
		w.resent[op.GetId()] = true
	}
	at := slices.IndexFunc(w.open, func(held *mcpv1.Operation) bool { return held.GetId() == op.GetId() })
	if at >= 0 && op.GetSeq() <= w.open[at].GetSeq() {
		return false, false
	}
	ended = op.GetSettled() != ""
	switch {
	case ended && at >= 0:
		w.open = slices.Delete(slices.Clone(w.open), at, at+1)
	case ended:
	case at >= 0:
		w.open = slices.Clone(w.open)
		w.open[at] = op
	default:
		w.open = append(w.open, op)
	}
	return ended, true
}

// listed ends the opening of the stream under way and drops the prompts it did not send again, which it returns.
func (w *ConnectionsFollower) listed() []*mcpv1.Operation {
	w.mu.Lock()
	defer w.mu.Unlock()
	var gone []*mcpv1.Operation
	kept := w.open[:0:0]
	for _, op := range w.open {
		if w.resent != nil && !w.resent[op.GetId()] {
			gone = append(gone, op)
		} else {
			kept = append(kept, op)
		}
	}
	w.open, w.resent = kept, nil
	return gone
}

// FollowConversation follows an open voice conversation this window watches without holding it, such as voice mode on the server's
// computer (VoiceService.Watch), and hands each its events: the conversation's ready event and stage first, then each event as the
// conversation's own stream receives it. After a break it opens the stream again, which sends the ready event and the stage as they are
// now: a ready event or a stage equal to the last one handed over is dropped, so each gets only what changed. Audio a watcher does not
// take as fast as it comes is dropped by the server, so each must return quickly. It ends with no error once the conversation ended (its
// ended event), and when ctx ends, when the client closes, or when no open conversation has that ID (NotFound).
func (c *Client) FollowConversation(ctx context.Context, conversation string, each func(*speechv1.DuplexEvent),
	opts FollowOptions) *Follower {
	voices := speechv1connect.NewVoiceServiceClient(c.conn)
	var ready *speechv1.VoiceReady
	var stage *speechv1.VoiceState
	ended := false
	return Follow(ctx, Course[speechv1.WatchRequest, speechv1.DuplexEvent]{
		Open:    Opens[speechv1.WatchRequest, speechv1.DuplexEvent](voices.Watch),
		Request: func(Opening) *speechv1.WatchRequest { return &speechv1.WatchRequest{Conversation: conversation} },
		Take: func(event *speechv1.DuplexEvent) bool {
			switch {
			case event.GetReady() != nil:
				if proto.Equal(ready, event.GetReady()) {
					return false
				}
				ready = event.GetReady()
			case event.GetState() != nil:
				if proto.Equal(stage, event.GetState()) {
					return false
				}
				stage = event.GetState()
			case event.GetEnded() != nil:
				ended = true
			}
			each(event)
			return true
		},
		Ended: func(error) After {
			if ended {
				return AfterDone
			}
			return AfterPause
		},
	}, opts)
}

// runRefused returns the codes after which a run is never sent again: the request itself is refused, so sending it again would be
// refused again.
func runRefused() []connect.Code {
	return []connect.Code{connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists, connect.CodePermissionDenied,
		connect.CodeResourceExhausted, connect.CodeFailedPrecondition, connect.CodeOutOfRange, connect.CodeUnimplemented,
		connect.CodeUnauthenticated, connect.CodeDataLoss}
}

// Run runs one message to its end with AgentService.Run and returns the run's result, handing each every event of the run as it comes:
// started, the turn's events as Watch sends them, and the result. A stream that breaks before the result is sent again with the same
// RunRequest.request_id, so the server sends the message once and follows the same turn: the events from that moment on reach each, and a
// second started is dropped. A request with no request ID gets a random one. A client made with Connect that moved to another server ends
// the run with ErrMoved instead: a run never starts again on another server's sessions. Ending ctx stops the reply, as cancelling the
// stream does. A run the server refuses (InvalidArgument, NotFound, FailedPrecondition and the other codes of a request that cannot
// succeed) is never sent again.
func (c *Client) Run(ctx context.Context, request *agentv1.RunRequest, each func(*agentv1.RunEvent),
	opts FollowOptions) (*agentv1.RunResult, error) {
	run := &agentv1.RunRequest{}
	if request != nil {
		run = proto.CloneOf(request)
	}
	if run.GetRequestId() == "" {
		run.RequestId = rand.Text()
	}
	var result *agentv1.RunResult
	started := false
	agents := agentv1connect.NewAgentServiceClient(c.conn)
	if opts.Final == nil {
		opts.Final = runRefused()
	}
	err := Follow(ctx, Course[agentv1.RunRequest, agentv1.RunEvent]{
		Open: Opens[agentv1.RunRequest, agentv1.RunEvent](agents.Run),
		Request: func(opening Opening) *agentv1.RunRequest {
			if opening == OpeningMoved {
				return nil
			}
			return run
		},
		Take: func(event *agentv1.RunEvent) bool {
			switch e := event.GetEvent().(type) {
			case *agentv1.RunEvent_Started:
				if started {
					return false
				}
				started = true
			case *agentv1.RunEvent_Result:
				result = e.Result
			}
			if each != nil {
				each(event)
			}
			return true
		},
		Ended: func(error) After {
			if result != nil {
				return AfterDone
			}
			return AfterPause
		},
	}, opts).Wait()
	if err != nil {
		// The follower ends with no error only once the result came.
		return nil, err
	}
	return result, nil
}
