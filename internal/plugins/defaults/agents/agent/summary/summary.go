// Package summary formats per-reply summary lines showing elapsed time, tool activity, token counts, and cost.
package summary

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Non-default service tiers recorded in Spent.
const (
	Slow      = "slow"
	Fast      = "fast"
	Ultrafast = "ultrafast"
)

// Rank orders service tiers by speed, with the default tier at 0.
func Rank(tier string) int {
	switch tier {
	case Slow:
		return -1
	case Fast:
		return 1
	case Ultrafast:
		return 2
	}
	return 0
}

const (
	// Prefix marks the start of each summary line.
	Prefix = "⋯"
	// MinToolless is the minimum duration for a tool-less reply to get a summary line.
	MinToolless = 2 * time.Second
	// editVerb is the summary verb for file-editing tools.
	editVerb = "edited"
)

// group maps a tool to its summary verb and plural noun.
type group struct {
	verb, plural string
}

// grouped returns a built-in tool's summary verb and plural noun, and reports whether tool is built in.
func grouped(tool string) (group, bool) {
	switch tool {
	case "write_file", "patch":
		return group{"edited", "files"}, true
	case "read_file":
		return group{"read", "files"}, true
	case "web_extract":
		return group{"read", "pages"}, true
	case "terminal":
		return group{"ran", "commands"}, true
	case "execute_code":
		return group{"ran", "scripts"}, true
	case "search_files":
		return group{"searched", "paths"}, true
	case "web_search":
		return group{"searched the web", "times"}, true
	case "session_search":
		return group{"searched sessions", "times"}, true
	case "browser_navigate":
		return group{"browsed", "pages"}, true
	case "skill_view":
		return group{"read", "skills"}, true
	case "skill_manage":
		return group{"updated", "skills"}, true
	case "skills_list":
		return group{"listed skills", "times"}, true
	case "todo_list":
		return group{"updated", "task lists"}, true
	case "delegate_task":
		return group{"delegated", "tasks"}, true
	case "memory":
		return group{"updated", "memories"}, true
	}
	return group{}, false
}

// priority defines the display order for primary verbs.
var priority = []string{"edited", "read", "ran"}

// diffTool is the tool that returns a unified diff in its results.
const diffTool = "patch"

// Tally aggregates tool call counts and line diff totals for a reply.
type Tally struct {
	verbs          []string
	nouns          map[string][]string
	counts         map[string]map[string]int
	others         int
	added, removed int
	deltas         bool
}

// add increments the count for a verb and plural noun, preserving insertion order.
func (t *Tally) add(verb, plural string, n int) {
	if t.counts == nil {
		t.counts, t.nouns = map[string]map[string]int{}, map[string][]string{}
	}
	nouns, ok := t.counts[verb]
	if !ok {
		nouns = map[string]int{}
		t.counts[verb] = nouns
		t.verbs = append(t.verbs, verb)
	}
	if _, seen := nouns[plural]; !seen {
		t.nouns[verb] = append(t.nouns[verb], plural)
	}
	nouns[plural] += n
}

// Tools returns the total number of recorded tool calls.
func (t *Tally) Tools() int {
	total := t.others
	for _, nouns := range t.counts {
		for _, n := range nouns {
			total += n
		}
	}
	return total
}

// Record adds a completed tool call and any line diff counts, skipping failed and internal (_-prefixed) calls.
func (t *Tally) Record(tool, result string, failed bool) {
	if tool == "" || failed || strings.HasPrefix(tool, "_") {
		return
	}
	g, ok := grouped(tool)
	if !ok {
		t.others++
		return
	}
	t.add(g.verb, g.plural, 1)
	if g.verb != editVerb {
		return
	}
	if added, removed, ok := Deltas(tool, result); ok {
		t.added += added
		t.removed += removed
		t.deltas = true
	}
}

