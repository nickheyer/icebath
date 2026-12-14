package transport

import (
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// entry accumulates one tool call from streamed deltas.
type entry struct {
	ID        string
	Name      string
	Arguments string
	// Gemini thought signature and extra_content for the tool call.
	Signature string
	Extra     any
}

// scan tracks bracket nesting across streamed argument chunks.
type scan struct {
	done             int
	depth            int
	inString, escape bool
	started          bool
}

// accumulator merges streamed tool call deltas by slot, opening a new slot when an ID changes after a completed call.
type accumulator struct {
	calls    map[int]*entry
	notified map[int]bool
	lastID   map[int]string
	slot     map[int]int
	parts    map[int][]string
	scans    map[int]scan
}

func newAccumulator() *accumulator {
	return &accumulator{calls: map[int]*entry{}, notified: map[int]bool{}, lastID: map[int]string{}, slot: map[int]int{}, parts: map[int][]string{},
		scans: map[int]scan{}}
}

func (a *accumulator) Len() int {
	return len(a.calls)
}

// Slots returns accumulated slot indices in ascending order.
func (a *accumulator) Slots() []int {
	return slices.Sorted(maps.Keys(a.calls))
}

// Calls joins buffered argument fragments and returns all accumulated calls by slot.
func (a *accumulator) Calls() map[int]*entry {
	for slot, parts := range a.parts {
		a.calls[slot].Arguments = strings.Join(parts, "")
	}
	return a.calls
}

// isOpenBrace reports whether s begins with a JSON object brace after optional whitespace.
func isOpenBrace(s string) bool {
	return strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "{")
}

// starts reports whether a tool-call delta at a reused index begins a new tool call.
func (a *accumulator) starts(slot int, id, last string, seen bool, name, args string) bool {
	current, ok := a.calls[slot]
	if !ok || current == nil {
		return false
	}
	emptyArgs := len(a.parts[slot]) == 0 || strings.TrimSpace(strings.Join(a.parts[slot], "")) == ""
	if id != "" && seen && id != last {
		return (name != "" && current.Name != name) || a.closed(slot) || emptyArgs || isOpenBrace(args)
	}
	if (id == "" || !seen) && name != "" && current.Name != "" {
		return current.Name != name || a.closed(slot)
	}
	return false
}

// closed reports whether the slot's buffered arguments form balanced JSON brackets outside strings.
func (a *accumulator) closed(slot int) bool {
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

// deltaID converts a string or numeric delta ID to a string.
func deltaID(v any) string {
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
func (a *accumulator) Feed(delta map[string]any) (string, int) {
	index := 0
	if n, ok := delta["index"].(float64); ok {
		index = int(n)
	}
	id := deltaID(delta["id"])
	function, _ := delta["function"].(map[string]any)
	name, _ := function["name"].(string)
	arguments, _ := function["arguments"].(string)
	replace, _ := function["replace"].(bool)
	if _, ok := a.slot[index]; !ok {
		a.slot[index] = index
	}
	if last, seen := a.lastID[index]; !replace && a.starts(a.slot[index], id, last, seen, name, arguments) {
		next := -1
		for slot := range a.calls {
			next = max(next, slot)
		}
		a.slot[index] = next + 1
		if id == "" {
			delete(a.lastID, index)
		}
	}
	if id != "" {
		a.lastID[index] = id
	}
	slot := a.slot[index]
	call, ok := a.calls[slot]
	if !ok {
		call = &entry{ID: id}
		a.calls[slot] = call
	}
	if id != "" {
		call.ID = id
	}
	if function != nil {
		if name != "" {
			call.Name = name
		}
		if replace {
			a.parts[slot] = []string{arguments}
			delete(a.scans, slot)
		} else if arguments != "" {
			a.parts[slot] = append(a.parts[slot], arguments)
		}
		if signature, ok := function["thought_signature"].(string); ok && signature != "" {
			call.Signature = signature
		}
	}
	if extra, ok := delta["extra_content"]; ok && extra != nil {
		call.Extra = extra
	}
	if call.Name != "" && !a.notified[slot] {
		a.notified[slot] = true
		return call.Name, slot
	}
	return "", slot
}

// mergeable maps streamed reasoning detail types to their incremental text fields.
var mergeable = map[string]string{"reasoning.text": "text", "reasoning.summary": "summary"}

// backfilled lists metadata fields copied from later fragments when missing on the first.
var backfilled = []string{"signature", "id", "format", "index"}

// detailText extracts readable text from a mergeable reasoning detail.
func detailText(detail any) string {
	object, ok := detail.(map[string]any)
	if !ok {
		return ""
	}
	kind, _ := object["type"].(string)
	key, ok := mergeable[kind]
	if !ok {
		return ""
	}
	text, _ := object[key].(string)
	return text
}

func empty(v any) bool {
	s, ok := v.(string)
	return v == nil || ok && s == ""
}

// appendDetail appends a streamed reasoning detail, merging consecutive text or summary fragments of the same type.
func appendDetail(details []map[string]any, detail any) []map[string]any {
	object, ok := detail.(map[string]any)
	if !ok {
		return details
	}
	object = maps.Clone(object)
	kind, _ := object["type"].(string)
	key, merges := mergeable[kind]
	if n := len(details); n > 0 && merges {
		last := details[n-1]
		if fragment, ok := object[key].(string); ok && last["type"] == kind {
			previous, _ := last[key].(string)
			last[key] = previous + fragment
			for _, field := range backfilled {
				if empty(last[field]) && !empty(object[field]) {
					last[field] = object[field]
				}
			}
			return details
		}
	}
	return append(details, object)
}

// separated prepends a paragraph break when a bold heading delta immediately follows non-whitespace text.
func separated(previous, delta string) string {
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
