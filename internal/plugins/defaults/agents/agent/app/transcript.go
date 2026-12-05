package app

import (
	"cmp"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// steady returns the server's new state with each fact that the server could not read this time kept at its last known value, so no fact
// that the window showed leaves after a reconnect, a server restart or a compression that continued the conversation in a new session
// (I3). It keeps the conversation's start, which never moves later, its cost and its compression count, which never go down within the
// conversation, its context window, its profile, provider, model and account, and, while the server could not read the session's record,
// the facts that come from that record: the project and folder, the goal, the cache share, the owner and the family.
func steady(old, now *agentv1.State) *agentv1.State {
	if old == nil || now == nil {
		return now
	}
	kept := proto.Clone(now).(*agentv1.State)
	if was, known := knownTime(old.GetStarted()); known {
		if at, set := knownTime(kept.GetStarted()); !set || was.Before(at) {
			kept.Started = old.GetStarted()
		}
	}
	kept.Cost = max(kept.GetCost(), old.GetCost())
	kept.Compressions = max(kept.GetCompressions(), old.GetCompressions())
	// Every session works in a folder, so a state without one is a state whose record the server could not read
	if kept.GetProject() == "" && kept.GetDirectory() == "" {
		kept.Project, kept.Directory = old.GetProject(), old.GetDirectory()
		kept.Goal, kept.CacheHit, kept.Owner = cmp.Or(kept.GetGoal(), old.GetGoal()), cmp.Or(kept.GetCacheHit(), old.GetCacheHit()),
			cmp.Or(kept.GetOwner(), old.GetOwner())
		kept.Relation, kept.ParentId = cmp.Or(kept.GetRelation(), old.GetRelation()), cmp.Or(kept.GetParentId(), old.GetParentId())
		kept.ConversationId = cmp.Or(kept.GetConversationId(), old.GetConversationId())
	}
	if kept.GetContextMax() == 0 {
		kept.ContextMax = old.GetContextMax()
	}
	if kept.GetModel() == "" {
		kept.Model, kept.Provider, kept.ProviderTitle = old.GetModel(), old.GetProvider(), old.GetProviderTitle()
	}
	// The account a provider was on stays named while the provider is the same and the server could not read it this time
	if kept.GetAccount() == "" && kept.GetProvider() == old.GetProvider() {
		kept.Account = old.GetAccount()
	}
	if kept.GetProfile() == "" {
		kept.Profile = old.GetProfile()
	}
	return kept
}

// One thing the transcript holds, a message of the session or a notice of the server, with where it stands among the others
type entry struct {
	message *sessionsv1.Message
	notice  string
	// Reply the entry is part of, counted by the user messages up to it
	reply int
	// Entry of the answer to each tool call of the message, -1 until it comes
	answers []int
	// The tool message is the answer to a call before it, which shows it
	answered bool
}

type aside struct {
	after int
	text  string
}

// A tool call: the entry of the message that made it and its place among the calls of that message
type callAt struct {
	entry, call int
}

// A tool in a reply, whose newest call that succeeded is the one a view showing only the newest call shows
type newest struct {
	reply int
	tool  string
}

type transcript struct {
	entries   []entry
	asides    []aside
	text      strings.Builder
	reasoning strings.Builder
	// Approval prompts waiting, oldest first
	approvals []*agentv1.Approval
	questions *agentv1.Questions
	state     *agentv1.State
	busy      bool
	// Seconds a call took and tokens written a second in the last finished reply, 0 while none is known
	latency, rate float64
	// How far each running tool call got, by call id, until its result comes
	progress map[string]*agentv1.Progress
	// What the session does besides the reply, such as compacting its context. Empty when nothing
	activity string
	// Messages the user sent that the agent has not read yet, each with where it is, and why those held wait. nil for none
	queued *agentv1.Queue
	// Calls without an answer by call id, oldest first: the next tool message of the id answers the first of them
	waiting map[string][]callAt
	// Newest call that succeeded of each tool in each reply
	latest map[newest]callAt
	// Entries of each message the store gave an id, by that id, so a message that changed is found without a look at every entry
	ids map[int64][]int
	// Entry the last reply starts at, its user message
	replyFrom int
	// What changed since the window last drew the transcript: the entries whose rows changed, whether entries or asides came after those
	// drawn, whether every entry moved as a replay or a rewind moves them, and whether a rewind took messages away for good or a message
	// came to say something else, whose markdown goes the next time every entry is drawn
	changed map[int]bool
	added   bool
	moved   bool
	cut     bool
}

// row is a transcript row: its text, the fold that a click on it toggles, and whether it is part of a box with an edge, such as a picture,
// which space.Gap blank rows always part from the text above and under it at every density.
type row struct {
	text string
	fold string
	edge bool
}

func (t *transcript) apply(response *agentv1.WatchResponse) (taken string) {
	running := t.running()
	switch event := response.GetEvent().(type) {
	case *agentv1.WatchResponse_Message:
		t.settle()
		t.add(entry{message: event.Message})
		delete(t.progress, event.Message.GetToolCallId())
	case *agentv1.WatchResponse_Progress:
		if t.progress == nil {
			t.progress = map[string]*agentv1.Progress{}
		}
		id := event.Progress.GetToolCallId()
		t.progress[id] = event.Progress
		for _, at := range t.waiting[id] {
			t.touch(at.entry)
		}
	case *agentv1.WatchResponse_Delta:
		if event.Delta.GetRestart() {
			t.text.Reset()
			t.reasoning.Reset()
		}
		t.text.WriteString(event.Delta.GetText())
		t.reasoning.WriteString(event.Delta.GetReasoning())
	case *agentv1.WatchResponse_Questions:
		if t.questions = event.Questions; event.Questions.GetId() == "" {
			t.questions = nil
		}
	case *agentv1.WatchResponse_Approvals:
		t.approvals = event.Approvals.GetPending()
	case *agentv1.WatchResponse_State:
		t.state = steady(t.state, event.State)
		// The pace of the last finished reply, kept through the next reply and while it can't be read
		if !t.busy {
			t.latency = cmp.Or(t.state.GetLatency(), t.latency)
			t.rate = cmp.Or(t.state.GetTokensPerSecond(), t.rate)
		}
	case *agentv1.WatchResponse_Notice:
		t.add(entry{notice: event.Notice})
	case *agentv1.WatchResponse_Busy:
		was := t.busy
		if t.busy = event.Busy; !t.busy {
			t.settle()
			t.progress, t.activity = nil, ""
		}
		if was != t.busy {
			// The calls of the last reply show it ended once it ends, and running again once it goes on, and its last entry the line that
			// closes it (summary.go)
			t.touchFrom(t.replyFrom)
			if n := len(t.entries); n > 0 {
				t.touch(n - 1)
			}
		}
	case *agentv1.WatchResponse_Activity:
		t.activity = event.Activity
	case *agentv1.WatchResponse_Queue:
		t.queued = event.Queue
	case *agentv1.WatchResponse_Changed:
		// A message shown already says something else now, such as one its writer took back in a chat app
		for _, i := range t.ids[event.Changed.GetId()] {
			t.entries[i].message = event.Changed
			t.touch(i)
			t.cut = true
		}
	case *agentv1.WatchResponse_Rewind:
		kept := int(event.Rewind.GetMessages())
		moved := make([]int, len(t.entries)+1)
		entries := t.entries[:0:0]
		for i, e := range t.entries {
			switch {
			case e.message == nil:
				entries = append(entries, e)
			case kept > 0:
				kept--
				entries = append(entries, e)
			case taken == "" && e.message.GetRole() == sessionsv1.Role_ROLE_USER:
				taken = e.message.GetText()
			}
			moved[i+1] = len(entries)
		}
		t.entries = entries
		for i := range t.asides {
			t.asides[i].after = moved[t.asides[i].after]
		}
		t.index()
		t.cut = true
	}
	if t.running() != running {
		t.touchWaiting()
	}
	return taken
}

// Whether the calls without an answer show as running: a reply runs, and waits on no approval and no answer to a question
func (t *transcript) running() bool {
	return t.busy && len(t.approvals) == 0 && t.questions == nil
}

// Takes the entry after the others: its reply, the calls it makes waiting for their answers and the call it answers
func (t *transcript) add(e entry) {
	i := len(t.entries)
	if i > 0 {
		e.reply = t.entries[i-1].reply
	}
	if e.message.GetRole() == sessionsv1.Role_ROLE_USER {
		// The reply before ended with this message, which its calls show while the session works
		if t.busy {
			t.touchFrom(t.replyFrom)
		}
		e.reply++
		t.replyFrom = i
	}
	if calls := e.message.GetToolCalls(); len(calls) > 0 {
		if t.waiting == nil {
			t.waiting = map[string][]callAt{}
		}
		e.answers = make([]int, len(calls))
		for k, call := range calls {
			e.answers[k] = -1
			t.waiting[call.GetId()] = append(t.waiting[call.GetId()], callAt{entry: i, call: k})
		}
	}
	if id := e.message.GetId(); id != 0 {
		if t.ids == nil {
			t.ids = map[int64][]int{}
		}
		t.ids[id] = append(t.ids[id], i)
	}
	if e.message.GetRole() == sessionsv1.Role_ROLE_TOOL {
		id := e.message.GetToolCallId()
		if calls := t.waiting[id]; len(calls) > 0 {
			at := calls[0]
			if len(calls) == 1 {
				delete(t.waiting, id)
			} else {
				t.waiting[id] = calls[1:]
			}
			t.entries[at.entry].answers[at.call] = i
			e.answered = true
			t.touch(at.entry)
			if !e.message.GetFailed() {
				t.lead(at)
			}
		}
	}
	t.entries = append(t.entries, e)
	t.added = true
	// The entry before may have closed its turn, or no longer does, with the line that closes it (summary.go)
	if i > 0 {
		t.touch(i - 1)
	}
}

// Keeps the call as the newest that succeeded of its tool in its reply, unless a newer one is. The call it replaces shows its line alone
// now
func (t *transcript) lead(at callAt) {
	e := t.entries[at.entry]
	key := newest{reply: e.reply, tool: tools.Shown(e.message.GetToolCalls()[at.call]).GetName()}
	if was, ok := t.latest[key]; ok {
		if was.entry > at.entry || was.entry == at.entry && was.call > at.call {
			return
		}
		t.touch(was.entry)
	}
	if t.latest == nil {
		t.latest = map[newest]callAt{}
	}
	t.latest[key] = at
}

// Reply of the last entry, the one running while the session works
func (t *transcript) last() int {
	if len(t.entries) == 0 {
		return 0
	}
	return t.entries[len(t.entries)-1].reply
}

// Reads every entry again, its reply, its calls and their answers, after the entries changed in place
func (t *transcript) index() {
	entries := t.entries
	t.entries, t.waiting, t.latest, t.ids, t.replyFrom = make([]entry, 0, len(entries)), nil, nil, nil, 0
	for _, e := range entries {
		t.add(entry{message: e.message, notice: e.notice})
	}
	t.changed, t.added, t.moved = nil, false, true
}

// Rows of the entry changed
func (t *transcript) touch(i int) {
	if t.changed == nil {
		t.changed = map[int]bool{}
	}
	t.changed[i] = true
}

// Rows of every entry from the one given that makes calls changed
func (t *transcript) touchFrom(from int) {
	for i := from; i < len(t.entries); i++ {
		if len(t.entries[i].answers) > 0 {
			t.touch(i)
		}
	}
}

// Rows of every entry with a call that waits for its answer changed
func (t *transcript) touchWaiting() {
	for _, calls := range t.waiting {
		for _, at := range calls {
			t.touch(at.entry)
		}
	}
}

// replay prepares the transcript for a stream's opening, which reports the session again from its start: the messages, the reply's text so
// far, the queue, the approvals and the questions. The opening reports a reply only while one runs, so the running reply, the session's
// other activity and its tool calls' progress keep their last known values until the window takes in the opening (chat.intake). So the
// window never shows a working session as idle while it reads the session again (I3). The state stays too, because the opening's first
// event replaces it.
func (t *transcript) replay() {
	t.entries, t.approvals, t.questions, t.queued = nil, nil, nil, nil
	t.text.Reset()
	t.reasoning.Reset()
	t.waiting, t.latest, t.ids, t.replyFrom = nil, nil, nil, 0
	t.changed, t.added, t.moved = nil, false, true
}

func (t *transcript) note(text string) {
	t.asides = append(t.asides, aside{after: len(t.entries), text: text})
	t.added = true
}

func (t *transcript) settle() {
	t.text.Reset()
	t.reasoning.Reset()
}

func (t *transcript) replies() []string {
	var replies []string
	for _, e := range t.entries {
		if e.message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && e.message.GetText() != "" {
			replies = append(replies, e.message.GetText())
		}
	}
	return replies
}

// Whether the session holds any messages: a message the user sent, a reply or a tool's result
func (t *transcript) conversed() bool {
	for _, e := range t.entries {
		switch e.message.GetRole() {
		case sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
			return true
		}
	}
	return false
}
