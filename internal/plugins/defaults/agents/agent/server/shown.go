package server

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/gateway/silence"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// showing is what a run's watchers are shown beyond the events it publishes as they are. Guarded by r.mu.
type showing struct {
	// Task list the transcript holds, nil when the agent wrote none.
	todos *agentv1.Todos
	// Tool definitions, which mark the tools whose result is the session's task list (tools.Def.Tasks).
	defs *tools.Registry
	// Reply text streamed so far in a session whose reply may be a silence marker, and how many bytes of it watchers were sent.
	written strings.Builder
	sent    int
}

// presented returns the event watchers receive in place of event, or nil when they receive nothing for it yet. In a Bot Session a
// reply may be a silence marker, which is never shown: streamed text is held back while it could still become one, and a finished
// reply is sent as what it delivers. Requires r.mu.
func (r *run) presented(event *agentv1.WatchResponse) *agentv1.WatchResponse {
	if r.title != sessions.BotChat {
		return event
	}
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Delta:
		return r.showing.streamed(event, e.Delta)
	case *agentv1.WatchResponse_Busy:
		if !e.Busy {
			r.showing.restart()
		}
	case *agentv1.WatchResponse_Message:
		if e.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			r.showing.restart()
		}
		if spoken := spokenMessage(e.Message); spoken != e.Message {
			return &agentv1.WatchResponse{Sequence: event.GetSequence(), Event: &agentv1.WatchResponse_Message{Message: spoken}}
		}
	case *agentv1.WatchResponse_Changed:
		if spoken := spokenMessage(e.Changed); spoken != e.Changed {
			return &agentv1.WatchResponse{Sequence: event.GetSequence(), Event: &agentv1.WatchResponse_Changed{Changed: spoken}}
		}
	}
	return event
}

// restart forgets the reply text held back so far.
func (s *showing) restart() {
	s.written.Reset()
	s.sent = 0
}

// streamed returns the delta watchers receive for delta: its reasoning, and the part of the reply text that can no longer turn out
// to be a silence marker. It returns nil when nothing of it can be sent yet.
func (s *showing) streamed(event *agentv1.WatchResponse, delta *agentv1.Delta) *agentv1.WatchResponse {
	if delta.GetRestart() {
		s.restart()
		return event
	}
	if delta.GetText() == "" {
		return event
	}
	s.written.WriteString(delta.GetText())
	text := ""
	if safe := silence.Speakable(s.written.String()); len(safe) > s.sent {
		text, s.sent = safe[s.sent:], len(safe)
	}
	if text == delta.GetText() {
		return event
	}
	if text == "" && delta.GetReasoning() == "" {
		return nil
	}
	return &agentv1.WatchResponse{Sequence: event.GetSequence(),
		Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Text: text, Reasoning: delta.GetReasoning()}}}
}

// spokenMessage returns message as a Bot Session's watchers see it. A finished reply that is a bare silence marker is sent without
// text and hidden, and one that closes with a marker is sent without it. The stored row keeps the model's words. A failed reply is
// sent whole, so its explanation is never swallowed.
func spokenMessage(message *sessionsv1.Message) *sessionsv1.Message {
	if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || message.GetFailed() || len(message.GetToolCalls()) > 0 {
		return message
	}
	text := silence.Spoken(message.GetText())
	if text == message.GetText() {
		return message
	}
	spoken := proto.CloneOf(message)
	spoken.Text = text
	if text == "" {
		spoken.Display = "hidden"
	}
	return spoken
}

// spokenTo returns deliver for a session followed from the store, sending a Bot Session's finished replies as they deliver.
func spokenTo(session *sessionsv1.Session, deliver func(*agentv1.WatchResponse) error) func(*agentv1.WatchResponse) error {
	if session.GetTitle() != sessions.BotChat {
		return deliver
	}
	return func(event *agentv1.WatchResponse) error {
		switch e := event.GetEvent().(type) {
		case *agentv1.WatchResponse_Message:
			if spoken := spokenMessage(e.Message); spoken != e.Message {
				event = &agentv1.WatchResponse{Sequence: event.GetSequence(), Event: &agentv1.WatchResponse_Message{Message: spoken}}
			}
		case *agentv1.WatchResponse_Changed:
			if spoken := spokenMessage(e.Changed); spoken != e.Changed {
				event = &agentv1.WatchResponse{Sequence: event.GetSequence(), Event: &agentv1.WatchResponse_Changed{Changed: spoken}}
			}
		}
		return deliver(event)
	}
}

