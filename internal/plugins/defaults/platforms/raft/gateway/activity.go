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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	raftconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft/config"
)

// Activity event and drain payload schema identifiers.
const (
	eventSchema = "raft-activity.v1"
	drainSchema = "raft-activity-drain.v1"
)

// queueLimit, drainMost, contentLimit, and scalarLimit bound buffered events and field sizes.
const (
	queueLimit   = 500
	drainMost    = 200
	contentLimit = 4096
	scalarLimit  = 120
)

// safe restricts scalar identifier fields.
var safe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-zA-Z0-9._:@/ -]+$`) })

// allowed lists permitted fields on raft-activity.v1 events.
var allowed = []string{"schema", "eventId", "sessionId", "hookEventName", "status", "occurredAt", "toolName", "toolInput", "toolOutput",
	"toolInputTruncated", "toolOutputTruncated", "truncated", "errorClass", "durationMs"}

// scalar validates value as a non-empty, bounded, safe-character string.
func scalar(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || text == "" || len([]rune(text)) > scalarLimit || !safe().MatchString(text) {
		return "", false
	}
	return text, true
}

// milliseconds converts a non-negative int or float64 to int64 milliseconds.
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

// capped truncates text to contentLimit runes and reports whether truncation occurred.
func capped(text string) (string, bool) {
	if runes := []rune(text); len(runes) > contentLimit {
		return string(runes[:contentLimit]), true
	}
	return text, false
}

// spaced marshals value to JSON with spaces after colons and commas.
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

// validated normalizes and validates an activity event against raft-activity.v1.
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

// queue buffers pending activity events FIFO, dropping the oldest when full.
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

// drain pops up to most events and resets the dropped counter.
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

// details holds optional tool and error metadata for an activity event.
type details struct {
	failed     bool
	tool       string
	input      any
	output     any
	errorClass string
	duration   *int64
}

// activity constructs a raft-activity.v1 event map.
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

// Activity collects hook events for connected Raft profiles until drained.
type Activity struct {
	mu sync.Mutex
	// Active event queues keyed by profile name.
	queues map[string]*queue
	// Tracked Raft session and turn IDs, plus turns that already emitted UserPromptSubmit.
	sessions, turns, prompted map[string]bool
}

// join registers q for profile and returns a cleanup function.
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

// ours reports whether an event belongs to a Raft session or turn, recording IDs when platform is raft.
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

// forget removes finished turn state, and session state when closed.
func (a *Activity) forget(session, turn string, closed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.turns, turn)
	delete(a.prompted, turn)
	if closed {
		delete(a.sessions, session)
	}
}

// tell enqueues event for profile if connected.
func (a *Activity) tell(profile string, event map[string]any) {
	a.mu.Lock()
	q := a.queues[profile]
	a.mu.Unlock()
	if q != nil {
		q.push(event)
	}
}

// Hooks registers non-blocking activity observers when Raft is enabled for cfg.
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
		// Emit UserPromptSubmit at most once per turn.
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
		// Report failed or blocked tool calls with ErrorMessage as output.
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
		// Emit Stop with error status for interrupted or incomplete turns.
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
