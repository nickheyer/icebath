package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	raftconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/config"
)

// What Raft is told of what an agent does: each thing one event of this shape, handed over in lists of the other
const (
	eventSchema = "raft-activity.v1"
	drainSchema = "raft-activity-drain.v1"
)

// queueLimit is how many events wait for Raft at most, the oldest dropped past that, and drainMost is how many one request gets by
// default. contentLimit is the raft-activity.v1 schema's limit for a tool's input or output in an event: a longer one is cut and the event
// sets its toolInputTruncated, toolOutputTruncated and truncated fields. scalarLimit is the length limit for a name in an event.
const (
	queueLimit   = 500
	drainMost    = 200
	contentLimit = 4096
	scalarLimit  = 120
)

// What a name in an event may be written with
var safe = regexp.MustCompile(`^[a-zA-Z0-9._:@/ -]+$`)

// Everything an event may hold
var allowed = []string{"schema", "eventId", "sessionId", "hookEventName", "status", "occurredAt", "toolName", "toolInput", "toolOutput",
	"toolInputTruncated", "toolOutputTruncated", "truncated", "errorClass", "durationMs"}

// The value when it is a short name of safe characters
func scalar(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || text == "" || len([]rune(text)) > scalarLimit || !safe.MatchString(text) {
		return "", false
	}
	return text, true
}

// Whole milliseconds of a number that is none below zero. false for anything else
func milliseconds(value any) (int64, bool) {
	switch held := value.(type) {
	case int:
		return int64(held), held >= 0
	case int64:
		return held, held >= 0
	case float64:
		switch {
		case math.IsNaN(held) || math.IsInf(held, 0) || held < 0:
			return 0, false
		case held >= math.MaxInt64:
			return math.MaxInt64, true
		}
		return int64(held), true
	}
	return 0, false
}

// capped cuts the text to contentLimit, the schema's limit for a tool's input or output in an event, and reports whether it was cut.
func capped(text string) (string, bool) {
	if runes := []rune(text); len(runes) > contentLimit {
		return string(runes[:contentLimit]), true
	}
	return text, false
}

// JSON with a space after each colon and comma, as Raft shows a tool's input
func spaced(value any) (string, bool) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", false
	}
	out := make([]byte, 0, len(raw)+len(raw)/8)
	quoted, escaped := false, false
	for _, b := range raw {
		out = append(out, b)
		switch {
		case escaped:
			escaped = false
		case quoted && b == '\\':
			escaped = true
		case b == '"':
			quoted = !quoted
		case !quoted && (b == ':' || b == ','):
			out = append(out, ' ')
		}
	}
	return string(out), true
}

// A copy of an event that is well formed, its duration whole and its tool input and output cut to size. What is wrong with one that
// is not
func validated(value any) (map[string]any, error) {
	source, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("activity event must be an object")
	}
	if source["schema"] != eventSchema {
		return nil, errors.New("unsupported activity event schema")
	}
	for _, name := range slices.Sorted(maps.Keys(source)) {
		if !slices.Contains(allowed, name) {
			return nil, fmt.Errorf("activity event field %s is not allowed", name)
		}
	}
	for _, name := range []string{"eventId", "sessionId", "hookEventName", "occurredAt"} {
		if _, ok := scalar(source[name]); !ok {
			return nil, fmt.Errorf("activity event %s must be a safe non-empty string", name)
		}
	}
	if status := source["status"]; status != "ok" && status != "error" {
		return nil, errors.New("activity event status must be ok|error")
	}
	event := make(map[string]any, len(source))
	for name, held := range source {
		if held != nil {
			event[name] = held
		}
	}
	for _, name := range []string{"toolName", "errorClass"} {
		if held, set := event[name]; set {
			if _, ok := scalar(held); !ok {
				return nil, fmt.Errorf("activity event %s must be a safe string", name)
			}
		}
	}
	if held, set := event["durationMs"]; set {
		whole, ok := milliseconds(held)
		if !ok {
			return nil, errors.New("activity event durationMs must be a non-negative number")
		}
		event["durationMs"] = whole
	}
	for _, name := range []string{"truncated", "toolInputTruncated", "toolOutputTruncated"} {
		if held, set := event[name]; set {
			if _, ok := held.(bool); !ok {
				return nil, fmt.Errorf("activity event %s must be a boolean", name)
			}
		}
	}
	for _, name := range []string{"toolInput", "toolOutput"} {
		held, set := event[name]
		if !set {
			continue
		}
		text, ok := held.(string)
		if !ok {
			return nil, fmt.Errorf("activity event %s must be a string", name)
		}
		if cut, was := capped(text); was {
			event[name], event[name+"Truncated"], event["truncated"] = cut, true, true
		}
	}
	return event, nil
}

