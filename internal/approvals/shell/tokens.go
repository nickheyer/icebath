package shell

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// SpaceByte reports whether b is an ASCII whitespace character recognized by Python's str.isspace.
func SpaceByte(b byte) bool {
	return b < utf8.RuneSelf && strs.Space(rune(b))
}

// backtickFrom returns the index of the closing unescaped backtick after i, or -1 if unclosed.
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

// MaskQuotedNewlines replaces raw CR and LF inside quotes with spaces for line-anchored rules.
// Comment apostrophes are ignored, and substitutions inside double quotes retain their internal line breaks.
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

// MaskProse replaces quoted text with spaces while preserving quote marks and double-quoted substitutions.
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

// Token represents a parsed word in a simple command and its source span.
type Token struct {
	Value      string
	Start, End int
	// True when the token was wholly single-quoted.
	Inert bool
}

// SpannedTokens splits the simple command starting at start into tokens, stopping at unquoted command separators.
// Returns false on unclosed quotes or a trailing backslash.
func (l Lexer) SpannedTokens(segment string, start int) ([]Token, bool) {
	var tokens []Token
	var value strings.Builder
	tokenStart := -1
	var quote byte
	// Track nested $(...) and backticks opened after start so their closers do not end the outer command.
	depth, inBacktick := 0, false
	flush := func(end int) {
		raw := segment[tokenStart:end]
		// Only wholly single-quoted tokens are inert. Double-quoted and bare tokens can contain expansions.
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
	// grep long options that take the following token as a value unless using =.
	grepArgOptions = strs.Set("--after-context", "--before-context", "--binary-files", "--context", "--directories", "--devices", "--exclude",
		"--exclude-dir", "--exclude-from", "--include", "--label", "--max-count", "--regexp", "--file")
	// grep short options that consume the remainder of the cluster or the next token.
	grepArgLetters = "ABCDdefm"
)

// grepPatterns returns byte spans of inert grep -P patterns, or true if grep flags could not be parsed cleanly.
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
					// The first short option taking a value consumes the rest of the bundle or the next word.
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

// GrepSafe blanks inert grep -P pattern operands with spaces and returns true if parsing was ambiguous.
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

// SegmentTokens tokenizes segment from start, keeping runs of < and > as separate tokens.
func SegmentTokens(segment string, start int) ([]string, bool) {
	tokens, err := SplitPunct(segment[start:], "<>", false)
	return tokens, err == nil
}

var (
	errUnclosed = errors.New("unclosed quote")
	errDangling = errors.New("trailing backslash")
)

// SplitPunct splits s into POSIX shell words, keeping runs of punct characters as separate tokens and optionally stripping comments.
// Inside double quotes, backslashes escape only $, backtick, ", \, and newline. Outside single quotes, backslash-newline is removed.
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

// Characters allowed unquoted by Join.
var joinPlain = regexp.MustCompile(`\A[A-Za-z0-9_@%+=:,./-]+\z`)

// Join formats words as a shell-escaped command line matching Python's shlex.join.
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
