package detect

import (
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Characters of carried code (env -S strings, -c payloads, eval code) the deny walk reads per character of the command. Each payload is
// read whole again, so a chain of carriers would cost the square of its length without a bound; one whole read per eval level the walk
// follows, and one more, lets a benign chain at the limit be read through
const denyWorkPerChar = maxEvalNesting + 1

// Hands each spelling the always-deny rules are matched against to each, until it returns false: first the spellings the floors read,
// then every command word the command runs with the arguments after it, as written and with quotes removed as the shell removes them,
// the argv an env -S string, a -c payload or eval code runs included. Each of the two reads has a budget of its own. False when a read ran
// out of its budget or left code unread (eval nested past the limit, the work bound spent) before each stopped it, which must be refused
// rather than taken for matching no rule
func (r *Reader) ReadDeny(command string, each func(variant string) bool) (complete bool) {
	var capped []string
	stopped := false
	floored := shell.New(command)
	if floored.Run(func() {
		for _, variant := range r.variants(floored, command, 0, &capped, true) {
			if !each(variant) {
				stopped = true
				return
			}
		}
	}) != nil {
		return false
	}
	if stopped {
		return true
	}
	projected := shell.New(command)
	if projected.Run(func() { stopped = !r.projections(projected, command, &capped, each) }) != nil {
		return false
	}
	return stopped || len(capped) == 0
}

// Walks the executable projections of the command, handing each to each: false as soon as each returns false. Each command word of the
// command, of its heredoc bodies a shell runs, and of every env -S string, -c payload and eval code it carries, is put at the start of a
// candidate with the arguments after it, its basename too, the arguments' quote state read on the text as written and never parsed again
// once normalized. A source past the work bound is appended to capped and ends the walk
func (r *Reader) projections(l shell.Lexer, command string, capped *[]string, each func(string) bool) bool {
	// Heredoc bodies are masked first and $'...' decoded after, so a $'...' inside a body stays data
	var roots []string
	root := map[string]bool{}
	for _, source := range heredocSources(l, command, true) {
		if decoded := shell.ExpandANSIC(source); !root[decoded] {
			root[decoded] = true
			roots = append(roots, decoded)
		}
	}
	pending := make([]payload, 0, len(roots))
	for _, source := range roots {
		pending = append(pending, payload{text: source})
	}
	seen := map[string]bool{}
	work := denyWorkPerChar*utf8.RuneCountInString(command) + 1024
	for len(pending) > 0 {
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		source := next.text
		if seen[source] {
			continue
		}
		seen[source] = true
		if !root[source] {
			if work -= utf8.RuneCountInString(source); work < 0 {
				*capped = append(*capped, source)
				return true
			}
		}
		for span := range l.CommandWords(source) {
			segment := l.CommandAt(source, span.Start)
			executable := l.Deobfuscate(span.Word)
			tail := ""
			if n := span.End - span.Start; n <= len(segment) {
				tail = segment[n:]
			}
			tail, bare := projectedTail(l, tail)
			names := []string{executable}
			if name := shell.Base(executable); name != executable {
				names = append(names, name)
			}
			for _, name := range names {
				candidate := name + tail
				// Text matching applies only once the executable is found: the rewritten quotes are never parsed again
				if !each(candidate) || !each(name+bare) || !each(r.normalize(l, candidate)) {
					return false
				}
			}
			if shell.Base(executable) != "env" {
				continue
			}
			// An env -S string holding a ${NAME} the walk cannot resolve still splits into the argv env runs
			if tokens, ok := shell.SegmentTokens(segment, 0); ok && len(tokens) > 0 {
				if carried, ok := l.EnvSplit(tokens, true, capped); ok && carried != "" {
					pending = append(pending, payload{text: carried, depth: next.depth})
				}
			}
		}
		// -c payloads and eval code, eval nesting bounded as on the floors: a source whose deeper eval code was not read lands in capped
		pending = append(pending, nestedPayloads(l, source, next.depth, capped)...)
	}
	return true
}

// The arguments after a command word with each run of unquoted blanks made one space, quoted prose kept as it is, and the same with the
// quotes removed as the shell removes them, so `git "status"` meets a `git status` rule
func projectedTail(l shell.Lexer, tail string) (string, string) {
	var parts, bare strings.Builder
	spaced := false
	for st := range l.Scan(tail, 0, -1, shell.Options{}) {
		if st.Kind == shell.Char && st.Quote == 0 {
			if c, _ := utf8.DecodeRuneInString(tail[st.I:]); strs.Space(c) {
				if !spaced {
					parts.WriteByte(' ')
					bare.WriteByte(' ')
					spaced = true
				}
				continue
			}
		}
		text := tail[st.I:st.J]
		parts.WriteString(text)
		spaced = text == " "
		switch st.Kind {
		case shell.Escape:
			bare.WriteString(dequotedEscape(tail[st.I+1:st.J], st.Quote))
		case shell.QuoteMark:
		default:
			bare.WriteString(text)
		}
	}
	return parts.String(), bare.String()
}

// What a backslash escape of char leaves once the shell removes quotes: an escaped line break goes, outside quotes the character stays,
// and inside double quotes only $, a backtick, " and \ lose the backslash
func dequotedEscape(char string, quote byte) string {
	if char == "\n" {
		return ""
	}
	switch {
	case quote == 0, char == "$", char == "`", char == `"`, char == `\`:
		return char
	}
	return `\` + char
}