// What the agent did that Raft has not asked for yet, the oldest first: each event is handed over once at most, and the oldest make
// room when more wait than may
type queue struct {
	mu      sync.Mutex
	limit   int
	events  []map[string]any
	dropped int
}

func (q *queue) push(value any) error {
	event, err := validated(value)
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.events = append(q.events, event)
	if over := len(q.events) - max(q.limit, 1); over > 0 {
		q.events = slices.Clone(q.events[over:])
		q.dropped += over
	}
	return nil
}

// Hands over the oldest events, so many at most, with how many were dropped since the last time
func (q *queue) drain(most int) map[string]any {
	if most == 0 {
		most = drainMost
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	count := min(max(most, 1), len(q.events))
	events := make([]any, count)
	for i, event := range q.events[:count] {
		events[i] = event
	}
	q.events = slices.Clone(q.events[count:])
	dropped := q.dropped
	q.dropped = 0
	return map[string]any{"schema": drainSchema, "events": events, "dropped": dropped}
}

func (q *queue) size() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.events)
}

// What an event says besides which session it is of and what happened
type details struct {
	failed     bool
	tool       string
	input      any
	output     any
	errorClass string
	duration   *int64
}

// The event for something an agent did
func activity(happened, session string, d details) map[string]any {
	if _, ok := scalar(session); !ok {
		session = "unknown"
	}
	event := map[string]any{"schema": eventSchema, "eventId": "icebath-" + uuid.NewString(), "sessionId": session, "hookEventName": happened,
		"status": "ok", "occurredAt": time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")}
	if d.failed {
		event["status"] = "error"
	}
	if name, ok := scalar(d.tool); ok {
		event["toolName"] = name
	}
	if class, ok := scalar(d.errorClass); ok {
		event["errorClass"] = class
	}
	if d.duration != nil && *d.duration >= 0 {
		event["durationMs"] = *d.duration
	}
	for name, held := range map[string]any{"toolInput": d.input, "toolOutput": d.output} {
		var text string
		switch value := held.(type) {
		case nil:
			continue
		case string:
			text = value
		default:
			encoded, ok := spaced(value)
			if !ok {
				continue
			}
			text = encoded
		}
		if text == "" {
			continue
		}
		cut, was := capped(text)
		if event[name] = cut; was {
			event[name+"Truncated"], event["truncated"] = true, true
		}
	}
	return event
}

// What the agent does in the sessions of Raft, kept for the connection of each profile until Raft asks for it: where the events of each
// connected profile wait, and which sessions and turns are Raft's, as its hooks learn watching the sessions of the profiles
type Activity struct {
	mu sync.Mutex
	// The events of each profile that is connected, by profile
	queues map[string]*queue
	// Sessions and turns seen on Raft, so what fires inside them without naming where it runs is known as theirs, and the turns whose
	// start was told already
	sessions, turns, prompted map[string]bool
}

// Has the events of the profile wait in the queue while its connection lasts. The function it gives ends that
func (a *Activity) join(profile string, q *queue) func() {
	a.mu.Lock()
	a.queues[profile] = q
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		if a.queues[profile] == q {
			delete(a.queues, profile)
		}
		a.mu.Unlock()
	}
}

// Whether what fired belongs to Raft: it says so, which makes its session and turn known, or its session or turn is known already
func (a *Activity) ours(platform, session, turn string) bool {
	_, hasSession := scalar(session)
	_, hasTurn := scalar(turn)
	a.mu.Lock()
	defer a.mu.Unlock()
	if platform == raftconfig.Name {
		if hasSession {
			a.sessions[session] = true
		}
		if hasTurn {
			a.turns[turn] = true
		}
		return true
	}
	return hasTurn && a.turns[turn] || hasSession && a.sessions[session]
}

// Forgets a turn that ended, and its session when that closed for good
func (a *Activity) forget(session, turn string, closed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.turns, turn)
	delete(a.prompted, turn)
	if closed {
		delete(a.sessions, session)
	}
}

