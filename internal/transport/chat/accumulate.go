package chat

import (
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Entry accumulates one tool call from streamed deltas.
type Entry struct {
	ID        string
	Name      string
	Arguments string
	// Thought signature from the extra_content.google field and the tool call's extra_content.
	Signature string
	Extra     any
}

// ToolDelta carries one streamed tool-call delta into Accumulator.Feed.
// When Replace is true, Arguments replaces the slot's buffered arguments instead of appending to them.
type ToolDelta struct {
	Index     int
	ID        string
	Name      string
	Arguments string
	// Replace overwrites the slot's accumulated arguments instead of appending (used by progressive argument protocols).
	Replace   bool
	Signature string
	Extra     any
}

// ParseToolDelta converts an OpenAI-format wire delta.tool_calls entry into a ToolDelta.
// Wire deltas always append (Replace is false).
func ParseToolDelta(delta map[string]any) ToolDelta {
	td := ToolDelta{
		ID:    DeltaID(delta["id"]),
		Extra: delta["extra_content"],
	}
	if n, ok := delta["index"].(float64); ok {
		td.Index = int(n)
	}
	if function, ok := delta["function"].(map[string]any); ok {
		td.Name, _ = function["name"].(string)
		td.Arguments, _ = function["arguments"].(string)
		td.Signature, _ = function["thought_signature"].(string)
	}
	return td
}

// scan tracks bracket nesting across streamed argument chunks.
type scan struct {
	done             int
	depth            int
	inString, escape bool
	started          bool
}

// Accumulator merges streamed tool call deltas by slot, opening a new slot when an index is reused for another call. A delta that names
// an index's finished call again without arguments is held until the next delta at that index shows whether it heads the next call or
// repeats the finished one.
type Accumulator struct {
	calls    map[int]*Entry
	notified map[int]bool
	lastID   map[int]string
	slot     map[int]int
	taken    map[int]bool
	parts    map[int][]string
	argBytes map[int]int
	scans    map[int]scan
	// Held deltas by index
	held map[int]ToolDelta
}

// NewAccumulator initializes an empty tool-call delta accumulator.
func NewAccumulator() *Accumulator {
	return &Accumulator{
		calls:    map[int]*Entry{},
		notified: map[int]bool{},
		lastID:   map[int]string{},
		slot:     map[int]int{},
		taken:    map[int]bool{},
		parts:    map[int][]string{},
		argBytes: map[int]int{},
		scans:    map[int]scan{},
		held:     map[int]ToolDelta{},
	}
}

func (a *Accumulator) Len() int {
	return len(a.calls)
}

// Slots returns accumulated slot indices in ascending order.
func (a *Accumulator) Slots() []int {
	return slices.Sorted(maps.Keys(a.calls))
}

// Calls merges every held delta into the call it repeats, joins buffered argument fragments, and returns all accumulated calls by slot.
func (a *Accumulator) Calls() map[int]*Entry {
	for _, index := range slices.Sorted(maps.Keys(a.held)) {
		held := a.held[index]
		delete(a.held, index)
		a.apply(index, held)
	}
	for slot, parts := range a.parts {
		a.calls[slot].Arguments = strings.Join(parts, "")
	}
	return a.calls
}

// next allocates and reserves the lowest unused slot number.
func (a *Accumulator) next() int {
	for slot := 0; ; slot++ {
		if !a.taken[slot] {
			a.taken[slot] = true
			return slot
		}
	}
}

// isOpenBrace reports whether s begins with a JSON object brace after optional whitespace.
func isOpenBrace(s string) bool {
	return strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "{")
}

// starts reports whether a tool-call delta at a reused index begins a new tool call.
func (a *Accumulator) starts(slot int, id, last string, seen bool, name, args string) bool {
	current, ok := a.calls[slot]
	if !ok || current == nil {
		return false
	}
	closed := a.closed(slot)
	emptyArgs := len(a.parts[slot]) == 0 || strings.TrimSpace(strings.Join(a.parts[slot], "")) == ""
	if id != "" && seen && id != last {
		if name != "" && current.Name != "" && current.Name != name {
			return true
		}
		if closed {
			return true
		}
		// A new ID with a name on a completed empty-arg call opens a new slot. A nameless delta supplies arguments for the current call.
		return name != "" && current.Name != "" && emptyArgs
	}
	if name != "" && current.Name != "" {
		return current.Name != name || closed
	}
	return closed && isOpenBrace(args)
}