// opens returns the opening events of a stream as its watchers see them: in a Bot Session, finished replies as they deliver and the
// running reply without text that may still become a silence marker. It also adds the session's task list. Requires r.mu.
func (r *run) opens(pending []*agentv1.WatchResponse, messages []*sessionsv1.Message) []*agentv1.WatchResponse {
	if r.title == sessions.BotChat {
		for i, event := range pending {
			switch e := event.GetEvent().(type) {
			case *agentv1.WatchResponse_Message:
				if spoken := spokenMessage(e.Message); spoken != e.Message {
					replaced := messageEvent(spoken)
					replaced.Sequence = event.GetSequence()
					pending[i] = replaced
				}
			case *agentv1.WatchResponse_Delta:
				replaced := deltaEvent(silence.Speakable(e.Delta.GetText()), e.Delta.GetReasoning())
				replaced.Sequence = event.GetSequence()
				pending[i] = replaced
			case *agentv1.WatchResponse_Changed:
				if spoken := spokenMessage(e.Changed); spoken != e.Changed {
					pending[i] = &agentv1.WatchResponse{Sequence: event.GetSequence(),
						Event: &agentv1.WatchResponse_Changed{Changed: spoken}}
				}
			}
		}
	}
	// The transcript is read for the list as well, so one written before this process ran the session or during a muted reply is found.
	r.showing.todos = newerTodos(r.showing.todos, todosOf(r.showing.defs, messages))
	if r.showing.todos != nil {
		pending = append(pending, todosEvent(r.showing.todos))
	}
	return pending
}

// newerTodos returns listed unless held is a later revision of the list than the messages just read can know about.
func newerTodos(held, listed *agentv1.Todos) *agentv1.Todos {
	if listed == nil || held != nil && held.GetRevision() > listed.GetRevision() {
		return held
	}
	return listed
}

// entailed returns the events a published event brings with it: the finding on a tool's output and the task list a tool wrote.
// Requires r.mu.
func (r *run) entailed(event *agentv1.WatchResponse) []*agentv1.WatchResponse {
	message := event.GetMessage()
	if message.GetRole() != sessionsv1.Role_ROLE_TOOL {
		return nil
	}
	var out []*agentv1.WatchResponse
	if risk := riskOf(message); risk != nil {
		out = append(out, &agentv1.WatchResponse{Event: &agentv1.WatchResponse_ToolRisk{ToolRisk: risk}})
	}
	if listed := todosIn(r.showing.defs, message); listed != nil && (r.showing.todos == nil || listed.GetRevision() >= r.showing.todos.GetRevision()) {
		r.showing.todos = listed
		out = append(out, todosEvent(listed))
	}
	return out
}

// relist takes listed as the task list the transcript holds after part of it was taken back, and tells watchers when it differs from
// the one they have. A transcript left without a list sends an empty one. Requires r.mu.
func (r *run) relist(listed *agentv1.Todos, read bool) {
	if !read || proto.Equal(listed, r.showing.todos) {
		return
	}
	r.showing.todos = listed
	if listed == nil {
		listed = &agentv1.Todos{}
	}
	r.publish(todosEvent(listed))
}

// todosStored reads the task list the stored transcript of id holds, following the sessions compaction continued it from. It
// reports false when the transcript could not be read.
func (a *Agent) todosStored(ctx context.Context, store sessions.Store, id string) (*agentv1.Todos, bool) {
	lineage, err := store.ResumeLineage(ctx, id)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not read the session lineage for its task list")
		return nil, false
	}
	whole, err := a.lineageWhole(ctx, store, id, lineage)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not read the session lineage for its task list")
		return nil, false
	}
	messages, err := store.Conversation(ctx, id, sessions.Display, whole)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not read the session transcript for its task list")
		return nil, false
	}
	return todosOf(a.tools, messages), true
}

