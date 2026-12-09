package shell

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Whether b is an ASCII character Python's str.isspace accepts
func SpaceByte(b byte) bool {
	return b < utf8.RuneSelf && strs.Space(rune(b))
}

// Index of the backtick closing the one at i, skipping escaped ones, or -1
func backtickFrom(segment string, i int) int {
	j := strings.IndexByte(segment[i+1:], '`')
	if j < 0 {
		return -1
	}
	j += i + 1
	for segment[j-1] == '\\' {
		k := strings.IndexByte(segment[j+1:], '`')
		if k < 0 {
			return -1
		}
		j += k + 1
	}
	return j
}

// Text with every raw newline and carriage return inside quotes turned into a space, for detection only. A quoted line break is data to
// the shell, yet rules anchored at a line start read every one as a command start. A comment's apostrophe opens no quote, and a $(...) or
// backtick inside double quotes runs, so its body is read again with a quote state of its own and a line break that ends a command there
// stays. An unclosed quote takes every line break after it, as the shell would, so masking them hides nothing the shell runs
func (l Lexer) MaskQuotedNewlines(text string) string {
	if !strings.ContainsAny(text, "\n\r") {
		return text
	}
	return l.maskNewlines(text, 0, len(text))
}

func (l Lexer) maskNewlines(text string, start, end int) string {
	l.Enter()
	defer l.Leave()
	var b strings.Builder
	for st := range l.Scan(text, start, end, Options{Quoted: true, Comments: true}) {
		switch {
		case st.Kind == Subst:
			body := st.I + 1
			if strings.HasPrefix(text[st.I:], "$(") {
				body = st.I + 2
			}
			bodyEnd := st.J - 1
			b.WriteString(text[st.I:body])
			b.WriteString(l.maskNewlines(text, body, bodyEnd))
			b.WriteString(text[bodyEnd:st.J])
		case st.Quote != 0 && st.Kind == Char && (text[st.I] == '\n' || text[st.I] == '\r'):
			b.WriteByte(' ')
		default:
			b.WriteString(text[st.I:st.J])
		}
	}
	return b.String()
}

// Text with quoted prose blanked, a space for each character, for rules that match anywhere. The quotes stay, and so do substitutions
// inside double quotes, which the shell runs. An unclosed quote blanks to the end, which hides nothing the shell would run
func (l Lexer) MaskProse(text string) string {
	var b strings.Builder
	for st := range l.Scan(text, 0, -1, Options{Quoted: true, NaiveBacktick: true}) {
		if st.Quote == 0 || st.Kind == QuoteMark || st.Kind == Subst {
			b.WriteString(text[st.I:st.J])
		} else {
			b.WriteString(strings.Repeat(" ", utf8.RuneCountInString(text[st.I:st.J])))
		}
	}
	return b.String()
}

// One word of a simple command, as the shell hands it over, and where it sits
type Token struct {
	Value      string
	Start, End int
	// Single quoted whole, so the shell hands it over as it is
	Inert bool
}

