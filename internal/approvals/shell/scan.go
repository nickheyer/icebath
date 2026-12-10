package shell

import (
	"iter"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// runeAt decodes the rune at i, returning a stride of 1 at end-of-string so loops always advance.
func runeAt(s string, i int) (rune, int) {
	r, size := utf8.DecodeRuneInString(s[i:])
	if size == 0 {
		return 0, 1
	}
	return r, size
}

// runeBefore returns the rune immediately preceding byte offset i.
func runeBefore(s string, i int) rune {
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

// Kind identifies the token class produced by Scan.
type Kind uint8

const (
	// Char is a single character.
	Char Kind = iota
	// Escape is a backslash-escaped character (outside single quotes).
	Escape
	// QuoteMark is an opening or closing single or double quote.
	QuoteMark
	// Subst is a complete $(...), backtick, or ${...} substitution.
	Subst
	// Comment is a shell comment extending to end of line.
	Comment
)

// Step represents one lexical token text[I:J] under quote state Quote (0, '\”, or '"').
// Under StopUnclosed, J is -1 for an unclosed substitution.
type Step struct {
	Kind  Kind
	I, J  int
	Quote byte
}

// Options configures which constructs Scan collapses into single steps.
type Options struct {
	// Collapse substitutions outside quotes and inside double quotes.
	Unquoted, Quoted bool
	// Collapse ${...} parameter expansions outside quotes.
	Brace bool
	// Yield a Step with J == -1 and stop when a substitution is unclosed.
	StopUnclosed bool
	// Match backticks naively to the next backtick without processing escapes.
	NaiveBacktick bool
	// Collapse unquoted # comments through end of line.
	Comments bool
}

// Scan iterates lexical steps over text[start:end] without executing substitutions.
// If end < 0, scanning continues to len(text). Each step deducts one unit from the lexer budget.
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

// parenEnd returns the offset past the closing ) for $( at start, or -1 if unclosed. Memoized per detection call.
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

// backtickEnd returns the offset past the closing backtick for start, or -1 if unclosed. Memoized per detection call.
func (l Lexer) backtickEnd(text string, start int) int {
	return l.memoEnd(text, start, l.closingBacktick)
}

// closingBacktick charges one step per rune scanned up to the closing backtick or end of text.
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

// CommentAt reports whether # at byte offset i begins a shell comment (at start or after unescaped whitespace or operator).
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

// Unquoted bare delimiter characters for heredoc matching.
const depthClass = `[^` + strs.SpaceClass + `;&|<>()'"\\]`

// Matches a heredoc redirection operator, optional tab-stripping flag, and delimiter word.
var depthHeredoc = regexp.MustCompile(`\A<<(-?)[ \t]*((?:'[^'\n]*'|"[^"\n]*"|\\.|` + depthClass + `)+)`)

// depthPending describes a heredoc starting after the next unquoted newline.
type depthPending struct {
	delimiter string
	tabs      bool
	quoted    bool
}

// SubstitutionDepth returns the maximum $( nesting depth under shell quoting rules.
// Comments and quoted-delimiter heredoc bodies count as data, while unquoted heredoc bodies and single-quoted strings are scanned for $( nesting.
func SubstitutionDepth(text string) int {
	// Track quote state, unquoted paren count, and arithmetic mode per open $( frame.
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
		// A # directly after ) closing $( is part of the same word rather than a comment.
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
		// Inside $((1<<'E')), << is a bit shift rather than a heredoc.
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
			// Quoted heredoc bodies stay literal even after an unquoted-delimiter heredoc.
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

// depthDelimiter resolves escapes and strips quotes from a heredoc delimiter word.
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

// depthBodies returns byte spans for quoted-delimiter heredoc bodies following newline.
// Unquoted bodies join backslash-newline continuations before comparing against the delimiter.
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

// depthBackslashes counts consecutive trailing backslashes on line.
func depthBackslashes(line []byte) int {
	n := 0
	for n < len(line) && line[len(line)-1-n] == '\\' {
		n++
	}
	return n
}