// object decodes the leading JSON object from text, escaping raw control characters inside strings and ignoring trailing text.
func object(text string) (map[string]any, bool) {
	var fixed strings.Builder
	inString := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		switch {
		case inString && ch == '\\' && i+1 < len(text):
			fixed.WriteByte(ch)
			i++
			fixed.WriteByte(text[i])
		case ch == '"':
			inString = !inString
			fixed.WriteByte(ch)
		case inString && ch < 0x20:
			fixed.WriteString(`\u00`)
			fixed.WriteString(strconv.FormatInt(int64(ch)>>4, 16))
			fixed.WriteString(strconv.FormatInt(int64(ch)&0xf, 16))
		default:
			fixed.WriteByte(ch)
		}
	}
	var out map[string]any
	if json.NewDecoder(strings.NewReader(fixed.String())).Decode(&out) != nil || out == nil {
		return nil, false
	}
	return out, true
}

// Deltas extracts added and removed line counts from a tool result diff.
func Deltas(tool, result string) (int, int, bool) {
	if tool != diffTool {
		return 0, 0, false
	}
	payload, ok := object(strings.TrimFunc(result, unicode.IsSpace))
	if !ok {
		return 0, 0, false
	}
	diff, ok := payload["diff"].(string)
	if !ok || strings.TrimSpace(diff) == "" {
		return 0, 0, false
	}
	added, removed := 0, 0
	for _, line := range strings.FieldsFunc(diff, func(r rune) bool { return r == '\n' || r == '\r' }) {
		switch {
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			removed++
		}
	}
	if added == 0 && removed == 0 {
		return 0, 0, false
	}
	return added, removed, true
}

// Elapsed formats a duration as seconds under a minute or minutes and seconds above.
func Elapsed(took time.Duration) string {
	seconds := math.Max(took.Seconds(), 0)
	if tenths := int64(math.RoundToEven(seconds * 10)); tenths < 600 {
		return strconv.FormatInt(tenths/10, 10) + "." + strconv.FormatInt(tenths%10, 10) + "s"
	}
	total := int64(math.RoundToEven(seconds))
	minutes, rest := total/60, total%60
	pad := ""
	if rest < 10 {
		pad = "0"
	}
	return strconv.FormatInt(minutes, 10) + "m" + pad + strconv.FormatInt(rest, 10) + "s"
}

// Plural formats a count with the singular form for 1 and the plural form otherwise.
func Plural(count int, plural string) string {
	if count != 1 {
		return strconv.Itoa(count) + " " + plural
	}
	for _, rule := range [][2]string{{"ies", "y"}, {"ses", "s"}, {"s", ""}} {
		if strings.HasSuffix(plural, rule[0]) {
			return "1 " + plural[:len(plural)-len(rule[0])] + rule[1]
		}
	}
	return "1 " + plural
}

// Spent records token usage, dollar cost, and the fastest service tier used across model calls.
type Spent struct {
	Tokens int64
	Cost   float64
	Tier   string
}

// tokens formats a token count with k or M suffixes.
func tokens(n int64) string {
	switch {
	case n < 1000:
		return Plural(int(n), "tokens")
	case n < 1_000_000:
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k tokens"
	}
	return strconv.FormatFloat(float64(n)/1_000_000, 'f', 1, 64) + "M tokens"
}

// dollars formats a USD cost with two decimals, or four decimals below $0.01.
func dollars(cost float64) string {
	if cost < 0.01 {
		return "$" + strconv.FormatFloat(cost, 'f', 4, 64)
	}
	return "$" + strconv.FormatFloat(cost, 'f', 2, 64)
}

// Line formats the summary line a chat app shows for a reply, Words after the Prefix mark, or returns an empty string for tool-less
// replies under two seconds.
func Line(took time.Duration, t *Tally, spent Spent) string {
	if words := Words(took, t, spent); words != "" {
		return Prefix + " " + words
	}
	return ""
}