// Todos returns the task list of session id as the agent last wrote it, or nil when it wrote none. A session running here answers
// from what its watchers were last told. Any other session is read from its stored transcript.
func (a *Agent) Todos(ctx context.Context, id string) (*agentv1.Todos, error) {
	if r := a.serving(ctx, id); r != nil {
		id = r.sessionID()
		r.mu.Lock()
		listed := r.showing.todos
		r.mu.Unlock()
		if listed != nil {
			return listed, nil
		}
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	listed, read := a.todosStored(ctx, store, id)
	if !read {
		return nil, connect.NewError(connect.CodeUnavailable, "The session's transcript could not be read for its task list. Try again.")
	}
	return listed, nil
}

// relisted returns the event that tells a watcher which task list messages hold when it differs from held, and that list. A
// transcript without a list answers with an empty one once.
func relisted(defs *tools.Registry, held *agentv1.Todos, messages []*sessionsv1.Message) (*agentv1.WatchResponse, *agentv1.Todos) {
	listed := todosOf(defs, messages)
	if proto.Equal(listed, held) {
		return nil, held
	}
	if listed == nil {
		return todosEvent(&agentv1.Todos{}), nil
	}
	return todosEvent(listed), listed
}

func todosEvent(listed *agentv1.Todos) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Todos{Todos: listed}}
}

// riskOf returns the finding to show on a tool result whose output matched a threat pattern, or nil when it matched none.
func riskOf(result *sessionsv1.Message) *agentv1.ToolRisk {
	found := result.GetInjections()
	if len(found) == 0 {
		return nil
	}
	risk := &agentv1.ToolRisk{ToolCallId: result.GetToolCallId(), Name: result.GetToolName(), Risk: "high"}
	for _, each := range found {
		for _, threat := range each.GetThreats() {
			if !slices.Contains(risk.Findings, threat) {
				risk.Findings = append(risk.Findings, threat)
			}
		}
		risk.Redacted = risk.Redacted || each.GetDid() == prompt.DidRemove
	}
	return risk
}

// todoChars is the largest tool result read as a task list.
const todoChars = 512_000

// todoStatuses are the statuses a task list item may carry.
var todoStatuses = []string{"pending", "in_progress", "completed", "cancelled"}

// todosOf returns the task list the newest task-list tool result in messages holds, or nil when none holds one.
func todosOf(defs *tools.Registry, messages []*sessionsv1.Message) *agentv1.Todos {
	for _, message := range slices.Backward(messages) {
		if listed := todosIn(defs, message); listed != nil {
			return listed
		}
	}
	return nil
}

// todosIn reads a task list from a tool result. A task list is the result of a tool whose definition marks it as the session's task
// list, a JSON object with a todos array whose items each carry an ID and a known status, written at revision 1 or later. Any other
// result returns nil, as does a list that was never written to (revision 0).
func todosIn(defs *tools.Registry, result *sessionsv1.Message) *agentv1.Todos {
	text := result.GetText()
	if result.GetRole() != sessionsv1.Role_ROLE_TOOL || result.GetFailed() || len(text) > todoChars || !strings.Contains(text, `"todos"`) ||
		!listsTasks(defs, result.GetToolName()) {
		return nil
	}
	var list struct {
		Todos *[]struct {
			ID      string `json:"id"`
			Content string `json:"content"`
			Status  string `json:"status"`
			Parent  string `json:"parent"`
		} `json:"todos"`
		Revision json.RawMessage `json:"revision"`
	}
	// The result may carry a note after its JSON, so only the leading value is read.
	if json.NewDecoder(strings.NewReader(text)).Decode(&list) != nil || list.Todos == nil {
		return nil
	}
	revision := 1
	if len(list.Revision) > 0 {
		if number, err := strconv.ParseFloat(strings.Trim(string(list.Revision), `"`), 64); err == nil {
			revision = int(number)
		}
	}
	if revision <= 0 {
		return nil
	}
	out := &agentv1.Todos{Revision: int32(revision), Todos: make([]*agentv1.Todo, 0, len(*list.Todos))}
	for _, item := range *list.Todos {
		if item.ID == "" || !slices.Contains(todoStatuses, item.Status) {
			return nil
		}
		out.Todos = append(out.Todos, &agentv1.Todo{Id: item.ID, Content: item.Content, Status: item.Status, Parent: item.Parent})
	}
	return out
}