// Puts an event among those that wait for the profile's connection, when it has one
func (a *Activity) tell(profile string, event map[string]any) {
	a.mu.Lock()
	q := a.queues[profile]
	a.mu.Unlock()
	if q != nil {
		q.push(event)
	}
}

// Watches the sessions of a profile that has Raft turned on: what the agent does in a session of Raft becomes events that wait for
// Raft. The callbacks only take note, so none of them ever holds anything up or blocks a tool
func (a *Activity) Hooks(cfg *config.Config) []hooks.Hook {
	if !on(cfg) {
		return nil
	}
	profile := cfg.Profile()
	watch := func(point string, note func(ctx context.Context, event hooks.Event)) hooks.Hook {
		return hooks.Hook{Point: point, Name: "raft_activity[" + point + "]", Owner: raftconfig.Name,
			Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
				note(ctx, event)
				return nil, nil
			}}
	}
	return []hooks.Hook{
		watch(hooks.SessionStart, func(_ context.Context, event hooks.Event) {
			if e, ok := event.(hooks.SessionStarted); ok && a.ours(e.Platform, e.Session, "") {
				a.tell(profile, activity("SessionStart", e.Session, details{}))
			}
		}),
		// The start of a turn is told once, however often its prompt is built
		watch(hooks.PreLLMCall, func(_ context.Context, event hooks.Event) {
			e, ok := event.(hooks.Prompt)
			if !ok || !a.ours(e.Platform, e.Session, e.Turn) {
				return
			}
			if _, named := scalar(e.Turn); named {
				a.mu.Lock()
				told := a.prompted[e.Turn]
				a.prompted[e.Turn] = true
				a.mu.Unlock()
				if told {
					return
				}
			}
			a.tell(profile, activity("UserPromptSubmit", e.Session, details{}))
		}),
		watch(hooks.PreToolCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.ToolCall); ok && a.ours(hooks.TurnOf(ctx).Platform, e.Session, e.Turn) {
				a.tell(profile, activity("PreToolUse", e.Session, details{tool: e.Tool, input: e.Args}))
			}
		}),
		// A call that failed or was blocked is told as a failure, with what went wrong in place of what it gave
		watch(hooks.PostToolCall, func(ctx context.Context, event hooks.Event) {
			e, ok := event.(hooks.ToolDone)
			if !ok || !a.ours(hooks.TurnOf(ctx).Platform, e.Session, e.Turn) {
				return
			}
			d := details{tool: e.Tool, input: e.Args, output: e.Result, duration: &e.Duration}
			happened := "PostToolUse"
			if e.Status == "error" || e.Status == "blocked" || e.ErrorType != nil && *e.ErrorType != "" {
				happened, d.failed, d.errorClass = "PostToolUseFailure", true, "tool_failure"
				if e.ErrorType != nil && *e.ErrorType != "" {
					d.errorClass = *e.ErrorType
				}
			}
			if e.ErrorMessage != nil && *e.ErrorMessage != "" {
				d.output = *e.ErrorMessage
			}
			a.tell(profile, activity(happened, e.Session, d))
		}),
		watch(hooks.PostLLMCall, func(_ context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Answered); ok && a.ours(e.Platform, e.Session, e.Turn) {
				a.tell(profile, activity("Stop", e.Session, details{}))
			}
		}),
		// A turn that was stopped or left unfinished never answered, so its end is told here
		watch(hooks.SessionEnd, func(_ context.Context, event hooks.Event) {
			e, ok := event.(hooks.TurnEnded)
			if !ok || !a.ours(e.Platform, e.Session, e.Turn) {
				return
			}
			switch {
			case e.Interrupted:
				a.tell(profile, activity("Stop", e.Session, details{failed: true, errorClass: "interrupted"}))
			case !e.Completed:
				a.tell(profile, activity("Stop", e.Session, details{failed: true, errorClass: "incomplete"}))
			}
			a.forget(e.Session, e.Turn, false)
		}),
		watch(hooks.SessionFinalize, func(_ context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Finalized); ok && a.ours(e.Platform, e.Session, "") {
				a.tell(profile, activity("SessionEnd", e.Session, details{}))
				a.forget(e.Session, "", true)
			}
		}),
	}
}
