package toolsearch

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// How much of the tools found by search a listing names, from the most to none
type Form string

const (
	// Every tool by its name and the first sentence of its description
	Full Form = "full"
	// Every tool by its name alone
	Names Form = "names"
	// The larger groups by their size alone, the others by their tools
	Mixed Form = "mixed"
	// Every group by its size alone
	Groups Form = "groups"
	// Nothing
	None Form = "none"
)

// Longest summary of a tool a listing gives, its first sentence cut on a word
const SummaryChars = 80

// Characters a token is taken to be where no counter counts them, which errs toward fewer tokens
const CharsPerToken = 4.0

// Estimate returns the text's token count, estimated from its length.
func Estimate(text string) int {
	return int(math.Ceil(float64(utf8.RuneCountInString(text)) / CharsPerToken))
}

// Short returns a description's first sentence for a model-facing listing, with runs of space collapsed, cut on a word to fit the listing's
// per-entry context budget, and ended with "..." when cut.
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

// End of the first sentence of the text, past its closing mark: a full stop, question or exclamation mark before a space or the end, never
// the one closing e.g, i.e or etc; 0 when the text has none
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

// Whether the text ends with e.g, i.e or etc as a word of its own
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

// Whether a character is of a word, as a regular expression's word boundary reads it
func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Pc, r)
}

// A group of tools a listing names together, such as those of one MCP server
type Group struct {
	Label string
	Tools []Listed
}

// A tool a listing names, with the summary of its description
type Listed struct {
	Name, Summary string
}

// A server set up for the profile whose every tool can't run now, which the listing names so the model does not take its tools for missing
type Hidden struct {
	Name string
	// How many tools it has, and why they can't run, a sentence
	Tools  int
	Reason string
}

// The listing of the tools found by search that fits the budget of tokens as the count counts them: every tool with its summary, otherwise
// every tool by name, otherwise the largest groups summarized first, otherwise every group summarized. Empty when not even that fits,
// unless always is set, when every group is summarized whatever it takes. With the form it took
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
	// The groups longest by their names are summarized first, the others kept as whole as they fit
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
