package shell

import (
	"iter"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The rune at i and its size, a size of 1 past the end so a walk always moves
func runeAt(s string, i int) (rune, int) {
	r, size := utf8.DecodeRuneInString(s[i:])
	if size == 0 {
		return 0, 1
	}
	return r, size
}

// The rune that ends right before i
func runeBefore(s string, i int) rune {
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

// Kind of step a scan takes
type Kind uint8

const (
	// One character
	Char Kind = iota
	// A backslash and the character it escapes, never inside single quotes
	Escape
	// A quote that opens or closes a quoted stretch
	QuoteMark
	// A whole $(...), backtick or ${...} substitution
	Subst
	// A comment up to the end of its line, its quote syntax unread
	Comment
)

// One lexical step: text[I:J], read in quote state Quote (0, '\” or '"'). J is -1 for an unclosed substitution under StopUnclosed
type Step struct {
	Kind  Kind
	I, J  int
	Quote byte
}

// What a scan steps over whole
type Options struct {
	// Substitutions stepped over whole outside quotes, and inside double quotes
	Unquoted, Quoted bool
	// ${...} is a substitution outside quotes
	Brace bool
	// An unclosed substitution ends the scan with a step whose J is -1
	StopUnclosed bool
	// A backtick closes at the next backtick, escapes and all
	NaiveBacktick bool
	// Comments are one step each, their quote syntax unread
	Comments bool
}

// Lexical walk over text[start:end] that expands nothing: the quote and escape state every reader of this package shares. end < 0 is
// len(text). Each step costs one unit of the budget
func (l Lexer) Scan(text string, start, end int, o Options) iter.Seq[Step] {
	return func(yield func(Step) bool) {
		n := end
		if n < 0 || n > len(text) {
			n = len(text)
		}
		var quote byte
		for i := start; i < n; {
			if b := l.b; b != nil {
				b.left--
				if b.left < 0 {
					panic(spentPanic{})
				}
			}
			ch, size := runeAt(text, i)
			kind, j := Char, i+size
			switch {
			case o.Comments && quote == 0 && CommentAt(text, i):
				kind = Comment
				if k := strings.IndexByte(text[i:n], '\n'); k >= 0 {
					j = i + k
				} else {
					j = n
				}
			case quote != '\'' && ch == '\\' && i+1 < n:
				_, next := runeAt(text, i+1)
				kind, j = Escape, i+1+next
			case quote != 0 && ch == rune(quote) || quote == 0 && (ch == '\'' || ch == '"'):
				kind = QuoteMark
			case quote != '\'' && (quote == 0 && o.Unquoted || quote == '"' && o.Quoted) &&
				(ch == '`' || strings.HasPrefix(text[i:], "$(") || o.Brace && quote == 0 && strings.HasPrefix(text[i:], "${")):
				closer := -1
				switch {
				case ch == '`' && o.NaiveBacktick:
					if k := strings.IndexByte(text[i+1:], '`'); k >= 0 {
						closer = i + 1 + k + 1
					}
				case ch == '`':
					closer = l.backtickEnd(text, i)
				case text[i+1] == '(':
					closer = l.parenEnd(text, i)
				default:
					if k := strings.IndexByte(text[i+2:], '}'); k >= 0 {
						closer = i + 2 + k + 1
					}
				}
				if closer >= 0 {
					kind, j = Subst, closer
				} else if o.StopUnclosed {
					yield(Step{Subst, i, -1, quote})
					return
				}
			}
			if !yield(Step{kind, i, j, quote}) {
				return
			}
			if kind == QuoteMark {
				if quote != 0 {
					quote = 0
				} else {
					quote = byte(ch)
				}
			}
			i = j
		}
	}
}

// Offset just past the ) that balances the $( at start, -1 when none does. Remembered for the detection call
func (l Lexer) parenEnd(text string, start int) int {
	return l.memoEnd(text, start, l.dollarParenEnd)
}

func (l Lexer) dollarParenEnd(text string, start int) int {
	depth := 1
	for st := range l.Scan(text, start+2, -1, Options{}) {
		if st.Kind != Char || st.Quote != 0 {
			continue
		}
		if strings.HasPrefix(text[st.I:], "$(") {
			depth++
		}
		if text[st.I] == ')' {
			depth--
		}
		if depth == 0 {
			return st.I + 1
		}
	}
	return -1
}

// Offset just past the backtick that closes the one at start, only a backslash escaping inside, -1 when none does. Remembered for the
// detection call
func (l Lexer) backtickEnd(text string, start int) int {
	return l.memoEnd(text, start, l.closingBacktick)
}

// Finding the closer costs a step for every character from start to it, or to the end of the text when none closes
func (l Lexer) closingBacktick(text string, start int) int {
	end := -1
	for i := start + 1; i < len(text); {
		if text[i] == '\\' {
			if i+1 >= len(text) {
				break
			}
			_, size := runeAt(text, i+1)
			i += 1 + size
			continue
		}
		if text[i] == '`' {
			end = i + 1
			break
		}
		_, size := runeAt(text, i)
		i += size
	}
	if l.b != nil {
		reached := end
		if reached < 0 {
			reached = len(text)
		}
		l.spend(utf8.RuneCountInString(text[start:reached]))
	}
	return end
}

// Whether the # at i starts a comment: it begins a word, after whitespace or one of ;&|()<> that no backslash escapes. In `echo \ #` the
// escaped space joins the # to the word before it, so the # is literal and what follows runs; in `echo \\ #` the backslash is itself
// escaped and the # starts a comment
func CommentAt(text string, i int) bool {
	if text[i] != '#' {
		return false
	}
	if i == 0 {
		return true
	}
	prev, size := utf8.DecodeLastRuneInString(text[:i])
	if !strs.Space(prev) && !strings.ContainsRune(";&|()<>", prev) {
		return false
	}
	j := i - size - 1
	for j >= 0 && text[j] == '\\' {
		j--
	}
	return (i-size-1-j)%2 == 0
}

// A character of a bare heredoc delimiter word: no whitespace, quote, backslash or operator character
const depthClass = `[^` + strs.SpaceClass + `;&|<>()'"\\]`

// A heredoc redirection: whether it strips leading tabs, and its delimiter word
var depthHeredoc = regexp.MustCompile(`\A<<(-?)[ \t]*((?:'[^'\n]*'|"[^"\n]*"|\\.|` + depthClass + `)+)`)

// A heredoc whose body starts after the next unquoted newline: its delimiter, whether leading tabs are stripped, and whether the delimiter
// is quoted, which makes the body data
type depthPending struct {
	delimiter string
	tabs      bool
	quoted    bool
}

// Deepest $( nesting of command under shell quoting: a quoted ) or $( is data, \" inside double quotes is one literal quote, and double
// quotes nest per level. A single-quoted stretch is literal at its level and also measured as a script of its own on top of that level,
// as a -c payload runs it, its quote state never leaking out. A comment and the body of a heredoc with a quoted delimiter (<<'E', <<"E",
// <<\E) are data too; a body with an unquoted delimiter expands $( and is counted
func SubstitutionDepth(text string) int {
	// One frame per open $(: its quote state, its unquoted ( count, and whether it opened $((
	type frame struct {
		quote  byte
		parens int
		arith  bool
	}
	frames := []frame{{}}
	var pending []depthPending
	var skips [][2]int
	deepest := 0
	for i := 0; i < len(text); {
		if len(skips) > 0 && i == skips[0][0] {
			i = skips[0][1]
			skips = skips[1:]
			continue
		}
		c, top := text[i], &frames[len(frames)-1]
		// A # glued to the ) that closes a $( is in the same word, so it is literal and what follows runs. A subshell or case ) is not told
		// apart here, which only counts too much
		if c == '#' && top.quote == 0 && (i == 0 || text[i-1] != ')') && CommentAt(text, i) {
			k := strings.IndexByte(text[i:], '\n')
			if k < 0 {
				break
			}
			i += k
			continue
		}
		if strings.HasPrefix(text[i:], "<<<") {
			i += 3
			continue
		}
		// In $((1<<'E')) the << is a shift
		if c == '<' && top.quote == 0 && !top.arith {
			if m := depthHeredoc.FindStringSubmatchIndex(text[i:]); m != nil {
				word := text[i+m[4] : i+m[5]]
				pending = append(pending, depthPending{
					delimiter: depthDelimiter(word),
					tabs:      m[3] > m[2],
					quoted:    strings.ContainsAny(word, `'"\`),
				})
				i += m[1]
				continue
			}
		}
		if c == '\n' && top.quote == 0 && len(pending) > 0 {
			// A quoted body stays data even after a heredoc whose delimiter is unquoted
			skips = append(skips, depthBodies(text, i, pending)...)
			pending = pending[:0]
		}
		switch {
		case c == '\'' && top.quote == 0:
			end := strings.IndexByte(text[i+1:], '\'')
			if end < 0 {
				end = len(text)
			} else {
				end += i + 1
			}
			deepest = max(deepest, len(frames)-1+SubstitutionDepth(text[i+1:end]))
			i = end
		case c == '\\':
			i++
		case c == '$' && strings.HasPrefix(text[i+1:], "("):
			frames = append(frames, frame{arith: strings.HasPrefix(text[i+1:], "((")})
			deepest = max(deepest, len(frames)-1)
			i++
		case top.quote == '"':
			if c == '"' {
				top.quote = 0
			}
		case c == '"':
			top.quote = '"'
		case c == '(':
			top.parens++
		case c == ')':
			if top.parens > 0 {
				top.parens--
			} else if len(frames) > 1 {
				frames = frames[:len(frames)-1]
			}
		}
		i++
	}
	return deepest
}

// Delimiter a heredoc word names: every \x taken as x, then every quote dropped
func depthDelimiter(word string) string {
	var b strings.Builder
	for i := 0; i < len(word); i++ {
		if word[i] == '\\' && i+1 < len(word) && word[i+1] != '\n' {
			i++
		}
		if word[i] != '\'' && word[i] != '"' {
			b.WriteByte(word[i])
		}
	}
	return b.String()
}

// Spans of the heredoc bodies with a quoted delimiter among the pending ones, whose bodies follow the newline at newline in order. In a
// body with an unquoted delimiter bash joins a backslash-newline before it compares a line with the delimiter, so `a\` then `D` is the
// body line `aD`, not the end of a <<D body. A quoted body's span runs from its first line through its terminator line
func depthBodies(text string, newline int, pending []depthPending) [][2]int {
	var spans [][2]int
	var line []byte
	for _, p := range pending {
		start := newline + 1
		line = line[:0]
		for newline < len(text) {
			end := len(text)
			if k := strings.IndexByte(text[newline+1:], '\n'); k >= 0 {
				end = newline + 1 + k
			}
			line = append(line, text[newline+1:end]...)
			newline = end
			if !p.quoted && end < len(text) && depthBackslashes(line)%2 == 1 {
				line = line[:len(line)-1]
				continue
			}
			compared := line
			if p.tabs {
				for len(compared) > 0 && compared[0] == '\t' {
					compared = compared[1:]
				}
			}
			if string(compared) == p.delimiter {
				break
			}
			line = line[:0]
		}
		if p.quoted {
			spans = append(spans, [2]int{start, newline})
		}
		if newline == len(text) {
			break
		}
	}
	return spans
}

// How many backslashes end line
func depthBackslashes(line []byte) int {
	n := 0
	for n < len(line) && line[len(line)-1-n] == '\\' {
		n++
	}
	return n
}
