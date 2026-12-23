package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Card is a display-only card posted into a conversation with PostCard. It never starts an agent reply; the model only learns that the
// extension posted a card.
type Card struct {
	// Session or Place (a chat target as in PlatformAct) to post into; with neither, the session the current call serves.
	Session, Place string
	// ID makes an unchanged retry a duplicate (1 to 64 letters, digits, dashes, or underscores); icebath picks one when empty.
	ID string
	// Text of the card, 1 to 2000 characters.
	Text string
	// Directive optionally names how clients draw the card, with up to 16 string attributes.
	Directive string
	Attrs     map[string]string
}

// CardResult reports what PostCard did. Error holds a refusal code when OK is false: consent_required, invalid_target, no_conversation,
// unavailable, invalid_card, rate_limited, card_conflict, group_not_allowed, refused, post_failed, timeout, or cancelled.
type CardResult struct {
	OK bool
	ID string
	// Status is "queued" for a new card or "duplicate" for an unchanged retry of one already posted.
	Status        string
	Error, Detail string
	// Certain is false when the card may have landed despite the error: retry with the same ID and text, which is answered as a duplicate
	// if it did, and never fall back to another kind of message.
	Certain bool
}

// PostCard posts a display-only card into a conversation of the extension's profile (requires the cards request grant). It never returns
// an error: every outcome is in the result.
//
//	result := host.PostCard(ctx, extensionsdk.Card{ID: "build-1234", Text: "Build 1234 passed in 4m 12s.", Directive: "build",
//		Attrs: map[string]string{"status": "passed"}})
//	if !result.OK && result.Certain {
//		host.Log(extensionsdk.LevelWarn, "Build card refused: "+result.Error)
//	}
func (h *host) PostCard(ctx context.Context, card Card) CardResult {
	request := &protocolv1.PostCard{Session: card.Session, Place: card.Place, Id: card.ID, Text: card.Text}
	if card.Directive != "" {
		request.Directive = &protocolv1.CardDirective{Name: card.Directive, Attrs: card.Attrs}
	}
	var out protocolv1.CardPosted
	if err := h.request(ctx, request, &out); err != nil {
		return CardResult{Error: failureCode(ctx, err), Detail: err.Error(), Certain: certainAfter(ctx, err)}
	}
	return CardResult{OK: out.GetOk(), ID: out.GetId(), Status: out.GetStatus(), Error: out.GetError(), Detail: out.GetDetail(),
		Certain: out.GetOk() || out.GetCertain()}
}

// failureCode maps a request error to a refusal code.
func failureCode(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		return "cancelled"
	case Denied(err):
		return "consent_required"
	case Unavailable(err), Unknown(err):
		return "unavailable"
	case Limited(err):
		return "rate_limited"
	}
	return "post_failed"
}

// certainAfter reports whether a failed request certainly did nothing: a refusal is certain, a timeout or broken connection is not.
func certainAfter(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return false
	}
	_, coded := errors.AsType[*wire.Error](err)
	return coded
}

// PostedMessage is a message PostMessage posted into the current conversation. Operations on it run in order: an edit waits for the post or
// edit before it, so a slow post never leaves an orphan message behind the handle.
type PostedMessage struct {
	host *host
	mu   sync.Mutex
	// handle is empty when the post was refused.
	handle string
	last   MessageResult
}

// MessageResult reports the last operation on a PostedMessage. Error holds a refusal code when OK is false: no_conversation, unavailable,
// invalid_message, unknown_handle, send_failed, timeout, or cancelled.
type MessageResult struct {
	OK bool
	// ID of the message in its chat.
	ID string
	// Edited is true when the text was replaced in place; Fallback is true when the chat could not edit, so a new message was posted and
	// the handle follows it.
	Edited, Fallback bool
	Error, Detail    string
}

// PostMessage posts text into the conversation of the session the current call serves (a tool call, hook, or command run for a session).
// It never returns an error: a refused post returns a PostedMessage whose Result says why and whose edits are refused the same way.
//
//	status := host.PostMessage(ctx, "Indexing the repository...")
//	for done := range progress {
//		status.Edit(ctx, fmt.Sprintf("Indexing the repository: %d%%", done))
//	}
//	status.Edit(ctx, "Indexed the repository.")
func (h *host) PostMessage(ctx context.Context, text string) *PostedMessage {
	m := &PostedMessage{host: h}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out protocolv1.MessagePosted
	if err := h.request(ctx, &protocolv1.PostMessage{Text: text}, &out); err != nil {
		m.last = MessageResult{Error: failureCode(ctx, err), Detail: err.Error()}
		if m.last.Error == "post_failed" {
			m.last.Error = "send_failed"
		}
		return m
	}
	m.handle = out.GetHandle()
	m.last = messageResult(&out)
	return m
}