// repeats reports whether a tool-call delta at a reused index names the slot's finished call again without arguments and without another
// ID. Such a delta either repeats that call (some servers resend its ID and name on a closing chunk) or heads the next call of the same
// name, whose arguments follow in the next delta at the index.
func (a *Accumulator) repeats(slot int, id, last string, seen bool, name, args string) bool {
	current, ok := a.calls[slot]
	if !ok || current == nil || current.Name == "" || name != current.Name || strings.TrimSpace(args) != "" {
		return false
	}
	if id != "" && seen && id != last {
		return false
	}
	return a.closed(slot)
}

// heads reports whether delta carries the arguments of the call that the held delta heads: it opens a JSON object and names no other
// tool and no other ID.
func heads(held, delta ToolDelta) bool {
	return !delta.Replace && isOpenBrace(delta.Arguments) && (delta.Name == "" || delta.Name == held.Name) &&
		(delta.ID == "" || held.ID == "" || delta.ID == held.ID)
}

// open moves index to a new slot for its next call and forgets the index's last ID when that call brings none.
func (a *Accumulator) open(index int, id string) {
	a.slot[index] = a.next()
	if id == "" {
		delete(a.lastID, index)
	}
}

// closed reports whether the slot's buffered arguments form balanced JSON brackets outside strings.
func (a *Accumulator) closed(slot int) bool {
	parts := a.parts[slot]
	s := a.scans[slot]
	for _, ch := range []byte(strings.Join(parts[s.done:], "")) {
		switch {
		case s.inString && s.escape:
			s.escape = false
		case s.inString && ch == '\\':
			s.escape = true
		case s.inString && ch == '"':
			s.inString = false
		case s.inString:
		case ch == '"':
			s.inString = true
		case ch == '{' || ch == '[':
			s.depth++
			s.started = true
		case ch == '}' || ch == ']':
			s.depth--
		}
	}
	s.done = len(parts)
	a.scans[slot] = s
	return s.started && s.depth == 0 && !s.inString
}

// DeltaID converts a string or numeric delta ID to a string.
func DeltaID(v any) string {
	switch id := v.(type) {
	case string:
		return id
	case float64:
		if id == math.Trunc(id) {
			return strconv.FormatInt(int64(id), 10)
		}
		return strconv.FormatFloat(id, 'f', -1, 64)
	}
	return ""
}

// Feed merges one tool call delta and returns its name on first sight along with its slot index.
// When delta.Replace is true, the call stays in its existing slot and delta.Arguments replaces the buffered arguments
// instead of appending to them. Accumulated arguments per call are bounded by transport.FrameLimit.
// A delta that repeats the index's finished call is held: it returns no name, and the next delta at the index either opens the next call
// with it, when that delta carries the arguments it heads, or first merges it into the finished call. Calls merges any delta still held.
func (a *Accumulator) Feed(delta ToolDelta) (string, int, error) {
	index := delta.Index
	if _, ok := a.slot[index]; !ok {
		a.slot[index] = a.next()
	}
	if held, ok := a.held[index]; ok {
		delete(a.held, index)
		if heads(held, delta) {
			a.open(index, held.ID)
			name, _, _ := a.apply(index, held)
			_, slot, err := a.apply(index, delta)
			if err != nil {
				return "", slot, err
			}
			return name, slot, nil
		}
		a.apply(index, held)
	}
	last, seen := a.lastID[index]
	switch {
	case delta.Replace:
	case a.repeats(a.slot[index], delta.ID, last, seen, delta.Name, delta.Arguments):
		delta.Arguments = ""
		a.held[index] = delta
		return "", a.slot[index], nil
	case a.starts(a.slot[index], delta.ID, last, seen, delta.Name, delta.Arguments):
		a.open(index, delta.ID)
	}
	return a.apply(index, delta)
}