// Words of the simple command from start with where each sits, false on quoting that doesn't close or a backslash with nothing after
// it. The command ends at an unquoted ;, |, & or newline, or at the ) or backtick that closes the substitution it sits in
func (l Lexer) SpannedTokens(segment string, start int) ([]Token, bool) {
	var tokens []Token
	var value strings.Builder
	tokenStart := -1
	var quote byte
	// $( nesting opened after start, whose ) closes it rather than the substitution the command sits in, and a backtick opened after
	// start, whose closer is its own
	depth, inBacktick := 0, false
	flush := func(end int) {
		raw := segment[tokenStart:end]
		// Only a wholly single-quoted word is data: double quotes still run $() and backticks, and so do bare words
		inert := strings.HasPrefix(raw, "'") && strings.HasSuffix(raw, "'") || strings.Contains(raw, "='") && strings.HasSuffix(raw, "'")
		tokens = append(tokens, Token{value.String(), tokenStart, end, inert})
	}
	endAt := len(segment)
	for st := range l.Scan(segment, start, -1, Options{}) {
		ch, _ := runeAt(segment, st.I)
		if st.Kind == Char && quote == 0 {
			if strs.Space(ch) && ch != '\n' {
				if tokenStart >= 0 {
					flush(st.I)
					value.Reset()
					tokenStart = -1
				}
				continue
			}
			stop := false
			switch {
			case strings.HasPrefix(segment[st.I:], "$("):
				depth++
			case ch == '`':
				switch {
				case inBacktick:
					inBacktick = false
				case depth == 0 && backtickFrom(segment, st.I) < 0:
					endAt, stop = st.I, true
				default:
					inBacktick = true
				}
			case ch == ')':
				if depth == 0 {
					endAt, stop = st.I, true
				} else {
					depth--
				}
			case strings.ContainsRune(";|&\n", ch):
				endAt, stop = st.I, true
			}
			if stop {
				break
			}
		}
		if tokenStart < 0 {
			tokenStart = st.I
		}
		switch {
		case st.Kind == QuoteMark:
			if quote != 0 {
				quote = 0
			} else {
				quote = byte(ch)
			}
		case st.Kind == Escape:
			value.WriteString(segment[st.I+1 : st.J])
		case ch == '\\' && quote == 0:
			return nil, false
		default:
			value.WriteString(segment[st.I:st.J])
		}
	}
	if quote != 0 {
		return nil, false
	}
	if tokenStart >= 0 {
		flush(endAt)
	}
	return tokens, true
}

var (
	// grep options whose value is the next word unless an = carries it
	grepArgOptions = strs.Set("--after-context", "--before-context", "--binary-files", "--context", "--directories", "--devices", "--exclude",
		"--exclude-dir", "--exclude-from", "--include", "--label", "--max-count", "--regexp", "--file")
	// grep short options whose value is the rest of the bundle, or the next word when they end it
	grepArgLetters = "ABCDdefm"
)

// Where the quoted grep -P pattern operands of the command sit, true when a grep in it can't be read surely, so no text is hidden on an
// uncertain reading
func (l Lexer) grepPatterns(command string) ([][2]int, bool) {
	var spans [][2]int
	offset := 0
	for segment := range l.Segments(command) {
		at := offset + strings.Index(command[offset:], segment)
		offset = at + len(segment)
		for ws := range l.CommandWords(segment) {
			if name := strings.ToLower(Base(l.Deobfuscate(ws.Word))); name != "grep" && name != "egrep" {
				continue
			}
			tokens, ok := l.SpannedTokens(segment, ws.Start)
			if !ok {
				return nil, true
			}
			var args []Token
			if len(tokens) > 0 {
				args = tokens[1:]
			}
			var patterns []int
			pcre, explicit, operand, options := false, false, -1, true
			for i := 0; i < len(args); i++ {
				arg := args[i].Value
				switch {
				case options && arg == "--":
					options = false
				case options && strings.HasPrefix(arg, "--"):
					option, _, equals := strings.Cut(arg, "=")
					pcre = pcre || option == "--perl-regexp"
					explicit = explicit || option == "--regexp" || option == "--file"
					next := grepArgOptions[option] && !equals
					if next && i+1 >= len(args) {
						return nil, true
					}
					if option == "--regexp" {
						if next {
							patterns = append(patterns, i+1)
						} else {
							patterns = append(patterns, i)
						}
					}
					if next {
						i++
					}
				case options && strings.HasPrefix(arg, "-") && arg != "-":
					// The first short option that takes a value owns the rest of the bundle, or the next word when it ends the bundle
					letters := []rune(arg[1:])
					for j, letter := range letters {
						pcre = pcre || letter == 'P'
						explicit = explicit || letter == 'e' || letter == 'f'
						if !strings.ContainsRune(grepArgLetters, letter) {
							continue
						}
						attached := j+1 < len(letters)
						if !attached && i+1 >= len(args) {
							return nil, true
						}
						if letter == 'e' {
							if attached {
								patterns = append(patterns, i)
							} else {
								patterns = append(patterns, i+1)
							}
						}
						if !attached {
							i++
						}
						break
					}
				case operand < 0:
					operand = i
				}
			}
			if !explicit {
				if operand < 0 {
					return nil, pcre
				}
				patterns = append(patterns, operand)
			}
			if pcre {
				for _, i := range patterns {
					if args[i].Inert {
						spans = append(spans, [2]int{at + args[i].Start, at + args[i].End})
					}
				}
			}
		}
	}
	return spans, false
}