// messageResult converts a MessagePosted reply.
func messageResult(out *protocolv1.MessagePosted) MessageResult {
	return MessageResult{OK: out.GetOk(), ID: out.GetMessage(), Edited: out.GetEdited(), Fallback: out.GetFallback(), Error: out.GetError(),
		Detail: out.GetDetail()}
}

// Result returns the outcome of the message's last operation.
func (m *PostedMessage) Result() MessageResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last
}

// ID returns the message's id in its chat, which follows a reposted message after a fallback.
func (m *PostedMessage) ID() string { return m.Result().ID }

// Edit replaces the message's text, or posts it anew where the chat cannot edit. It waits for the operation before it.
func (m *PostedMessage) Edit(ctx context.Context, text string) MessageResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.handle == "" {
		return MessageResult{Error: m.last.Error, Detail: m.last.Detail}
	}
	var out protocolv1.MessagePosted
	if err := m.host.request(ctx, &protocolv1.EditMessage{Handle: m.handle, Text: text}, &out); err != nil {
		result := MessageResult{ID: m.last.ID, Error: failureCode(ctx, err), Detail: err.Error()}
		if result.Error == "post_failed" {
			result.Error = "send_failed"
		}
		return result
	}
	m.last = messageResult(&out)
	return m.last
}

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// eventSegments matches an event name: dot-separated segments of letters, digits, dashes, and underscores. It is compiled on first use.
var eventSegments = lazyRegexp(`^[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$`)

// eventPayload checks an event name and converts its payload.
func eventPayload(event string, payload map[string]any) (*structpb.Struct, error) {
	if len(event) > 128 || !eventSegments().MatchString(event) {
		return nil, fmt.Errorf("event %q must be dot-separated segments of letters, digits, dashes, and underscores", event)
	}
	if payload == nil {
		return &structpb.Struct{Fields: map[string]*structpb.Value{}}, nil
	}
	return structOf(payload)
}

// EmitToSession pushes the event <extension>.<event> to the clients watching sessionID (the session the current call serves when empty),
// on that session's event stream so a reconnecting client replays it. It reports whether a live client took it.
//
//	host.EmitToSession(ctx, call.SessionID, "index.progress", map[string]any{"done": 40, "total": 120})
func (h *host) EmitToSession(ctx context.Context, sessionID, event string, payload map[string]any) (bool, error) {
	body, err := eventPayload(event, payload)
	if err != nil {
		return false, err
	}
	var out protocolv1.Found
	err = h.request(ctx, &protocolv1.SessionEvent{Session: sessionID, Event: event, Payload: body}, &out)
	return out.GetOn(), err
}

// Broadcast pushes the event <extension>.<event> to every client connected to icebath for the extension's profile, and returns how many
// took it. Delivery never waits for a slow client.
//
//	host.Broadcast(ctx, "feed.updated", map[string]any{"count": 3})
func (h *host) Broadcast(ctx context.Context, event string, payload map[string]any) (int, error) {
	body, err := eventPayload(event, payload)
	if err != nil {
		return 0, err
	}
	var out protocolv1.Count
	err = h.request(ctx, &protocolv1.BroadcastEvent{Event: event, Payload: body}, &out)
	return int(out.GetCount()), err
}

// Method registers a method that apps connected to icebath call by name through the agent service (requires the methods kind grant). The
// name is lowercase words joined by dots, dashes, or underscores, and the extension name namespaces it.
//
//	host.Register(extensionsdk.Method{Name: "feeds.list", About: "Lists the subscribed feeds.",
//		Handler: func(ctx context.Context, call extensionsdk.MethodCall) (any, error) { return feeds(), nil }})
type Method struct {
	Name    string
	About   string
	Handler func(ctx context.Context, call MethodCall) (any, error)
}

// MethodCall carries the arguments of a method call and the session it acts in, if any.
type MethodCall struct {
	SessionID string
	Params    map[string]any
}

func (m Method) bind() (*binding, error) {
	name, err := named("method", "a name", m.Name)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.About) == "" {
		return nil, fmt.Errorf("method %s needs a sentence that says what it does", name)
	}
	if m.Handler == nil {
		return nil, fmt.Errorf("method %s is missing a handler", name)
	}
	return &binding{noun: "method", key: name, spec: &agentv1.Method{About: m.About},
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			asked, ok := request.(*agentv1.MethodCall)
			if !ok {
				return nil, unserved("method", name, request)
			}
			result, err := m.Handler(ctx, MethodCall{SessionID: asked.GetSessionId(), Params: asked.GetParams().AsMap()})
			if err != nil {
				return nil, err
			}
			value, err := valueOf(result)
			if err != nil {
				return nil, fmt.Errorf("method %s returned a value that is not JSON: %w", name, err)
			}
			return &agentv1.MethodResult{Result: value}, nil
		}}, nil
}

