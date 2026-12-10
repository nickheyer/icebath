package shell

import (
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// Unquoted characters that delimit shell words.
const quotedBreaks = " \t\r\n;&|()<>"

// Reserved shell keywords that retain quotes when quoted in command position.
var quotedReserved = map[string]bool{"if": true, "then": true, "else": true, "elif": true, "fi": true, "for": true, "while": true,
	"until": true, "do": true, "done": true, "case": true, "esac": true, "in": true, "function": true, "select": true, "time": true,
	"coproc": true}

// Maximum unquoted prefix runes inspected to classify a word as a command or option.
const quotedValueRunes = 64

// quotedWord tracks a shell word's segments and quote indices for selective unquoting.
type quotedWord struct {
	// Candidate start offsets (word start, and two bytes earlier after a line continuation).
	keys   []int
	pieces []string
	// Indices in pieces containing quote characters.
	quotes []int
	// True when quoted characters are all literal and the word contains no $ or substitution.
	plain bool
	// Prefix of the word with quotes removed.
	value string
	runes int
}

// quotedLiteral reports whether r is safe to unquote without altering shell semantics.
func quotedLiteral(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("_./:@%+=,-", r)
}

// text returns the word, dropping quotes when it is an option or command word and not a redirection target.
func (w *quotedWord) text(starts func() map[int]bool, target bool) string {
	if len(w.quotes) > 0 && w.plain && !target && (strings.HasPrefix(w.value, "-") || w.command(starts)) {
		for _, i := range w.quotes {
			w.pieces[i] = ""
		}
	}
	return strings.Join(w.pieces, "")
}

// command reports whether the word is in command position and would remain a command if unquoted.
func (w *quotedWord) command(starts func() map[int]bool) bool {
	known := false
	for _, key := range w.keys {
		if starts()[key] {
			known = true
			break
		}
	}
	return known && !Assigns(w.value) && !quotedReserved[w.value]
}

// blankArithmetic blanks $((...)) arithmetic expressions byte-for-byte so << inside them is not parsed as a heredoc.
func (l Lexer) blankArithmetic(script string) string {
	l.Enter()
	defer l.Leave()
	var out []byte
	for step := range l.Scan(script, 0, -1, Options{Unquoted: true, Quoted: true}) {
		if step.Kind != Subst {
			continue
		}
		if out == nil {
			out = []byte(script)
		}
		if strings.HasPrefix(script[step.I:], "$((") {
			for k := step.I; k < step.J; k++ {
				out[k] = ' '
			}
			continue
		}
		body := step.I + 1
		if strings.HasPrefix(script[step.I:], "$(") {
			body = step.I + 2
		}
		copy(out[body:step.J-1], l.blankArithmetic(script[body:step.J-1]))
	}
	if out == nil {
		return script
	}
	return string(out)
}

// rewrite appends unquoted script segments of text[start:end] to out while preserving heredoc bodies.
// Returns false if heredoc boundaries or quotes cannot be resolved cleanly.
func (l Lexer) rewrite(text string, starts func() map[int]bool, start, end int, out *[]string) bool {
	l.Enter()
	defer l.Leave()
	script := text[start:end]
	var bodies [][2]int
	if strings.Contains(script, "<<") {
		source := script
		if strings.Contains(script, "$((") {
			source = l.blankArithmetic(script)
		}
		var ok bool
		if bodies, ok = terminal.HeredocBodies(source); !ok {
			return false
		}
	}
	cursor := start
	for k := 0; k <= len(bodies); k++ {
		bodyStart, bodyEnd := end, end
		if k < len(bodies) {
			bodyStart, bodyEnd = start+bodies[k][0], start+bodies[k][1]
		}
		if !l.rewriteWords(text, starts, cursor, bodyStart, out) {
			return false
		}
		// Keep the heredoc terminator line out of command unquoting.
		terminatorEnd := end
		if bodyEnd < end {
			if n := strings.IndexByte(text[bodyEnd:end], '\n'); n >= 0 {
				terminatorEnd = bodyEnd + n
			}
		}
		*out = append(*out, text[bodyStart:terminatorEnd])
		cursor = terminatorEnd
	}
	return true
}

// rewriteWords processes a slice without heredoc bodies and recurses into command substitutions.
func (l Lexer) rewriteWords(text string, starts func() map[int]bool, start, end int, out *[]string) bool {
	var word *quotedWord
	target, closed := false, true
	for step := range l.Scan(text, start, end, Options{Unquoted: true, Quoted: true, Comments: true}) {
		i, j := step.I, step.J
		if step.Kind == Char && step.Quote == 0 && strings.IndexByte(quotedBreaks, text[i]) >= 0 {
			if word != nil {
				*out = append(*out, word.text(starts, target))
				word, target = nil, false
			}
			// Following word after < or > is a redirection target.
			target = target || text[i] == '<' || text[i] == '>'
			*out = append(*out, text[i:j])
			continue
		}
		if step.Kind == Comment || word == nil && step.Kind == Escape && text[i+1] == '\n' {
			*out = append(*out, text[i:j])
			continue
		}
		if word == nil {
			word = &quotedWord{keys: []int{i}, plain: true}
			if n := len(*out); n > 0 && strings.HasPrefix((*out)[n-1], "\\\n") {
				word.keys = append(word.keys, i-2)
			}
		}
		switch {
		case step.Kind == QuoteMark:
			closed = step.Quote != 0
			word.quotes = append(word.quotes, len(word.pieces))
			word.pieces = append(word.pieces, text[i:j])
		case step.Kind == Subst && strings.HasPrefix(text[i:], "$(("):
			// Arithmetic expression, not a command script.
			word.pieces = append(word.pieces, text[i:j])
			word.plain = false
		case step.Kind == Subst:
			// Recurse into $(...) or backtick command substitution bodies.
			body := i + 1
			if strings.HasPrefix(text[i:], "$(") {
				body = i + 2
			}
			word.pieces = append(word.pieces, text[i:body])
			if !l.rewrite(text, starts, body, j-1, &word.pieces) {
				return false
			}
			word.pieces = append(word.pieces, text[j-1:j])
			word.plain = false
		default:
			word.pieces = append(word.pieces, text[i:j])
			at := i
			if step.Kind == Escape {
				at = i + 1
			}
			r, size := utf8.DecodeRuneInString(text[at:])
			if step.Quote != 0 && (step.Kind == Escape || !quotedLiteral(r)) || r == '$' || r == '`' {
				word.plain = false
			}
			if word.runes < quotedValueRunes && !(step.Kind == Escape && r == '\n') {
				word.value += text[at : at+size]
				word.runes++
			}
		}
	}
	if word != nil {
		*out = append(*out, word.text(starts, target))
	}
	return closed
}

// UnquotedWords removes literal quotes from command and option words (e.g., rm '-rf' X) and passes the result through normalize.
// Returns empty if nothing changed or if quotes/heredocs are malformed.
func (l Lexer) UnquotedWords(command string, normalize func(string) string) string {
	if !strings.ContainsAny(command, `'"`) {
		return ""
	}
	source := command
	if strings.Contains(command, "$((") {
		source = l.blankArithmetic(command)
	}
	bodies, ok := terminal.HeredocBodies(source)
	if !ok {
		return ""
	}
	blanked := command
	if len(bodies) > 0 {
		out := []byte(command)
		for _, body := range bodies {
			for k := body[0]; k < body[1]; k++ {
				if out[k] != '\n' {
					out[k] = ' '
				}
			}
		}
		blanked = string(out)
	}
	scanned := l.MaskQuotedNewlines(ExpandANSIC(blanked))
	var words map[int]bool
	starts := func() map[int]bool {
		if words == nil {
			words = map[int]bool{}
			for word := range l.CommandWords(scanned) {
				words[word.Start] = true
			}
		}
		return words
	}
	var pieces []string
	if !l.rewrite(scanned, starts, 0, len(scanned), &pieces) {
		return ""
	}
	// Unquoting only removes quote characters, so an identical rune count means no quotes were dropped.
	unquoted := strings.Join(pieces, "")
	if utf8.RuneCountInString(unquoted) == utf8.RuneCountInString(scanned) {
		return ""
	}
	return normalize(l.Mark(unquoted, " \n", nil))
}
