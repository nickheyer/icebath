package detect

import (
	"cmp"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum carried code runes (env -S strings, -c payloads, eval code) read per command rune.
// Allowing one full pass per eval nesting level plus one extra prevents quadratic rescans while covering benign chains at the limit.
const denyWorkPerChar = maxEvalNesting + 1

// ReadDeny passes each command variant matched by always-deny rules to each until it returns false.
// It scans hardline floor variants first, then projected executable commands with and without shell quote removal.
// Returns false if either pass exhausts its budget or hits an eval nesting limit before each returns false.
// The construct the walk could not read is kept for DenyUnread.
func (r *Reader) ReadDeny(command string, each func(variant string) bool) (complete bool) {
	var capped []string
	stopped := false
	floored, projected := shell.NewIn(command, r.carried), shell.NewIn(command, r.carried)
	defer func() { r.denials[command] = cmp.Or(floored.Incomplete(), projected.Incomplete()) }()
	if floored.Run(func() {
		for variant := range r.variantSeq(floored, command, 0, &capped, true) {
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
	if projected.Run(func() { stopped = !r.projections(projected, command, &capped, each) }) != nil {
		return false
	}
	return stopped || len(capped) == 0
}

// DenyUnread returns the unanalyzable construct encountered during the last ReadDeny scan (such as unseen stdin, a dynamic command,
// or an analysis bound), or "" if the command was fully scanned. Commands hidden from Blocked rules require interactive user approval.
func (r *Reader) DenyUnread(command string) string {
	return r.denials[command]
}

// projections walks executable commands across heredoc-filtered sources, env -S strings, -c payloads, and eval code.
// Sources exceeding the work budget are appended to capped to fail closed.
func (r *Reader) projections(l shell.Lexer, command string, capped *[]string, each func(string) bool) bool {
	// Mask heredoc bodies before decoding $'...' so $'...' inside heredoc data stays passive.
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
		// Evaluates each expanded command variant as a separate command.
		for _, resolved := range l.Resolved(source) {
			pending = append(pending, payload{text: resolved, depth: next.depth})
		}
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
				// Only run text matching once the executable is isolated so normalized variants are not re-parsed.
				if !each(candidate) || !each(name+bare) || !each(r.normalize(l, candidate)) {
					return false
				}
			}
			if _, wrapper := shell.WrapperName(executable); !wrapper {
				continue
			}
			// Extract command strings passed to shells by wrappers under all option interpretations (su -c, flock -c, watch, ssh, script -c,
			// tmux, etc.) plus find -exec arguments with {} substituted. CommandWords already handles direct wrapper commands. Blocked rules
			// also apply to commands targeting remote hosts or containers.
			var carried []string
			for _, wrapped := range l.WrappedText(source[:max(span.Limit, span.End)], span.Start) {
				if wrapped.Run.Shell || wrapped.Run.Fill != "" {
					carried = append(carried, wrapped.Text)
				}
			}
			if base, _ := shell.WrapperName(executable); base == "env" {
				// Split unresolved env -S strings containing ${NAME} into the argv env executes.
				if words, ok := l.SpanWords(source, span); ok && len(words) > 0 {
					tokens := shell.Values(words)
					if split, _ := l.EnvSplit(tokens, true, capped); split != "" {
						carried = append(carried, split)
					}
				}
			}
			for _, text := range carried {
				pending = append(pending, payload{text: text, depth: next.depth})
			}
		}
		// Collect -c payloads and nested eval code, appending deeper unread eval sources to capped.
		pending = append(pending, nestedPayloads(l, source, next.depth, capped)...)
	}
	return true
}

// projectedTail normalizes unquoted whitespace runs in tail and returns both the original-quote form and a shell-dequoted form.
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

// dequotedEscape returns the unquoted result of a backslash escape (newlines vanish, and double quotes only unescape $, `, ", and \).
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
