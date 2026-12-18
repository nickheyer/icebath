package app

import (
	"cmp"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// steady merges state updates, preserving known session metadata (start time, cost, compressions, context window, model, and record fields) across reconnects or compactions (I3).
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
	// Populate session record fields from old state if the server did not include them.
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
	// Keep the account name if the provider is unchanged and the new state omits it.
	if kept.GetAccount() == "" && kept.GetProvider() == old.GetProvider() {
		kept.Account = old.GetAccount()
	}
	if kept.GetProfile() == "" {
		kept.Profile = old.GetProfile()
	}
	return kept
}

// entry represents a transcript item (message or notice) with its reply index and tool-call links.
type entry struct {
	message *sessionsv1.Message
	notice  string
	// reply is the 1-based reply index incremented on each user message.
	reply int
	// answers maps each tool call index to its tool result entry index, or -1 while pending.
	answers []int
	// answered marks a tool message linked to an earlier call entry.
	answered bool
}

type aside struct {
	after int
	text  string
}

// callAt locates a tool call by entry index and call index.
type callAt struct {
	entry, call int
}

// newest keys the latest successful tool call per reply and tool name.
type newest struct {
	reply int
	tool  string
}

type transcript struct {
	entries   []entry
	asides    []aside
	text      strings.Builder
	reasoning strings.Builder
	// approvals lists pending approval prompts, oldest first.
	approvals []*agentv1.Approval
	questions *agentv1.Questions
	state     *agentv1.State
	busy      bool
	// turn is the ID of the turn running now as the session named it, empty when idle or before the turn started, so a stop reaches
	// only the reply the window showed.
	turn string
	// latency (seconds/call) and rate (tokens/s) come from the last finished reply (0 until known).
	latency, rate float64
	// progress maps active tool call IDs to their latest progress updates.
	progress map[string]*agentv1.Progress
	// activity describes non-reply work (e.g., context compaction), or "" when idle.
	activity string
	// queued tracks pending user messages and their wait reason, or nil when empty.
	queued *agentv1.Queue
	// waiting maps tool call IDs to unanswered call sites, oldest first.
	waiting map[string][]callAt
	// latest maps (reply, tool) to the newest successful call site.
	latest map[newest]callAt
	// ids maps stored message IDs to entry indices for fast updates.
	ids map[int64][]int
	// replyFrom is the entry index of the user message starting the latest reply.
	replyFrom int
	// changed, added, moved, and cut track incremental redraw state; cut invalidates the markdown cache on the next full draw.
	changed map[int]bool
	added   bool
	moved   bool
	cut     bool
}

// row is a rendered transcript line with its optional fold key and box-edge flag for blank-row spacing.
type row struct {
	text string
	fold string
	edge bool
	// lead is how many cells the row opens with that are margin rather than text: its indentation and the mark column.
	lead int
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
		// Preserve pace metrics across idle updates when the new state omits them.
		if !t.busy {
			t.latency = cmp.Or(t.state.GetLatency(), t.latency)
			t.rate = cmp.Or(t.state.GetTokensPerSecond(), t.rate)
		}
	case *agentv1.WatchResponse_Notice:
		t.add(entry{notice: event.Notice})
	case *agentv1.WatchResponse_Stopped:
		t.add(entry{notice: event.Stopped.GetNotice()})
	case *agentv1.WatchResponse_TurnStarted:
		t.turn = event.TurnStarted.GetTurnId()
	case *agentv1.WatchResponse_Turn:
		// A summary or the next turn's setup that runs after it is stopped without naming a turn.
		if event.Turn.GetTurnId() == t.turn {
			t.turn = ""
		}
	case *agentv1.WatchResponse_Busy:
		was := t.busy
		if t.busy = event.Busy; !t.busy {
			t.settle()
			t.progress, t.activity, t.turn = nil, "", ""
		}
		if was != t.busy {
			// Redraw the latest reply's tool calls and last entry to update status and closing summary (summary.go).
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
		// Update an existing message (e.g., retracted in a chat app).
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

// running reports whether a reply is actively running without waiting on an approval or question.
func (t *transcript) running() bool {
	return t.busy && len(t.approvals) == 0 && t.questions == nil
}

// add appends an entry, updates reply numbering, and links tool calls with their results.
func (t *transcript) add(e entry) {
	i := len(t.entries)
	if i > 0 {
		e.reply = t.entries[i-1].reply
	}
	if e.message.GetRole() == sessionsv1.Role_ROLE_USER {
		// Redraw the prior reply's tool calls when a new user message arrives mid-reply.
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
	// Touch the previous entry so its turn-closing summary line updates (summary.go).
	if i > 0 {
		t.touch(i - 1)
	}
}

// lead records at as the latest successful call for its tool in its reply, redrawing any superseded call.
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

// last returns the reply index of the final entry.
func (t *transcript) last() int {
	if len(t.entries) == 0 {
		return 0
	}
	return t.entries[len(t.entries)-1].reply
}

// index rebuilds reply numbers, tool links, and message ID indices after in-place entry edits.
func (t *transcript) index() {
	entries := t.entries
	t.entries, t.waiting, t.latest, t.ids, t.replyFrom = make([]entry, 0, len(entries)), nil, nil, nil, 0
	for _, e := range entries {
		t.add(entry{message: e.message, notice: e.notice})
	}
	t.changed, t.added, t.moved = nil, false, true
}

// touch marks entry i for redraw.
func (t *transcript) touch(i int) {
	if t.changed == nil {
		t.changed = map[int]bool{}
	}
	t.changed[i] = true
}

// touchFrom marks all entries with tool calls at or after index from for redraw.
func (t *transcript) touchFrom(from int) {
	for i := from; i < len(t.entries); i++ {
		if len(t.entries[i].answers) > 0 {
			t.touch(i)
		}
	}
}

// touchWaiting marks all entries with pending tool calls for redraw.
func (t *transcript) touchWaiting() {
	for _, calls := range t.waiting {
		for _, at := range calls {
			t.touch(at.entry)
		}
	}
}

// replay resets transcript entries before a stream replay while preserving busy, activity, progress, and state until the snapshot completes (I3).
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

// conversed reports whether the transcript contains any user, assistant, or tool messages.
func (t *transcript) conversed() bool {
	for _, e := range t.entries {
		switch e.message.GetRole() {
		case sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
			return true
		}
	}
	return false
}