// Choice is one option of AskChoice: Value is returned when picked, Label is shown (Value when empty), and Description follows the label.
type Choice struct {
	Value, Label, Description string
}

// AskChoice asks the user watching sessionID to pick one of choices, through the same prompt the agent's own questions use: buttons in chat
// apps that have them, a numbered list elsewhere (requires the questions request grant). It returns the picked choice's value, or false
// when the user cancels, answers with something else, or the timeout passes. A typed value or label in any case also picks that choice.
//
//	env, ok, err := host.AskChoice(ctx, call.SessionID, "Deploy to which environment?", []extensionsdk.Choice{
//		{Value: "stage", Label: "Staging"}, {Value: "prod", Label: "Production", Description: "customers see it"}}, 0)
func (h *host) AskChoice(ctx context.Context, sessionID, question string, choices []Choice, timeout time.Duration) (string, bool, error) {
	if len(choices) == 0 {
		return "", false, errors.New("at least one choice is required")
	}
	shown := make([]string, len(choices))
	for i, choice := range choices {
		label := strings.TrimSpace(choice.Label)
		if label == "" {
			label = choice.Value
		}
		shown[i] = label
		if description := strings.TrimSpace(choice.Description); description != "" {
			shown[i] = label + " — " + description
		}
	}
	answers, err := h.AskUser(ctx, sessionID, []Question{{ID: "choice", Text: question, Choices: shown}}, timeout)
	if err != nil || answers.Outcome != Submitted || len(answers.Values["choice"]) == 0 {
		return "", false, err
	}
	typed := strings.ToLower(strings.TrimSpace(answers.Values["choice"][0]))
	for i, choice := range choices {
		label := strings.TrimSpace(choice.Label)
		if label == "" {
			label = choice.Value
		}
		if typed != "" && (typed == strings.ToLower(shown[i]) || typed == strings.ToLower(label) || typed == strings.ToLower(choice.Value)) {
			return choice.Value, true, nil
		}
	}
	return "", false, nil
}

// JobSpec describes a scheduled job for EnsureJob.
type JobSpec struct {
	// Name the job is found by again; no leading or trailing spaces.
	Name, Prompt string
	// Schedule in any form the job scheduler accepts ("every 2h", "0 9 * * *", "30m").
	Schedule string
	// Repeat is the number of runs before the job ends, or 0 to repeat without end.
	Repeat int
	// Deliver names where the output goes, empty for the scheduler's default.
	Deliver  string
	Toolsets []string
}

// NamedJob is a job as the job scheduler stores it.
type NamedJob struct {
	ID, Name, Prompt, Schedule string
	Enabled                    bool
	Deliver                    string
	Repeat                     int
	Toolsets                   []string
	// Created is true when EnsureJob created the job.
	Created bool
}

// EnsureJob returns the scheduled job named exactly spec.Name, creating and scheduling it when none exists (requires the jobs request
// grant). An existing job is returned as stored: its prompt and schedule are not changed. Two jobs with the name fail and create nothing.
// Check JobSchedulingAllowed first when deferring a follow-up job from inside a scheduled run.
//
//	job, err := host.EnsureJob(ctx, extensionsdk.JobSpec{Name: "nightly-digest", Prompt: "Summarize today's feed items.",
//		Schedule: "0 21 * * *"})
func (h *host) EnsureJob(ctx context.Context, spec JobSpec) (NamedJob, error) {
	var out protocolv1.ScheduledJob
	err := h.request(ctx, &protocolv1.EnsureJob{Name: spec.Name, Prompt: spec.Prompt, Schedule: spec.Schedule, Repeat: count(spec.Repeat),
		Deliver: spec.Deliver, Toolsets: spec.Toolsets}, &out)
	return NamedJob{ID: out.GetId(), Name: out.GetName(), Prompt: out.GetPrompt(), Schedule: out.GetSchedule(), Enabled: out.GetEnabled(),
		Deliver: out.GetDeliver(), Repeat: int(out.GetRepeat()), Toolsets: out.GetToolsets(), Created: out.GetCreated()}, err
}

// JobDeliveries returns the chat apps a job's output is delivered to right now, lower-cased and in order (requires the jobs request
// grant). With job empty it answers for the scheduled run the current call serves, from that run's own delivery settings. found is false
// when there is no such job or run; an empty list with found true means the job delivers nowhere.
func (h *host) JobDeliveries(ctx context.Context, job string) (apps []string, found bool, err error) {
	var out protocolv1.JobDelivered
	err = h.request(ctx, &protocolv1.JobDeliveries{Job: job}, &out)
	return out.GetApps(), out.GetFound(), err
}

