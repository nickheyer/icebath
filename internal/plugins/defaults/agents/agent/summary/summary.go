// The line that closes a reply: what its tool calls did, as verbs, how long it took, and the tokens and the cost of its model calls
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

// Tiers the model calls of a reply may run at besides the usual one, as Spent names them: the slow tier of flex processing, and the faster
// ones
const (
	Slow      = "slow"
	Fast      = "fast"
	Ultrafast = "ultrafast"
)

// How fast a tier answers, the faster higher: the slow tier below the usual one, which a call that names no tier ran at, fast and
// ultrafast above it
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
	// Mark the line starts with
	Prefix = "⋯"
	// Shortest reply without tool calls that gets a line
	MinToolless = 2 * time.Second
	// Verbs the line names before it counts the rest
	MaxSegments = 4
	// Verb of the tools that edit files, after which the lines added and removed go
	editVerb = "edited"
)

// What a call of a tool counts as: its verb and the noun it counts in the plural
type group struct {
	verb, plural string
}

// alpha's verbs of its sixteen tools by name. A call of any other tool counts among the tools called
var groups = map[string]group{
	"write_file":       {"edited", "files"},
	"patch":            {"edited", "files"},
	"read_file":        {"read", "files"},
	"web_extract":      {"read", "pages"},
	"terminal":         {"ran", "commands"},
	"execute_code":     {"ran", "scripts"},
	"search_files":     {"searched", "paths"},
	"web_search":       {"searched the web", "times"},
	"session_search":   {"searched sessions", "times"},
	"browser_navigate": {"browsed", "pages"},
	"skill_view":       {"read", "skills"},
	"skill_manage":     {"updated", "skills"},
	"skills_list":      {"listed skills", "times"},
	"todo_list":        {"updated", "task lists"},
	"delegate_task":    {"delegated", "tasks"},
	"memory":           {"updated", "memories"},
}

// Verbs named first, in this order, the others after them as they first came
var priority = []string{"edited", "read", "ran"}

// Tools whose results carry the diff of what they changed
var diffTools = map[string]bool{"patch": true}

// What the tool calls of one reply did: each verb and its nouns in the order they first came, the calls of other tools, and the lines the
// edits added and removed where their results said
type Tally struct {
	verbs          []string
	nouns          map[string][]string
	counts         map[string]map[string]int
	others         int
	added, removed int
	deltas         bool
}

// Counts n of the plural noun under the verb, each kept in the order it first came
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

// Calls counted, of the tools with a verb and of the others
func (t *Tally) Tools() int {
	total := t.others
	for _, nouns := range t.counts {
		for _, n := range nouns {
			total += n
		}
	}
	return total
}

// Counts one call that ended, a failed one and one of a tool of icebath's own working, whose name starts with an underscore, left out;
// an edit adds the lines its diff added and removed
func (t *Tally) Record(tool, result string, failed bool) {
	if tool == "" || failed || strings.HasPrefix(tool, "_") {
		return
	}
	g, ok := groups[tool]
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

// The first JSON object a result starts with, raw control characters inside its strings taken the way a tool writes them and what follows
// it, such as words added after the result, left out. false for any other text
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

// Lines added and removed by an edit whose result reports its diff, false when that is not known
func Deltas(tool, result string) (int, int, bool) {
	if !diffTools[tool] {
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

// Time a reply took: 12.4s under a minute, 2m05s past it
func Elapsed(took time.Duration) string {
	seconds := math.Max(took.Seconds(), 0)
	if seconds < 60 {
		return strconv.FormatFloat(seconds, 'f', 1, 64) + "s"
	}
	total := int64(math.RoundToEven(seconds))
	minutes, rest := total/60, total%60
	pad := ""
	if rest < 10 {
		pad = "0"
	}
	return strconv.FormatInt(minutes, 10) + "m" + pad + strconv.FormatInt(rest, 10) + "s"
}

// A count with the noun in the singular for one and the plural for any other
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

// What the model calls of a reply took: their tokens, read and written, and their cost in dollars, zero for what is not known. And the
// fastest tier any of them ran at, fast or ultrafast, slow where every one ran slow, empty at the usual one
type Spent struct {
	Tokens int64
	Cost   float64
	Tier   string
}

// Tokens as the line says them: 999 tokens, 1.2k tokens, 2.5M tokens
func tokens(n int64) string {
	switch {
	case n < 1000:
		return Plural(int(n), "tokens")
	case n < 1_000_000:
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k tokens"
	}
	return strconv.FormatFloat(float64(n)/1_000_000, 'f', 1, 64) + "M tokens"
}

// Dollars with cents, or with four decimals below a cent
func dollars(cost float64) string {
	if cost < 0.01 {
		return "$" + strconv.FormatFloat(cost, 'f', 4, 64)
	}
	return "$" + strconv.FormatFloat(cost, 'f', 2, 64)
}

// The line of a reply: the mark, the time it took, each verb with its counts in order, edits with the lines they added and removed, the
// calls of other tools, the rest past the most named counted, then the faster tier its model calls ran at, their tokens and their cost
// where known. Empty for a reply that called no tools and took less than two seconds
func Line(took time.Duration, t *Tally, spent Spent, most int) string {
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
	if most > 0 && len(segments) > most {
		hidden := len(segments) - most
		segments = append(segments[:most:most], "+"+strconv.Itoa(hidden)+" more")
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
	return Prefix + " " + strings.Join(append([]string{Elapsed(took)}, segments...), " · ")
}