// apply merges delta into the call in its index's current slot, creating the call when the slot holds none, and returns the call's name on
// first sight along with the slot.
func (a *Accumulator) apply(index int, delta ToolDelta) (string, int, error) {
	if delta.ID != "" {
		a.lastID[index] = delta.ID
	}
	slot := a.slot[index]
	call, ok := a.calls[slot]
	if !ok {
		call = &Entry{ID: delta.ID}
		a.calls[slot] = call
	}
	if delta.ID != "" && (call.ID == "" || delta.Replace) {
		call.ID = delta.ID
	}
	if delta.Name != "" {
		call.Name = delta.Name
	}
	if delta.Replace {
		if len(delta.Arguments) > transport.FrameLimit {
			const msg = "The provider sent tool arguments larger than 64 MB, so the reply was stopped."
			return "", slot, &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": msg}, 0), Text: msg}
		}
		a.parts[slot] = []string{delta.Arguments}
		a.argBytes[slot] = len(delta.Arguments)
		delete(a.scans, slot)
	} else if delta.Arguments != "" {
		if a.argBytes[slot]+len(delta.Arguments) > transport.FrameLimit {
			const msg = "The provider sent tool arguments larger than 64 MB, so the reply was stopped."
			return "", slot, &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": msg}, 0), Text: msg}
		}
		a.parts[slot] = append(a.parts[slot], delta.Arguments)
		a.argBytes[slot] += len(delta.Arguments)
	}
	if delta.Signature != "" {
		call.Signature = delta.Signature
	}
	if delta.Extra != nil {
		call.Extra = delta.Extra
	}
	if call.Name != "" && !a.notified[slot] {
		a.notified[slot] = true
		return call.Name, slot, nil
	}
	return "", slot, nil
}

// mergeable maps streamed reasoning detail types to their incremental text fields.
var mergeable = sync.OnceValue(func() map[string]string {
	return map[string]string{"reasoning.text": "text", "reasoning.summary": "summary"}
})

// backfilled lists metadata fields copied from later fragments when missing on the first.
var backfilled = []string{"signature", "id", "format", "index"}

// DetailText extracts readable text from a mergeable reasoning detail.
func DetailText(detail any) string {
	object, ok := detail.(map[string]any)
	if !ok {
		return ""
	}
	kind, _ := object["type"].(string)
	key, ok := mergeable()[kind]
	if !ok {
		return ""
	}
	text, _ := object[key].(string)
	return text
}

// Empty reports whether a JSON value is nil or the empty string.
func Empty(v any) bool {
	s, ok := v.(string)
	return v == nil || ok && s == ""
}

// AppendDetail appends a streamed reasoning detail, merging consecutive text or summary fragments of the same type.
func AppendDetail(details []map[string]any, detail any) []map[string]any {
	object, ok := detail.(map[string]any)
	if !ok {
		return details
	}
	object = maps.Clone(object)
	kind, _ := object["type"].(string)
	key, merges := mergeable()[kind]
	if n := len(details); n > 0 && merges {
		last := details[n-1]
		if fragment, ok := object[key].(string); ok && last["type"] == kind {
			previous, _ := last[key].(string)
			last[key] = previous + fragment
			for _, field := range backfilled {
				if Empty(last[field]) && !Empty(object[field]) {
					last[field] = object[field]
				}
			}
			return details
		}
	}
	return append(details, object)
}

// Separated prepends a paragraph break when a bold heading delta immediately follows non-whitespace text.
func Separated(previous, delta string) string {
	if previous == "" || delta == "" {
		return delta
	}
	if last, _ := utf8.DecodeLastRuneInString(previous); unicode.IsSpace(last) {
		return delta
	}
	if strings.HasPrefix(delta, "**") && strings.Contains(delta[2:], "**") {
		return "\n\n" + delta
	}
	return delta
}