// JobSchedulingAllowed reports whether the profile lets a scheduled run schedule jobs itself (requires the jobs request grant).
func (h *host) JobSchedulingAllowed(ctx context.Context) (bool, error) {
	var out protocolv1.Found
	err := h.request(ctx, &protocolv1.JobScheduling{}, &out)
	return out.GetOn(), err
}

// IdleRun describes one run of an idle task.
type IdleRun struct {
	Name string
	// Idle is how long the profile has been without session activity.
	Idle time.Duration
	// Last is the previous run's time, zero on a first run.
	Last time.Time
	// Runs counts the runs recorded before this one.
	Runs int
}

// IdleTask registers a background job over the extension's own state that icebath runs while the profile has been idle, at most once
// per Every (floored to one hour) and only after Idle without session activity (two hours when zero). The first run waits one interval
// unless Immediate is set. Keep a run short and safe to repeat. /extensions idle and ExtensionService.IdleTasks report the summary
// it returns.
//
//	host.Register(extensionsdk.IdleTask{Name: "compact-index", About: "Compacts the search index.", Every: 24 * time.Hour,
//		Run: func(ctx context.Context, run extensionsdk.IdleRun) (string, error) { return compact(ctx) }})
type IdleTask struct {
	Name, About string
	Every, Idle time.Duration
	Immediate   bool
	Run         func(ctx context.Context, run IdleRun) (string, error)
}

// idleTaskName matches an idle task name, compiled on first use.
var idleTaskName = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func (t IdleTask) bind() (*binding, error) {
	name, err := named("idle task", "a name", t.Name)
	if err != nil {
		return nil, err
	}
	switch {
	case !idleTaskName().MatchString(name):
		return nil, fmt.Errorf("idle task %q must be a lowercase letter or digit followed by up to 63 lowercase letters, digits, dashes, or "+
			"underscores", name)
	case t.Run == nil:
		return nil, fmt.Errorf("idle task %s is missing a run function", name)
	case t.Every <= 0:
		return nil, fmt.Errorf("idle task %s needs an interval", name)
	case t.Idle < 0:
		return nil, fmt.Errorf("idle task %s cannot have a negative idle delay", name)
	}
	spec := &protocolv1.IdleTask{About: t.About, Every: durationpb.New(t.Every), Immediate: t.Immediate}
	if t.Idle > 0 {
		spec.Idle = durationpb.New(t.Idle)
	}
	return &binding{noun: "idle task", key: name, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		asked, ok := request.(*protocolv1.IdleTaskRun)
		if !ok {
			return nil, unserved("idle task", name, request)
		}
		run := IdleRun{Name: asked.GetName(), Idle: time.Duration(asked.GetIdleSeconds() * float64(time.Second)), Runs: int(asked.GetRuns())}
		if asked.GetLast() > 0 {
			run.Last = time.Unix(asked.GetLast(), 0)
		}
		summary, err := t.Run(ctx, run)
		return &protocolv1.IdleTaskDone{Summary: summary}, err
	}}, nil
}

// SessionEnv registers environment variables the extension gives the commands of a session, resolved each time a command starts (requires
// the session_env kind grant). Resolve returns values to set and names to remove; names not listed in Names are ignored, and a name
// another extension already holds is refused for this one. Names starting with ICEBATH_ stay icebath's.
//
//	host.Register(extensionsdk.SessionEnv{Key: "pane", Names: []string{"PANE_ID"},
//		Resolve: func(ctx context.Context, session string) (map[string]string, []string, error) {
//			return map[string]string{"PANE_ID": paneOf(session)}, nil, nil
//		}})
type SessionEnv struct {
	Key     string
	Names   []string
	Resolve func(ctx context.Context, session string) (set map[string]string, unset []string, err error)
}

func (s SessionEnv) bind() (*binding, error) {
	key, err := named("session variable set", "a key", s.Key)
	if err != nil {
		return nil, err
	}
	names := variables(s.Names)
	switch {
	case len(names) == 0:
		return nil, fmt.Errorf("session variable set %s names no variables", key)
	case s.Resolve == nil:
		return nil, fmt.Errorf("session variable set %s is missing a resolver", key)
	}
	for _, name := range names {
		if strings.HasPrefix(strings.ToUpper(name), "ICEBATH_") {
			return nil, fmt.Errorf("session variable %s is reserved for icebath", name)
		}
	}
	return &binding{noun: "session variable set", key: key, spec: &protocolv1.SessionEnv{Names: names},
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			asked, ok := request.(*protocolv1.SessionEnvAsk)
			if !ok {
				return nil, unserved("session variable set", key, request)
			}
			set, unset, err := s.Resolve(ctx, asked.GetSession())
			return &protocolv1.SessionEnvValues{Values: set, Unset: unset}, err
		}}, nil
}