// listsTasks reports whether the tool named name returns the session's whole task list. A run built without tool definitions knows
// of no such tool.
func listsTasks(defs *tools.Registry, name string) bool {
	if defs == nil || name == "" {
		return false
	}
	def, ok := defs.Def(name)
	return ok && def.Tasks
}

// Limits on what a live event carries of one tool call. The whole arguments and result stay in the stored transcript.
const (
	// eventChars is the most bytes of arguments or of a result an event carries untouched.
	eventChars = 64 * 1024
	// eventArgument is the most bytes kept of one argument when the arguments are cut down, and eventArguments how many are kept.
	eventArgument  = 4096
	eventArguments = 64
	// eventName is the most bytes kept of an argument's name.
	eventName = 256
)

// boundedMessage returns message as a live event carries it: tool call arguments, tool results and their typed results larger than
// eventChars are cut down, so one huge call cannot stall every watcher of the session. A message within the limits is returned as it
// is.
func boundedMessage(message *sessionsv1.Message) *sessionsv1.Message {
	var bounded *sessionsv1.Message
	edit := func() *sessionsv1.Message {
		if bounded == nil {
			bounded = proto.CloneOf(message)
		}
		return bounded
	}
	for i, call := range message.GetToolCalls() {
		if len(call.GetArguments()) > eventChars {
			edit().ToolCalls[i].Arguments = boundedArguments(call.GetArguments())
		}
		if len(call.GetShown()) > eventChars {
			edit().ToolCalls[i].Shown = boundedArguments(call.GetShown())
		}
	}
	if text := message.GetText(); message.GetRole() == sessionsv1.Role_ROLE_TOOL && len(text) > eventChars {
		cut := edit()
		cut.Text = boundedResult(text, message.GetFailed())
		// A result the store already cut for reading keeps the store's counts of the whole text.
		if !message.GetTruncated() {
			cut.Truncated, cut.ContentBytes, cut.ContentChars = true, int64(len(text)), int64(utf8.RuneCountInString(text))
		}
	}
	// A typed result too large for an event keeps what places it and says it was cut, and Expand returns the whole one.
	if result := message.GetResult(); result != nil {
		if kept := tools.BoundedResult(result, eventChars); kept != result {
			edit().Result = kept
		}
	}
	if bounded == nil {
		return message
	}
	return bounded
}

// boundedArguments cuts oversized tool call arguments down to their first arguments, in the order the model wrote them, each
// shortened, so short ones such as a path or a command still reach an editor that locates the call by them even when another argument
// holds a whole file. The kept arguments stay within half the limit as encoded JSON.
func boundedArguments(arguments string) string {
	decoder := json.NewDecoder(strings.NewReader(arguments))
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return boundedResult(arguments, false)
	}
	var out strings.Builder
	out.WriteByte('{')
	kept, remaining := 0, eventChars/2
	for decoder.More() && remaining > 0 && kept < eventArguments {
		token, err := decoder.Token()
		name, isName := token.(string)
		var raw json.RawMessage
		if err != nil || !isName || decoder.Decode(&raw) != nil {
			break
		}
		// A string argument is kept as its text, any other value as its JSON.
		value := string(raw)
		var text string
		if json.Unmarshal(raw, &text) == nil {
			value = text
		}
		name, value = wholeRunes(name, eventName), wholeRunes(value, min(eventArgument, remaining))
		key, keyErr := json.Marshal(name)
		shown, valueErr := json.Marshal(value)
		if keyErr != nil || valueErr != nil {
			break
		}
		if kept > 0 {
			out.WriteByte(',')
		}
		out.Write(key)
		out.WriteByte(':')
		out.Write(shown)
		kept++
		remaining -= len(key) + len(shown) + 2
	}
	out.WriteByte('}')
	return out.String()
}

// boundedResult cuts an oversized tool result down to its first half limit, as a JSON object that says it was cut. An error keeps
// the key readers of a failed result look for.
func boundedResult(text string, failed bool) string {
	key := `{"output":`
	if failed {
		key = `{"error":`
	}
	kept, err := json.Marshal(wholeRunes(text, eventChars/2))
	if err != nil {
		return `{"truncated":true}`
	}
	return key + string(kept) + `,"truncated":true}`
}

// wholeRunes returns at most limit bytes from the start of text, never ending inside a character.
func wholeRunes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}
