package room

import (
	"math"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/runner"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Tool name shapes reduced before a name enters the shared room log.
const (
	// namespace separates a tool family, its server, and the tool in names such as family__server__tool.
	namespace = "__"
	// shortened is the length of a namespaced name cut down with a hash suffix to fit provider limits.
	shortened = 64
)

// hashed matches the hash suffix of a shortened tool name.
var hashed = regexp.MustCompile(`_[0-9a-f]{8}$`)

// SharedTool returns name as the shared room log records it. A namespaced name (family__server__tool) drops the server, which comes
// from the member's own configuration, and a shortened name with a hash suffix keeps only its family. Other names pass unchanged.
func SharedTool(name string) string {
	family, rest, ok := strings.Cut(name, namespace)
	switch {
	case !ok || family == "":
		return name
	case len(name) == shortened && hashed.MatchString(name):
		return family + namespace + "tool"
	}
	if at := strings.LastIndex(rest, namespace); at >= 0 {
		return family + namespace + rest[at+len(namespace):]
	}
	return name
}

// call is a tool call a reply started and has not finished.
type call struct {
	// index is the call's position in Tally.uses, or -1 once the record is full.
	index int
	name  string
	start time.Time
	keys  []string
}

// Tally collects the tool calls of one member reply from its runner steps, and the tool the reply is in now. The zero value is ready.
type Tally struct {
	mu sync.Mutex
	// open holds running calls under their provider call ID and their durable call ID.
	open    map[string]*call
	running []*call
	uses    []ToolUse
	omitted int
	// progressed is the time of the latest step.
	progressed time.Time
}

// Note records one runner step of the reply and reports whether the tool the reply is in changed.
func (t *Tally) Note(step runner.Step) bool {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.progressed = now
	said := step.Message
	if said == nil {
		return false
	}
	before := t.current()
	switch said.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		for _, asked := range said.GetToolCalls() {
			t.started(asked, now)
		}
	case sessionsv1.Role_ROLE_TOOL:
		t.finished(said, now)
	}
	return t.current() != before
}

// current returns the name of the newest running call, or empty between tools. The caller holds t.mu.
func (t *Tally) current() string {
	if n := len(t.running); n > 0 {
		return t.running[n-1].name
	}
	return ""
}

// started records a tool call the reply began.
func (t *Tally) started(asked *sessionsv1.ToolCall, now time.Time) {
	name := strings.TrimSpace(SharedTool(strings.TrimSpace(asked.GetName())))
	if utf8.RuneCountInString(name) > MaxToolName {
		name = strings.TrimSpace(string([]rune(name)[:MaxToolName]))
	}
	if name == "" || !utf8.ValidString(name) {
		return
	}
	running := &call{index: -1, name: name, start: now}
	if len(t.uses) < MaxToolRecords {
		running.index = len(t.uses)
		t.uses = append(t.uses, ToolUse{Name: name})
	} else {
		t.omitted++
	}
	if t.open == nil {
		t.open = map[string]*call{}
	}
	for _, key := range []string{asked.GetId(), asked.GetUid()} {
		if key != "" {
			running.keys = append(running.keys, key)
			t.open[key] = running
		}
	}
	t.running = append(t.running, running)
}

// finished records the outcome and duration of the call a tool result answers.
func (t *Tally) finished(said *sessionsv1.Message, now time.Time) {
	running := t.open[said.GetToolCallUid()]
	if running == nil {
		running = t.open[said.GetToolCallId()]
	}
	if running == nil {
		return
	}
	for _, key := range running.keys {
		delete(t.open, key)
	}
	for i, open := range t.running {
		if open == running {
			t.running = append(t.running[:i], t.running[i+1:]...)
			break
		}
	}
	if running.index < 0 {
		return
	}
	seconds := math.Round(now.Sub(running.start).Seconds()*1000) / 1000
	t.uses[running.index].Failed = said.GetFailed()
	t.uses[running.index].Seconds = &seconds
}

// Uses returns a copy of the recorded tool calls and the number of calls past MaxToolRecords.
func (t *Tally) Uses() ([]ToolUse, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]ToolUse, len(t.uses))
	for i, use := range t.uses {
		out[i] = use
		if use.Seconds != nil {
			seconds := *use.Seconds
			out[i].Seconds = &seconds
		}
	}
	return out, t.omitted
}

// Now returns the tool the reply is running now (empty between tools) and the time of its latest step.
func (t *Tally) Now() (string, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current(), t.progressed
}

// KeptTools returns the tool calls of uses that a turn.tools record accepts, at most MaxToolRecords of them, with omitted grown by
// every call left out. It cleans records that another icebath reported for a remote member.
func KeptTools(uses []ToolUse, omitted int) ([]ToolUse, int) {
	omitted = max(omitted, 0)
	var kept []ToolUse
	for _, use := range uses {
		name := strings.TrimSpace(SharedTool(strings.TrimSpace(use.Name)))
		if utf8.RuneCountInString(name) > MaxToolName {
			name = strings.TrimSpace(string([]rune(name)[:MaxToolName]))
		}
		if name == "" || !utf8.ValidString(name) || len(kept) == MaxToolRecords {
			omitted++
			continue
		}
		use.Name = name
		if use.Seconds != nil {
			seconds := *use.Seconds
			if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
				use.Seconds = nil
			} else {
				use.Seconds = &seconds
			}
		}
		kept = append(kept, use)
	}
	return kept, omitted
}
