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
	// Every session works in a folder, so a state without a project or folder means the server could not read the session record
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
	// The account a provider was on stays named while the provider is the same and the server could not read it this time
	if kept.GetAccount() == "" && kept.GetProvider() == old.GetProvider() {
		kept.Account = old.GetAccount()
	}
	if kept.GetProfile() == "" {
		kept.Profile = old.GetProfile()
	}
	return kept
}

// entry is one transcript item, either a session message or a server notice, with its reply and its tool call links
type entry struct {
	message *sessionsv1.Message
	notice  string
	// reply is the number for the reply that contains the entry, counted by the user messages up to the entry
	reply int
	// answers maps each tool call in the message to the entry index for its answer, or -1 until the answer comes
	answers []int
	// answered marks a tool message that answers an earlier call. The calling entry shows the answer
	answered bool
}

type aside struct {
	after int
	text  string
}

// callAt locates a tool call: the index for the entry with the message that made the call, and the call position in that message
type callAt struct {
	entry, call int
}

// newest keys a tool in a reply. A view that shows only the newest call for each tool shows the newest successful call for this key
type newest struct {
	reply int
	tool  string
}

type transcript struct {
	entries   []entry
	asides    []aside
	text      strings.Builder
	reasoning strings.Builder
	// approvals has the waiting approval prompts, oldest first
	approvals []*agentv1.Approval
	questions *agentv1.Questions
	state     *agentv1.State
	busy      bool
	// latency is the seconds per call and rate the tokens written per second in the last finished reply. Both stay 0 until a value is known
	latency, rate float64
	// progress has how far each running tool call got, by call ID, until its result comes
	progress map[string]*agentv1.Progress
	// activity is what the session does besides the reply, such as compacting its context. It is empty when the session does nothing else
	activity string
	// queued has the user messages that the agent has not read, each with its pending state, and the reason that held messages wait. It is
	// nil when no message waits
	queued *agentv1.Queue
	// waiting has the calls without an answer by call ID, oldest first. The next tool message with that ID answers the oldest waiting call
	waiting map[string][]callAt
	// latest has the newest successful call for each tool in each reply
	latest map[newest]callAt
	// ids maps each stored message ID to the entries with that message, so a changed message is found without a scan over every entry
	ids map[int64][]int
	// replyFrom is the entry index for the user message that starts the last reply
	replyFrom int
	// changed, added, moved and cut record what changed since the window last drew the transcript. changed has the entries with changed
	// rows, added reports whether entries or asides came after the drawn entries, moved reports whether a replay or a rewind moved every
	// entry, and cut reports whether a rewind removed messages for good or a shown message changed. After a cut, the next full draw drops
	// the cached markdown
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
		// The window keeps the pace from the last finished reply through the next reply, and whenever the new state has no pace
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
			// When the reply ends or runs again, the calls in the last reply redraw to show the new state, and the last entry redraws to add
			// or remove the line that closes the reply (summary.go)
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
		// A shown message changed, for example because its writer retracted it in a chat app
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

// running reports whether the calls without an answer show as running: a reply runs and does not wait on an approval or a question answer
func (t *transcript) running() bool {
	return t.busy && len(t.approvals) == 0 && t.questions == nil
}

// add appends the entry and links it: its reply number, its calls as waiting for their answers, and the call that it answers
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
	// The previous entry may gain or lose the line that closes its turn (summary.go)
	if i > 0 {
		t.touch(i - 1)
	}
}

// lead records the call as the newest successful call for its tool in its reply, unless a newer call already has that place. The call
// that it replaces then shows only its own line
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

// last returns the reply number for the last entry, which is the running reply while the session works
func (t *transcript) last() int {
	if len(t.entries) == 0 {
		return 0
	}
	return t.entries[len(t.entries)-1].reply
}

// index links every entry again, with its reply, its calls and their answers, after the entries changed in place
func (t *transcript) index() {
	entries := t.entries
	t.entries, t.waiting, t.latest, t.ids, t.replyFrom = make([]entry, 0, len(entries)), nil, nil, nil, 0
	for _, e := range entries {
		t.add(entry{message: e.message, notice: e.notice})
	}
	t.changed, t.added, t.moved = nil, false, true
}

// touch marks the rows for entry i as changed
func (t *transcript) touch(i int) {
	if t.changed == nil {
		t.changed = map[int]bool{}
	}
	t.changed[i] = true
}

// touchFrom marks the rows as changed for every entry at or after index from that makes tool calls
func (t *transcript) touchFrom(from int) {
	for i := from; i < len(t.entries); i++ {
		if len(t.entries[i].answers) > 0 {
			t.touch(i)
		}
	}
}

// touchWaiting marks the rows as changed for every entry with a call that waits for its answer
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

// conversed reports whether the session has any messages: a user message, a reply or a tool result
func (t *transcript) conversed() bool {
	for _, e := range t.entries {
		switch e.message.GetRole() {
		case sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
			return true
		}
	}
	return false
}
