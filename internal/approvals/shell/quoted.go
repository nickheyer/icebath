package shell

import (
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// The shell removes the quotes of rm '-rf' X before rm reads its argv, while the rules anchor flags on blanks, so the quoted spelling
// would match nothing. One more variant is read beside the faithful ones, in which a quoted word loses its quotes only where the shell
// itself sees a command word (k'ill', sudo 'rm', as the command-word walker finds them) or an option word (unquoted text starting with -:
// '-rf', --'hard', -r'f'). File names, -name patterns, messages and subcommands keep their quotes, and heredoc bodies and redirection
// targets stay as written. A word loses its quotes only when its quoted text is plain characters, so the rewrite is the very word the
// shell passes: '-rf /' stays quoted, as unquoted it would split

// Unquoted characters that end a shell word
const quotedBreaks = " \t\r\n;&|()<>"

// Words a command word spelled with quotes keeps them for: unquoted it would be a reserved word, not the program the shell runs
var quotedReserved = map[string]bool{"if": true, "then": true, "else": true, "elif": true, "fi": true, "for": true, "while": true,
	"until": true, "do": true, "done": true, "case": true, "esac": true, "in": true, "function": true, "select": true, "time": true,
	"coproc": true}

// Characters of the unquoted text kept to tell an option or a command word apart
const quotedValueRunes = 64

// One shell word being read: its pieces of output, where its quote characters sit among them, and whether dropping them leaves the same
// word
type quotedWord struct {
	// Offsets that may name the word: where it starts, and two before that when a backslash line break leads it
	keys   []int
	pieces []string
	// Indexes into pieces of each quote character
	quotes []int
	// Every character inside quotes is one whose quoting changes nothing, and no substitution or $ is in the word
	plain bool
	// The first characters of the word with its quotes removed
	value string
	runes int
}

// Whether the character is one a quote around it never changes
func quotedLiteral(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("_./:@%+=,-", r)
}

// Word as written, or without its quotes when it is an option or a command word. starts gives the command-word starts and is asked only
// here. A redirection target is a file name and keeps its quotes
func (w *quotedWord) text(starts func() map[int]bool, target bool) string {
	if len(w.quotes) > 0 && w.plain && !target && (strings.HasPrefix(w.value, "-") || w.command(starts)) {
		for _, i := range w.quotes {
			w.pieces[i] = ""
		}
	}
	return strings.Join(w.pieces, "")
}

// Whether the word stands where the shell reads a command word and unquoted would still be one, neither an assignment nor a reserved word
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

// Script with every $((...)) blanked byte by byte, its offsets kept: a << inside one is a shift, not a heredoc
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

// Appends the script text[start:end] to out with its command and option words unquoted and its heredoc bodies as written. false when its
// words can't be told apart: a heredoc that can't be parsed or never ends, or a quote left open, which the shell rejects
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
		// The terminator line belongs to the heredoc too: it is never a word of the command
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

// rewrite for a stretch that holds no heredoc body. Each substitution in it is rewritten one nesting level deeper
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
			// The target of a < or > follows the blanks after it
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
			// Arithmetic, not a script
			word.pieces = append(word.pieces, text[i:j])
			word.plain = false
		case step.Kind == Subst:
			// A $(...) or backtick body is a script of its own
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

// The command with its quoted command and option words unquoted (rm '-rf' X, kill -9 '-1', git reset "--hard"), start-marked like the
// faithful variant and passed through normalize, the detector's own normalizer. Empty when nothing unquotes or the words can't be told
// apart. Heredoc bodies are blanked first, their line breaks kept, so their quotes can't throw the walker off, and the $'...' words a body
// hid from the caller's expansion are expanded. A body inside a substitution is found again when that substitution is rewritten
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
	// Unquoting only drops quote characters, so the same length means nothing was unquoted. Characters are counted as Python's len counts
	unquoted := strings.Join(pieces, "")
	if utf8.RuneCountInString(unquoted) == utf8.RuneCountInString(scanned) {
		return ""
	}
	return normalize(l.Mark(unquoted, " \n", nil))
}