// Words sums up a reply in one line: how long it took, what its tools did, its service tier, tokens and cost. It is empty for a
// tool-less reply under two seconds.
func Words(took time.Duration, t *Tally, spent Spent) string {
	if t == nil {
		t = &Tally{}
	}
	var ordered []string
	for _, verb := range priority {
		if _, ok := t.counts[verb]; ok {
			ordered = append(ordered, verb)
		}
	}
	for _, verb := range t.verbs {
		if !slices.Contains(priority, verb) {
			ordered = append(ordered, verb)
		}
	}
	var segments []string
	for _, verb := range ordered {
		var parts []string
		for _, plural := range t.nouns[verb] {
			if count := t.counts[verb][plural]; count != 0 {
				parts = append(parts, Plural(count, plural))
			}
		}
		if len(parts) == 0 {
			continue
		}
		segment := verb + " " + strings.Join(parts, ", ")
		if verb == editVerb && t.deltas {
			segment += " +" + strconv.Itoa(t.added) + " -" + strconv.Itoa(t.removed)
		}
		segments = append(segments, segment)
	}
	if t.others != 0 {
		segments = append(segments, "called "+Plural(t.others, "tools"))
	}
	if len(segments) == 0 && t.Tools() == 0 && took < MinToolless {
		return ""
	}
	if spent.Tier != "" {
		segments = append(segments, spent.Tier)
	}
	if spent.Tokens > 0 {
		segments = append(segments, tokens(spent.Tokens))
	}
	if spent.Cost > 0 {
		segments = append(segments, dollars(spent.Cost))
	}
	return strings.Join(append([]string{Elapsed(took)}, segments...), " · ")
}

// Files returns how many files the tally's tools edited.
func (t *Tally) Files() int {
	if t == nil {
		return 0
	}
	return t.counts[editVerb]["files"]
}

// Lines returns the lines the tally's edits added and removed, and whether any edit reported them.
func (t *Tally) Lines() (added, removed int, known bool) {
	if t == nil {
		return 0, 0, false
	}
	return t.added, t.removed, t.deltas
}

// Visit sums up what happened in a session over a span of time.
type Visit struct {
	ID, Title string
	Lasted    time.Duration
	// Messages in the span, the ones the person sent, and the tool calls the replies made.
	Messages, Mine, Calls int
	Spent                 Spent
	Tally                 *Tally
}

// Lasted formats a duration in its non-zero hours, minutes and seconds.
func Lasted(d time.Duration) string {
	var parts []string
	for _, unit := range []struct {
		length time.Duration
		one    string
	}{{time.Hour, "hours"}, {time.Minute, "minutes"}, {time.Second, "seconds"}} {
		if n := int(d / unit.length); n > 0 {
			parts = append(parts, Plural(n, unit.one))
			d -= time.Duration(n) * unit.length
		}
	}
	if len(parts) == 0 {
		return "Less than a second"
	}
	return strings.Join(parts, ", ")
}

// Edited formats the files the tally's tools edited with the lines they changed, or returns an empty string when none was edited.
func (t *Tally) Edited() string {
	files := t.Files()
	if files == 0 {
		return ""
	}
	out := editVerb + " " + Plural(files, "files")
	if added, removed, known := t.Lines(); known {
		out += " +" + strconv.Itoa(added) + " -" + strconv.Itoa(removed)
	}
	return out
}

// Lines sums up the visit, one fact a line: the session and its title, how long the visit lasted, its messages, what it spent and
// the files it edited.
func (v Visit) Lines() []string {
	var lines []string
	row := func(label, value string) {
		if value != "" {
			lines = append(lines, label+" "+value)
		}
	}
	row("Session:", v.ID)
	row("Title:", v.Title)
	row("Duration:", Lasted(v.Lasted.Round(time.Second)))
	messages := Plural(v.Messages, "messages")
	var of []string
	if v.Mine > 0 {
		of = append(of, strconv.Itoa(v.Mine)+" from you")
	}
	if v.Calls > 0 {
		of = append(of, Plural(v.Calls, "tool calls"))
	}
	if len(of) > 0 {
		messages += ", " + strings.Join(of, ", ")
	}
	row("Messages:", messages)
	var spent []string
	if v.Spent.Tokens > 0 {
		spent = append(spent, tokens(v.Spent.Tokens))
	}
	if v.Spent.Cost > 0 {
		spent = append(spent, dollars(v.Spent.Cost))
	}
	row("Spent:", strings.Join(spent, ", "))
	row("Files:", v.Tally.Edited())
	return lines
}
