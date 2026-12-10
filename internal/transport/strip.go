package transport

import (
	"regexp"
	"strings"
)

// Tag names some models write their tool calls in inside the reply's text
var toolCallTags = []string{"tool_call", "tool_calls", "tool_result", "function_call", "function_calls", "toolcall"}

// Pattern pieces that match as a Python pattern's \w, \s and \b do, Unicode letters, digits and spaces included
const (
	wordChars  = `\p{L}\p{N}_`
	spaceChars = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\p{Z}`
	// Rest of an opening tag after a name that ends in a word character: attributes after a character that ends the name, then the >
	tagRest = `(?:[^` + wordChars + `>][^>]*)?>`
	// Namespace a model may put before a tool-call tag, as in <ns:function_calls>
	namespace = `(?:[` + wordChars + `.-]+:)?`
)

var (
	reasoningNames = alternatives(ThinkTags)
	toolCallNames  = alternatives(toolCallTags)
	reasoningOpen  = regexp.MustCompile(`(?i)<(?:` + reasoningNames + `)[^>]*>`)
	toolCallBlocks = closedBlocks(toolCallTags)
	functionOpen   = regexp.MustCompile(`(?i)<function`)
	namedFunction  = regexp.MustCompile(`(?is)\A[ \t]*<function[^` + wordChars + `>](?:[^>]*[^` + wordChars + `>])?name[` + spaceChars +
		`]*=[^>]*>.*?</function>`)
	unterminatedReasoning = regexp.MustCompile(`(?is)(?:\A|\n)[ \t]*<(?:` + reasoningNames + `)` + tagRest + `.*`)
	orphanReasoning       = regexp.MustCompile(`(?i)</?(?:` + reasoningNames + `)>[` + spaceChars + `]*`)
	strayCallClosers      = regexp.MustCompile(`(?i)</` + namespace + `(?:` + toolCallNames + `|function)>[` + spaceChars + `]*`)
	callMarkup            = regexp.MustCompile(`(?i)<` + namespace + `(?:` + toolCallNames + `)|arg_(?:key|value)`)
	unterminatedCall      = regexp.MustCompile(`(?is)\A[ \t]*<` + namespace + `(?:` + toolCallNames + `)` + tagRest)
	argumentLine          = regexp.MustCompile(`(?i)\A[ \t]*[` + wordChars + `.:-]*</?arg_(?:key|value)(?:[^` + wordChars + `]|\z)`)
	argumentEnd           = regexp.MustCompile(`(?i)\A[^<]*</arg_(?:key|value)>[ \t\r]*\z`)
)

// Names as the alternatives of a pattern, each matched as written
func alternatives(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return strings.Join(quoted, "|")
}

// One pattern a tool-call tag of a closed block of it, attributes and a namespace on either tag included
func closedBlocks(names []string) []*regexp.Regexp {
	patterns := make([]*regexp.Regexp, len(names))
	for i, name := range names {
		quoted := regexp.QuoteMeta(name)
		patterns[i] = regexp.MustCompile(`(?is)<` + namespace + quoted + tagRest + `.*?</` + namespace + quoted + `>`)
	}
	return patterns
}

// Whether the text holds the opening tag of a reasoning block of any tag of ThinkTags, case folded
func OpensReasoning(text string) bool {
	return reasoningOpen.MatchString(text)
}

// Text a model wrote without its reasoning, in this order: the closed blocks of every tag of ThinkTags, the tool-call blocks some models
// write as text, a named <function> block at the start of the text or after a line or sentence end, a reasoning block left open at a line
// start to the end of the text, stray reasoning tags, stray tool-call closers, then a tool call left open at a line start to the end of the
// text and the lines that are fragments of a call's arguments. Every tag is matched case folded
func StripReasoning(text string) string {
	if text == "" {
		return ""
	}
	for _, pattern := range inlineTags {
		text = pattern.ReplaceAllLiteralString(text, "")
	}
	for _, pattern := range toolCallBlocks {
		text = pattern.ReplaceAllLiteralString(text, "")
	}
	text = withoutNamedFunctions(text)
	text = unterminatedReasoning.ReplaceAllLiteralString(text, "")
	text = orphanReasoning.ReplaceAllLiteralString(text, "")
	text = strayCallClosers.ReplaceAllLiteralString(text, "")
	return withoutOpenCalls(text)
}

// Text without the <function ... name=...>...</function> blocks that start the text or follow a newline, a carriage return or one of .!?:,
// with the spaces and tabs before each
func withoutNamedFunctions(text string) string {
	if !functionOpen.MatchString(text) {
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
		if found := namedFunction.FindStringIndex(text[at:]); found != nil {
			out.WriteString(text[kept:at])
			kept = at + found[1]
			at = kept - 1
		}
	}
	out.WriteString(text[kept:])
	return out.String()
}

// Text without a tool call left open at a line start, cut with everything after it, and without each line that is a fragment of a call's
// arguments: one that opens with <arg_key> or <arg_value>, or a closing one, perhaps after a tool name, and one that ends in </arg_key> or
// </arg_value>. A line goes with the newline before it
func withoutOpenCalls(text string) string {
	if !callMarkup.MatchString(text) {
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

// End of what goes from at, the start of the text or a newline, when an open call or a fragment of its arguments starts there: each kind
// is tried at the start of the text, then after the newline, in the order an open call, a fragment opening a line, a line closing one
func openCall(text string, at int) (int, bool) {
	var starts []int
	if at == 0 {
		starts = append(starts, 0)
	}
	if text[at] == '\n' {
		starts = append(starts, at+1)
	}
	for _, from := range starts {
		if strings.HasPrefix(strings.TrimLeft(text[from:], " \t"), "<") && unterminatedCall.MatchString(text[from:]) {
			return len(text), true
		}
	}
	for _, kind := range []*regexp.Regexp{argumentLine, argumentEnd} {
		for _, from := range starts {
			line, _, _ := strings.Cut(text[from:], "\n")
			if kind.MatchString(line) {
				return from + len(line), true
			}
		}
	}
	return 0, false
}
