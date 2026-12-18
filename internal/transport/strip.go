package transport

import (
	"regexp"
	"strings"
	"sync"
)

// XML tag names some models use to emit inline tool calls in response text.
var toolCallTags = []string{"tool_call", "tool_calls", "tool_result", "function_call", "function_calls", "toolcall"}

// Character-class building blocks matching Unicode letters, digits, and whitespace.
const (
	wordChars  = `\p{L}\p{N}_`
	spaceChars = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\p{Z}`
	// Attributes following an opening tag name up to its closing '>'.
	tagRest = `(?:[^` + wordChars + `>][^>]*)?>`
	// Optional XML namespace prefix on tool-call tags (e.g. <ns:function_calls>).
	namespace = `(?:[` + wordChars + `.-]+:)?`
)

// Patterns that strip reasoning and tool-call markup, compiled on first use. Those naming ThinkTags or toolCallTags join the names
// inside their own builders.
var (
	reasoningOpen = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)<(?:` + alternatives(ThinkTags) + `)[^>]*>`)
	})
	toolCallBlocks = sync.OnceValue(func() []*regexp.Regexp { return closedBlocks(toolCallTags) })
	functionOpen   = compiled(`(?i)<function`)
	namedFunction  = compiled(`(?is)\A[ \t]*<function[^` + wordChars + `>](?:[^>]*[^` + wordChars + `>])?name[` + spaceChars +
		`]*=[^>]*>.*?</function>`)
	unterminatedReasoning = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?is)(?:\A|\n)[ \t]*<(?:` + alternatives(ThinkTags) + `)` + tagRest + `.*`)
	})
	orphanReasoning = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)</?(?:` + alternatives(ThinkTags) + `)>[` + spaceChars + `]*`)
	})
	strayCallClosers = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)</` + namespace + `(?:` + alternatives(toolCallTags) + `|function)>[` + spaceChars + `]*`)
	})
	callMarkup = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)<` + namespace + `(?:` + alternatives(toolCallTags) + `)|arg_(?:key|value)`)
	})
	unterminatedCall = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?is)\A[ \t]*<` + namespace + `(?:` + alternatives(toolCallTags) + `)` + tagRest)
	})
	argumentLine = compiled(`(?i)\A[ \t]*[` + wordChars + `.:-]*</?arg_(?:key|value)(?:[^` + wordChars + `]|\z)`)
	argumentEnd  = compiled(`(?i)\A[^<]*</arg_(?:key|value)>[ \t\r]*\z`)
)

// alternatives joins names into a regex alternation of literal patterns.
func alternatives(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return strings.Join(quoted, "|")
}

// closedBlocks builds case-insensitive regexes matching closed XML blocks for each tag name (including namespaces).
func closedBlocks(names []string) []*regexp.Regexp {
	patterns := make([]*regexp.Regexp, len(names))
	for i, name := range names {
		quoted := regexp.QuoteMeta(name)
		patterns[i] = regexp.MustCompile(`(?is)<` + namespace + quoted + tagRest + `.*?</` + namespace + quoted + `>`)
	}
	return patterns
}

// OpensReasoning reports whether text contains an opening tag from ThinkTags (case-insensitive).
func OpensReasoning(text string) bool {
	return reasoningOpen().MatchString(text)
}

// StripReasoning removes closed/unterminated reasoning blocks, tool-call XML markup,
// stray closing tags, and partial arg_key/arg_value fragments from text.
func StripReasoning(text string) string {
	if text == "" {
		return ""
	}
	for _, pattern := range reasoningTags().inline {
		text = pattern.ReplaceAllLiteralString(text, "")
	}
	for _, pattern := range toolCallBlocks() {
		text = pattern.ReplaceAllLiteralString(text, "")
	}
	text = withoutNamedFunctions(text)
	text = unterminatedReasoning().ReplaceAllLiteralString(text, "")
	text = orphanReasoning().ReplaceAllLiteralString(text, "")
	text = strayCallClosers().ReplaceAllLiteralString(text, "")
	return withoutOpenCalls(text)
}

// withoutNamedFunctions removes <function ... name=...>...</function> blocks at the start of text or after [.!?:] or newlines.
func withoutNamedFunctions(text string) string {
	if !functionOpen().MatchString(text) {
		return text
	}
	var out strings.Builder
	kept := 0
	for at := 0; at < len(text); at++ {
		if at > 0 && strings.IndexByte("\n\r.!?:", text[at-1]) < 0 {
			continue
		}
		rest := strings.TrimLeft(text[at:], " \t")
		if len(rest) < len("<function") || !strings.EqualFold(rest[:len("<function")], "<function") {
			continue
		}
		if found := namedFunction().FindStringIndex(text[at:]); found != nil {
			out.WriteString(text[kept:at])
			kept = at + found[1]
			at = kept - 1
		}
	}
	out.WriteString(text[kept:])
	return out.String()
}

// withoutOpenCalls removes line-start unclosed tool calls through EOF and lines matching arg_key/arg_value fragments.
func withoutOpenCalls(text string) string {
	if !callMarkup().MatchString(text) {
		return text
	}
	var out strings.Builder
	kept := 0
	for at := 0; at < len(text); {
		if end, ok := openCall(text, at); ok {
			out.WriteString(text[kept:at])
			kept, at = end, end
			continue
		}
		next := strings.IndexByte(text[at+1:], '\n')
		if next < 0 {
			break
		}
		at += 1 + next
	}
	out.WriteString(text[kept:])
	return out.String()
}

// openCall checks whether an unclosed tool call or argument fragment begins at at (index 0 or newline).
func openCall(text string, at int) (int, bool) {
	var starts []int
	if at == 0 {
		starts = append(starts, 0)
	}
	if text[at] == '\n' {
		starts = append(starts, at+1)
	}
	for _, from := range starts {
		if strings.HasPrefix(strings.TrimLeft(text[from:], " \t"), "<") && unterminatedCall().MatchString(text[from:]) {
			return len(text), true
		}
	}
	for _, kind := range []*regexp.Regexp{argumentLine(), argumentEnd()} {
		for _, from := range starts {
			line, _, _ := strings.Cut(text[from:], "\n")
			if kind.MatchString(line) {
				return from + len(line), true
			}
		}
	}
	return 0, false
}