// Command with its quoted grep -P patterns blanked, as their text is no command, and true when the command can't be read surely
func (l Lexer) GrepSafe(command string) (string, bool) {
	spans, malformed := l.grepPatterns(command)
	if malformed || len(spans) == 0 {
		return command, malformed
	}
	edits := make([]Edit, len(spans))
	for i, s := range spans {
		edits[i] = Edit{s[0], s[1], strings.Repeat(" ", utf8.RuneCountInString(command[s[0]:s[1]]))}
	}
	return Splice(command, edits), false
}

// Words of a segment from start with runs of < and > as words of their own, false on quoting that doesn't close
func SegmentTokens(segment string, start int) ([]string, bool) {
	tokens, err := SplitPunct(segment[start:], "<>", false)
	return tokens, err == nil
}

var (
	errUnclosed = errors.New("A quote is opened and never closed.")
	errDangling = errors.New("The text ends with a backslash.")
)

// Words of a line as a POSIX shell splits them, runs of the punctuation characters as words of their own, comments dropped when asked.
// Inside double quotes a backslash escapes only $, a backtick, ", \ and a newline. Outside single quotes a backslash-newline is removed
// whole and leaves the word as it was, as the shell joins the lines
func SplitPunct(s, punct string, comments bool) ([]string, error) {
	var words []string
	var cur strings.Builder
	in := false
	flush := func() {
		if in {
			words = append(words, cur.String())
			cur.Reset()
			in = false
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case comments && c == '#' && !in:
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				i = len(s)
			} else {
				i += end
			}
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errUnclosed
			}
			cur.WriteString(s[i+1 : i+1+end])
			in, i = true, i+end+2
		case c == '"':
			i++
			closed := false
			for i < len(s) {
				d := s[i]
				if d == '"' {
					closed = true
					i++
					break
				}
				if d == '\\' && i+1 < len(s) && s[i+1] == '\n' {
					i += 2
					continue
				}
				if d == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
					cur.WriteByte(s[i+1])
					i += 2
					continue
				}
				cur.WriteByte(d)
				i++
			}
			if !closed {
				return nil, errUnclosed
			}
			in = true
		case c == '\\':
			if i+1 >= len(s) {
				return nil, errDangling
			}
			if s[i+1] == '\n' {
				i += 2
				continue
			}
			cur.WriteByte(s[i+1])
			in, i = true, i+2
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f':
			flush()
			i++
		case strings.IndexByte(punct, c) >= 0:
			flush()
			j := i
			for j < len(s) && strings.IndexByte(punct, s[j]) >= 0 {
				j++
			}
			words = append(words, s[i:j])
			i = j
		default:
			cur.WriteByte(c)
			in, i = true, i+1
		}
	}
	flush()
	return words, nil
}

// Characters a word keeps unquoted in Join
var joinPlain = regexp.MustCompile(`\A[A-Za-z0-9_@%+=:,./-]+\z`)

// Words written back as one command line the way Python's shlex.join writes them: a word with anything but letters, digits and @%+=:,./-
// in it, or with nothing in it, single quoted, each ' in it spelled '"'"'
func Join(words ...string) string {
	out := make([]string, len(words))
	for i, word := range words {
		if joinPlain.MatchString(word) {
			out[i] = word
			continue
		}
		out[i] = "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'"
	}
	return strings.Join(out, " ")
}
