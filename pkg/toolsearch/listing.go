package toolsearch

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Form specifies the detail level of a rendered tool listing.
type Form string

const (
	// Full includes every tool name and its first-sentence summary.
	Full Form = "full"
	// Names includes every tool name without descriptions.
	Names Form = "names"
	// Mixed summarizes larger groups by count and lists smaller groups individually.
	Mixed Form = "mixed"
	// Groups summarizes every group by tool count only.
	Groups Form = "groups"
	// None indicates no listing fit within the budget.
	None Form = "none"
)

// SummaryChars is the maximum length of a tool summary in a listing.
const SummaryChars = 80

// CharsPerToken is the fallback character-to-token ratio used by Estimate.
const CharsPerToken = 4.0

// Estimate approximates the token count of text from its rune length.
func Estimate(text string) int {
	return int(math.Ceil(float64(utf8.RuneCountInString(text)) / CharsPerToken))
}

// Short returns the first sentence of description collapsed to single spaces and truncated at a word boundary to at most most runes.
func Short(description string, most int) string {
	text := strings.Join(strings.Fields(description), " ")
	if end := sentenceEnd(text); end > 0 {
		text = text[:end]
	}
	if utf8.RuneCountInString(text) <= most {
		return text
	}
	clipped := string([]rune(text)[:most])
	if at := strings.LastIndex(clipped, " "); at >= 0 {
		clipped = clipped[:at]
	}
	return strings.TrimRight(clipped, ",;: ") + "..."
}

// sentenceEnd returns the byte index after the first sentence terminator (ignoring e.g., i.e., and etc.), or 0 if none exists.
func sentenceEnd(text string) int {
	for i, r := range text {
		if r != '.' && r != '!' && r != '?' {
			continue
		}
		next, size := utf8.DecodeRuneInString(text[i+1:])
		if size > 0 && !unicode.IsSpace(next) {
			continue
		}
		if abbreviated(text[:i]) {
			continue
		}
		return i + 1
	}
	return 0
}

// abbreviated reports whether text ends with the standalone abbreviation e.g, i.e, or etc.
func abbreviated(text string) bool {
	for _, word := range []string{"e.g", "i.e", "etc"} {
		head, ok := strings.CutSuffix(text, word)
		if !ok {
			continue
		}
		before, size := utf8.DecodeLastRuneInString(head)
		if size == 0 || !wordRune(before) {
			return true
		}
	}
	return false
}

// wordRune reports whether r is a word character (letter, digit, mark, or connector punctuation).
func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Pc, r)
}

// Group represents a labeled set of tools in a listing, such as an MCP server.
type Group struct {
	Label string
	Tools []Listed
}

// Listed represents a tool name and summary in a listing.
type Listed struct {
	Name, Summary string
}

// Hidden describes a configured server with currently unavailable tools.
type Hidden struct {
	Name string
	// Tool count and reason for unavailability.
	Tools  int
	Reason string
}

// Listing formats groups and hidden servers to fit within budget tokens using count (defaulting to Estimate), degrading from Full to Names, Mixed, and Groups. If always is false and nothing fits, it returns "", None.
func Listing(groups []Group, hidden []Hidden, budget int, count func(text string) int, always bool) (string, Form) {
	if count == nil {
		count = Estimate
	}
	if len(groups) == 0 && len(hidden) == 0 {
		return "", None
	}
	byLabel := map[string][]Listed{}
	for _, group := range groups {
		byLabel[group.Label] = append(byLabel[group.Label], group.Tools...)
	}
	labels := make([]string, 0, len(byLabel))
	for label, tools := range byLabel {
		labels = append(labels, label)
		slices.SortFunc(tools, func(a, b Listed) int { return strings.Compare(a.Name+"\x00"+a.Summary, b.Name+"\x00"+b.Summary) })
	}
	slices.Sort(labels)
	render := func(label string, form Form) string {
		tools := byLabel[label]
		if form == Groups {
			return fmt.Sprintf("%s (%d tools, names not listed, discover via `%s`)", label, len(tools), SearchTool)
		}
		var lines []string
		switch {
		case form == Full:
			for _, tool := range tools {
				if tool.Summary != "" {
					lines = append(lines, "- "+tool.Name+": "+tool.Summary)
				} else {
					lines = append(lines, "- "+tool.Name)
				}
			}
		case len(tools) > 1:
			names := make([]string, len(tools))
			for i, tool := range tools {
				names[i] = tool.Name
			}
			lines = []string{strings.Join(names, ", ")}
		default:
			lines = []string{"- " + tools[0].Name}
		}
		if len(tools) == 1 {
			return strings.Join(lines, "\n")
		}
		return strings.Join(append([]string{fmt.Sprintf("%s tools (%d):", label, len(tools))}, lines...), "\n")
	}
	header := fmt.Sprintf("Deferred tool catalog (call schemas via `%s`, invoke via `%s`):", DescribeTool, CallTool)
	compose := func(forms map[string]Form) string {
		var singles []string
		blocks := map[string]string{}
		for _, label := range labels {
			if len(byLabel[label]) == 1 && forms[label] != Groups {
				singles = append(singles, render(label, forms[label]))
			} else {
				blocks[label] = render(label, forms[label])
			}
		}
		for _, server := range hidden {
			if _, taken := blocks[server.Name]; !taken {
				blocks[server.Name] = fmt.Sprintf("%s (%d tools unavailable: %s)", server.Name, server.Tools, server.Reason)
			}
		}
		ordered := make([]string, 0, len(blocks))
		for label := range blocks {
			ordered = append(ordered, label)
		}
		slices.Sort(ordered)
		parts := append([]string{header}, singles...)
		for _, label := range ordered {
			parts = append(parts, blocks[label])
		}
		return strings.Join(parts, "\n")
	}
	fits := func(text string) bool { return count(text) <= budget }
	every := func(form Form) map[string]Form {
		forms := map[string]Form{}
		for _, label := range labels {
			forms[label] = form
		}
		return forms
	}
	for _, form := range []Form{Full, Names} {
		if text := compose(every(form)); fits(text) {
			return text, form
		}
	}
	// Summarize the largest groups first while keeping smaller groups detailed if they fit.
	bySize := slices.Clone(labels)
	slices.SortStableFunc(bySize, func(a, b string) int {
		if la, lb := utf8.RuneCountInString(render(a, Names)), utf8.RuneCountInString(render(b, Names)); la != lb {
			return lb - la
		}
		return strings.Compare(a, b)
	})
	summarized := map[string]bool{}
	for _, label := range bySize {
		summarized[label] = true
		for _, rest := range []Form{Full, Names} {
			forms := map[string]Form{}
			for _, other := range labels {
				forms[other] = rest
				if summarized[other] {
					forms[other] = Groups
				}
			}
			if text := compose(forms); fits(text) {
				if len(summarized) == len(labels) {
					return text, Groups
				}
				return text, Mixed
			}
		}
	}
	if always && len(labels)+len(hidden) > 0 {
		return compose(every(Groups)), Groups
	}
	return "", None
}
