package pyast

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// TokenKind identifies a Python token type matching CPython's tokenize module, using Op for all operators and brackets.
type TokenKind uint8

const (
	EndMarker     TokenKind = iota // end of input (always the final token)
	Name                           // identifier, keyword, or soft keyword
	Number                         // numeric literal (including trailing j/J for imaginary literals)
	String                         // non-f/t string or bytes literal, including prefix and quotes
	Op                             // operator, bracket, or punctuation
	Comment                        // comment text from # to end of line
	Newline                        // line break ending a logical line
	NL                             // line break inside brackets or after a blank/comment line
	Indent                         // indentation opening a block
	Dedent                         // dedent closing a block
	FStringStart                   // prefix and opening quotes of an f-string
	FStringMiddle                  // literal text inside an f-string or its format specifiers
	FStringEnd                     // closing quotes of an f-string
	TStringStart                   // prefix and opening quotes of a t-string
	TStringMiddle                  // literal text inside a t-string or its format specifiers
	TStringEnd                     // closing quotes of a t-string
)

// tokenNames maps each TokenKind to its CPython tokenize.tok_name string.
var tokenNames = [...]string{EndMarker: "ENDMARKER", Name: "NAME", Number: "NUMBER", String: "STRING", Op: "OP", Comment: "COMMENT",
	Newline: "NEWLINE", NL: "NL", Indent: "INDENT", Dedent: "DEDENT", FStringStart: "FSTRING_START", FStringMiddle: "FSTRING_MIDDLE",
	FStringEnd: "FSTRING_END", TStringStart: "TSTRING_START", TStringMiddle: "TSTRING_MIDDLE", TStringEnd: "TSTRING_END"}

// String returns the CPython tokenize name for k (such as "NAME" or "FSTRING_MIDDLE").
func (k TokenKind) String() string {
	if int(k) < len(tokenNames) {
		return tokenNames[k]
	}
	return fmt.Sprintf("TokenKind(%d)", uint8(k))
}

// Token represents a lexed Python token with byte offsets [Start, End) and 1-based rows with code-point columns.
// Synthetic trailing DEDENT and ENDMARKER tokens are empty at column 0 of the row after the final line; a synthetic trailing NEWLINE/NL spans one column.
type Token struct {
	Kind                     TokenKind
	Text                     string
	Start, End               int
	Row, Col, EndRow, EndCol int
}

// SyntaxError describes a tokenization or parse failure matching CPython's ast.parse exception details.
type SyntaxError struct {
	Msg    string
	Offset int
	// Exception class: "SyntaxError", "IndentationError", or "TabError".
	Class string
	// CPython 1-based line and character offsets (using 0 or -1 where CPython omits an endpoint, or all 0 for NUL-byte errors).
	Line, Col, EndLine, EndCol int
}

// Error formats the message and byte offset.
func (e *SyntaxError) Error() string {
	return fmt.Sprintf("%s (at byte %d)", e.Msg, e.Offset)
}

// CPython tokenizer limits.
const (
	tabSize       = 8   // tab stop width (TABSIZE)
	maxIndent     = 100 // maximum active indentation levels (MAXINDENT)
	maxLevel      = 200 // maximum open brackets, including replacement-field braces (MAXLEVEL)
	maxStrings    = 150 // maximum nested f-strings/t-strings + 1 (MAXFSTRINGLEVEL)
	maxFieldDepth = 3   // maximum replacement-field nesting inside format specs (MAX_EXPR_NESTING)
)

// Python syntax exception class names.
const (
	classSyntax      = "SyntaxError"
	classIndentation = "IndentationError"
	classTab         = "TabError"
)

// Tokenize lexes src according to CPython 3.14's ast.parse rules, returning comments, NL/NEWLINE tokens, and merged FStringMiddle/TStringMiddle literal spans up to ENDMARKER.
// On invalid input (NUL bytes, non-UTF-8, indentation errors, unclosed/mismatched brackets, bad numbers/strings, or f-/t-string errors), it returns the tokens read so far and a *SyntaxError.
func Tokenize(src string) ([]Token, error) {
	l, err := lex(src)
	return l.toks, err
}

// lex tokenizes src and returns the lexer state along with any tokenization error.
func lex(src string) (*lexer, error) {
	l := &lexer{src: src, n: len(src), bol: true, indents: []indent{{}}}
	if i := strings.IndexByte(src, 0); i >= 0 {
		return l, &SyntaxError{Msg: "source code string cannot contain null bytes", Offset: i, Class: classSyntax}
	}
	if err := invalidUTF8(src); err != nil {
		return l, err
	}
	if src != "" && !strings.HasSuffix(src, "\n") && !strings.HasSuffix(src, "\r") {
		l.src += "\n"
	}
	err := l.run()
	if err != nil {
		l.inString = len(l.modes) > 0
	}
	l.place()
	return l, err
}

// lexer tracks tokenization state (CPython's tok_state).
type lexer struct {
	src     string    // source text with a trailing newline appended if missing
	n       int       // original source length in bytes
	pos     int       // byte offset of the next byte to read
	toks    []Token   // emitted tokens
	bol     bool      // true at the start of a line before reading indentation
	lone    bool      // true if the preceding comment was the only content on its line (comment_newline)
	indents []indent  // stack of open indentation levels, outermost first
	pending int       // pending INDENT (>0) or DEDENT (<0) token count
	line    int       // byte offset where the current line starts
	opened  []bracket // stack of open brackets, innermost last
	modes   []*mode   // stack of active f-strings/t-strings, innermost last
	// deferred tokenizer error (E_DEDENT, E_TABSPACE, E_TOODEEP, E_LINECONT, E_EOF) reported only if the parser reaches it
	quiet bool
	// true if the tokenizer stopped inside an f-string or t-string
	inString bool
}

// indent tracks an indentation level's tab-expanded column (col) and raw character count (alt).
type indent struct{ col, alt int }

// An open bracket and its offset.
type bracket struct {
	char byte
	at   int
}

// mode tracks an open f-string or t-string (CPython's tokenizer_mode).
type mode struct {
	quote   byte
	size    int  // 1, or 3 for a triple-quoted string
	start   int  // byte offset of the string prefix
	t       bool // true for t-strings, false for f-strings
	raw     bool // true for raw strings
	literal bool // true when scanning literal text rather than a replacement expression
	depth   int  // open brackets inside the string, including replacement braces (curly_bracket_depth)
	field   int  // current replacement-field nesting depth (-1 outside fields, 0 in outer field)
	spec    bool // true while scanning a format specifier
}

// letter returns 't' or 'f' for error messages.
func (m *mode) letter() byte {
	if m.t {
		return 't'
	}
	return 'f'
}

// Byte at offset i, or -1 past the end of the source
func (l *lexer) at(i int) int {
	if i >= 0 && i < len(l.src) {
		return int(l.src[i])
	}
	return -1
}

// brk returns the line-break byte length at offset i (2 for \r\n, 1 for \r or \n, 0 otherwise).
func (l *lexer) brk(i int) int {
	switch l.at(i) {
	case '\n':
		return 1
	case '\r':
		if l.at(i+1) == '\n' {
			return 2
		}
		return 1
	}
	return 0
}

// lineEnd returns the byte offset of the line break ending the line containing i, or len(l.src).
func (l *lexer) lineEnd(i int) int {
	for i < len(l.src) && l.brk(i) == 0 {
		i++
	}
	return i
}

// row returns the 1-based line number containing byte offset i.
func (l *lexer) row(i int) int {
	return lineOf(l.src, i)
}

// lineStart returns the starting byte offset of the line containing i.
func (l *lexer) lineStart(i int) int {
	return lineStartOf(l.src, i)
}

// charsBefore returns the number of characters on the line before byte offset i.
func (l *lexer) charsBefore(i int) int {
	return countChars(l.src[l.lineStart(i):min(i, len(l.src))])
}

// emit appends a token span [start, end); text and line/column fields are populated in place.
func (l *lexer) emit(kind TokenKind, start, end int) {
	l.toks = append(l.toks, Token{Kind: kind, Start: start, End: end})
}

// op emits an Op token for [start, end) and advances pos to end.
func (l *lexer) op(start, end int) error {
	l.pos = end
	l.emit(Op, start, end)
	return nil
}

// report constructs a *SyntaxError at the given line and column span.
func (l *lexer) report(class string, at, line, col, endCol int, format string, args ...any) error {
	return &SyntaxError{Msg: fmt.Sprintf(format, args...), Offset: min(at, l.n), Class: class, Line: line, Col: col, EndLine: line,
		EndCol: endCol}
}

// fail constructs a SyntaxError pointing to the character at byte offset at (_PyTokenizer_syntaxerror).
func (l *lexer) fail(at int, format string, args ...any) error {
	col := l.charsBefore(at) + 1
	return l.report(classSyntax, at, l.row(at), col, col, format, args...)
}

// failLineEnd constructs a deferred error placed at the end of the line containing i (endCol = -1).
func (l *lexer) failLineEnd(class string, at, i int, format string, args ...any) error {
	l.quiet = true
	col := countChars(l.src[l.lineStart(i):l.lineEnd(i)]) + 1
	return l.report(class, at, l.row(i), col, -1, format, args...)
}

// run tokenizes the entire input until EndMarker or an error.
func (l *lexer) run() error {
	for {
		var m *mode
		if k := len(l.modes); k > 0 {
			m = l.modes[k-1]
		}
		if m != nil && m.literal {
			if err := l.literal(m); err != nil {
				return err
			}
			continue
		}
		if done, err := l.regular(m); done || err != nil {
			return err
		}
	}
}

// regular scans the next token in normal mode (CPython's tok_get_normal_mode) and reports whether EndMarker was reached.
func (l *lexer) regular(m *mode) (bool, error) {
	blank := false
	if l.bol {
		var err error
		if blank, err = l.indentation(); err != nil {
			return false, err
		}
	}
	switch {
	case l.pending < 0:
		l.pending++
		l.emit(Dedent, l.pos, l.pos)
		return false, nil
	case l.pending > 0:
		l.pending--
		l.emit(Indent, l.line, l.pos)
		return false, nil
	}
	for {
		for c := l.at(l.pos); c == ' ' || c == '\t' || c == '\f'; c = l.at(l.pos) {
			l.pos++
		}
		start := l.pos
		switch c := l.at(start); c {
		case -1:
			if len(l.opened) > 0 {
				return false, l.unclosed()
			}
			l.emit(EndMarker, start, start)
			return true, nil
		case '\\':
			if err := l.continuation(start); err != nil {
				return false, err
			}
		default:
			return false, l.token(m, start, c, blank)
		}
	}
}

// indentation processes leading whitespace at pos, updating pending INDENT/DEDENT counts and reporting whether the line is blank or comment-only.
func (l *lexer) indentation() (bool, error) {
	l.bol = false
	l.line = l.pos
	col, alt, cont := 0, 0, 0
read:
	for {
		switch l.at(l.pos) {
		case ' ':
			col++
			alt++
		case '\t':
			col = (col/tabSize + 1) * tabSize
			alt++
		case '\f':
			col, alt = 0, 0
		case '\\':
			// A line-continuation backslash fixes the indentation column to the whitespace before it.
			if cont == 0 {
				cont = col
			}
			if err := l.continuation(l.pos); err != nil {
				return false, err
			}
			continue
		default:
			break read
		}
		l.pos++
	}
	if c := l.at(l.pos); c == '#' || c == '\n' || c == '\r' {
		return true, nil
	}
	if len(l.opened) > 0 {
		return false, nil
	}
	if cont != 0 {
		col, alt = cont, cont
	}
	inconsistent := func() error {
		l.quiet = true
		return l.report(classTab, l.lineEnd(l.pos), l.row(l.pos), 1, 0, "inconsistent use of tabs and spaces in indentation")
	}
	top := l.indents[len(l.indents)-1]
	switch {
	case col == top.col:
		if alt != top.alt {
			return false, inconsistent()
		}
	case col > top.col:
		if len(l.indents) >= maxIndent {
			l.quiet = true
			return false, l.report(classIndentation, l.lineEnd(l.pos), l.row(l.pos), 1, 0, "too many levels of indentation")
		}
		if alt <= top.alt {
			return false, inconsistent()
		}
		l.pending++
		l.indents = append(l.indents, indent{col, alt})
	default:
		for len(l.indents) > 1 && col < l.indents[len(l.indents)-1].col {
			l.pending--
			l.indents = l.indents[:len(l.indents)-1]
		}
		top = l.indents[len(l.indents)-1]
		if col != top.col {
			return false, l.failLineEnd(classIndentation, l.lineEnd(l.pos), l.pos, "unindent does not match any outer indentation level")
		}
		if alt != top.alt {
			return false, inconsistent()
		}
	}
	return false, nil
}

// continuation consumes a backslash line continuation at offset at (CPython's tok_continuation_line), reporting E_LINECONT or E_EOF errors if invalid.
func (l *lexer) continuation(at int) error {
	w := l.brk(at + 1)
	if w == 0 {
		l.quiet = true
		col := l.charsBefore(at+1) + 1
		return l.report(classSyntax, at+1, l.row(at), col, 0, "unexpected character after line continuation character")
	}
	l.pos = at + 1 + w
	if l.pos < len(l.src) {
		return nil
	}
	if len(l.opened) > 0 {
		return l.unclosed()
	}
	return l.failLineEnd(classSyntax, l.pos, at, "unexpected EOF while parsing")
}

// unclosed reports an unclosed-bracket SyntaxError for the innermost open bracket (raise_unclosed_parentheses_error).
func (l *lexer) unclosed() error {
	l.quiet = true
	return l.unclosedAt(l.opened[len(l.opened)-1])
}

// unclosedAt returns a SyntaxError stating that bracket b was never closed.
func (l *lexer) unclosedAt(b bracket) error {
	return l.report(classSyntax, b.at, l.row(b.at), l.charsBefore(b.at)+1, 0, "'%c' was never closed", b.char)
}

// token scans a single token starting with byte c at start; blank indicates whether only whitespace preceded it on the line.
func (l *lexer) token(m *mode, start, c int, blank bool) error {
	switch {
	case c == '#':
		end := start
		for end < len(l.src) && l.src[end] != '\n' && l.src[end] != '\r' {
			end++
		}
		l.pos = end
		l.lone = blank
		l.emit(Comment, start, end)
		return nil
	case nameStart(c):
		return l.word(start)
	case c == '\n' || c == '\r':
		l.pos = start + l.brk(start)
		l.bol = true
		kind := Newline
		if blank || len(l.opened) > 0 || l.lone {
			kind = NL
		}
		l.lone = false
		l.emit(kind, start, l.pos)
		return nil
	case c == '.':
		if isDigit(l.at(start + 1)) {
			return l.fraction(start, start+1)
		}
		if l.at(start+1) == '.' && l.at(start+2) == '.' {
			return l.op(start, start+3)
		}
		return l.op(start, start+1)
	case isDigit(c):
		return l.number(start)
	case c == '"' || c == '\'':
		return l.str(start, start)
	}
	return l.operator(m, start, c)
}

// word scans an identifier/keyword or a prefixed string literal.
func (l *lexer) word(start int) error {
	var b, u, r, f, t bool
prefix:
	for i := start; ; i++ {
		switch c := l.at(i); {
		case !b && (c == 'b' || c == 'B'):
			b = true
		case !u && (c == 'u' || c == 'U'):
			u = true
		case !r && (c == 'r' || c == 'R'):
			r = true
		case !f && (c == 'f' || c == 'F'):
			f = true
		case !t && (c == 't' || c == 'T'):
			t = true
		default:
			break prefix
		}
		if q := l.at(i + 1); q == '"' || q == '\'' {
			if clash := prefixClash(u, b, r, f, t); clash != "" {
				return l.report(classSyntax, start, l.row(start), l.charsBefore(start)+1, l.charsBefore(i+2),
					"%s prefixes are incompatible", clash)
			}
			if f || t {
				return l.fstring(start, i+1, t, r)
			}
			return l.str(start, i+1)
		}
	}
	end := start
	ascii := true
	for c := l.at(end); nameChar(c); c = l.at(end) {
		ascii = ascii && c < utf8.RuneSelf
		end++
	}
	if !ascii {
		if err := l.identifier(start, end); err != nil {
			return err
		}
	}
	l.pos = end
	l.emit(Name, start, end)
	return nil
}

// prefixClash returns the conflicting prefix letters formatted for CPython's error message, or "" if valid.
func prefixClash(u, b, r, f, t bool) string {
	switch {
	case u && b:
		return "'u' and 'b'"
	case u && r:
		return "'u' and 'r'"
	case u && f:
		return "'u' and 'f'"
	case u && t:
		return "'u' and 't'"
	case b && f:
		return "'b' and 'f'"
	case b && t:
		return "'b' and 't'"
	case f && t:
		return "'f' and 't'"
	}
	return ""
}

// identifier validates a non-ASCII identifier in [start, end) against CPython 3.14's XID_Start and XID_Continue tables (CPython's verify_identifier).
func (l *lexer) identifier(start, end int) error {
	for i, r := range l.src[start:end] {
		if i == 0 && xidStart(r) || i > 0 && xidContinue(r) {
			continue
		}
		if printable(r) {
			return l.fail(start+i, "invalid character '%c' (U+%04X)", r, r)
		}
		return l.fail(start+i, "invalid non-printable character U+%04X", r)
	}
	return nil
}

// number scans a numeric literal starting at byte offset start.
func (l *lexer) number(start int) error {
	if l.at(start) == '0' {
		switch l.at(start + 1) {
		case 'x', 'X':
			return l.radix(start, start+2, "hexadecimal", isHex)
		case 'o', 'O':
			return l.radix(start, start+2, "octal", isOctal)
		case 'b', 'B':
			return l.radix(start, start+2, "binary", isBinary)
		}
		return l.zeros(start)
	}
	i, err := l.digits(start)
	if err != nil {
		return err
	}
	if l.at(i) == '.' {
		return l.fraction(start, i+1)
	}
	return l.exponent(start, i)
}

// radix scans a hexadecimal, octal, or binary literal starting at start, with digits beginning at i.
func (l *lexer) radix(start, i int, kind string, valid func(int) bool) error {
	for {
		if l.at(i) == '_' {
			i++
		}
		if c := l.at(i); !valid(c) {
			if kind != "hexadecimal" && isDigit(c) {
				return l.fail(i, "invalid digit '%c' in %s literal", c, kind)
			}
			return l.fail(i-1, "invalid %s literal", kind)
		}
		for valid(l.at(i)) {
			i++
		}
		if l.at(i) != '_' {
			break
		}
	}
	if c := l.at(i); kind != "hexadecimal" && isDigit(c) {
		return l.fail(i, "invalid digit '%c' in %s literal", c, kind)
	}
	if err := l.numberEnd(i, kind); err != nil {
		return err
	}
	return l.numeral(start, i)
}

// zeros scans a decimal literal starting with 0 at start, rejecting non-zero leading digits in integer literals.
func (l *lexer) zeros(start int) error {
	i := start + 1
	for {
		if l.at(i) == '_' {
			i++
			if !isDigit(l.at(i)) {
				return l.fail(i-1, "invalid decimal literal")
			}
		}
		if l.at(i) != '0' {
			break
		}
		i++
	}
	// CPython's zeros_end: the tokenizer has read the first character after the zeros
	zerosEnd := i + 1
	nonzero := isDigit(l.at(i))
	if nonzero {
		var err error
		if i, err = l.digits(i); err != nil {
			return err
		}
	}
	switch l.at(i) {
	case '.':
		return l.fraction(start, i+1)
	case 'e', 'E', 'j', 'J':
		return l.exponent(start, i)
	}
	if nonzero {
		return l.report(classSyntax, start, l.row(start), l.charsBefore(start)+1, l.charsBefore(zerosEnd),
			"leading zeros in decimal integer literals are not permitted; use an 0o prefix for octal integers")
	}
	if err := l.numberEnd(i, "decimal"); err != nil {
		return err
	}
	return l.numeral(start, i)
}

// digits scans decimal digits and single underscores starting at i (CPython's tok_decimal_tail).
func (l *lexer) digits(i int) (int, error) {
	for {
		for isDigit(l.at(i)) {
			i++
		}
		if l.at(i) != '_' {
			return i, nil
		}
		i++
		if !isDigit(l.at(i)) {
			return 0, l.fail(i-1, "invalid decimal literal")
		}
	}
}

// fraction scans fractional digits starting at i (after '.') followed by any exponent or imaginary suffix.
func (l *lexer) fraction(start, i int) error {
	if isDigit(l.at(i)) {
		var err error
		if i, err = l.digits(i); err != nil {
			return err
		}
	}
	return l.exponent(start, i)
}

// exponent scans an optional exponent and imaginary suffix starting at i for a number beginning at start.
func (l *lexer) exponent(start, i int) error {
	if c := l.at(i); c == 'e' || c == 'E' {
		e := i
		i++
		switch c := l.at(i); {
		case c == '+' || c == '-':
			i++
			if !isDigit(l.at(i)) {
				return l.fail(i-1, "invalid decimal literal")
			}
		case !isDigit(c):
			// No exponent: the number ends before the e, which may start a keyword such as else
			if err := l.numberEnd(e, "decimal"); err != nil {
				return err
			}
			return l.numeral(start, e)
		}
		var err error
		if i, err = l.digits(i); err != nil {
			return err
		}
	}
	if c := l.at(i); c == 'j' || c == 'J' {
		if err := l.numberEnd(i+1, "imaginary"); err != nil {
			return err
		}
		return l.numeral(start, i+1)
	}
	if err := l.numberEnd(i, "decimal"); err != nil {
		return err
	}
	return l.numeral(start, i)
}

// numberEnd validates the boundary after a number at offset i, permitting only separating tokens or the keywords and/else/for/if/in/is/not/or.
func (l *lexer) numberEnd(i int, kind string) error {
	c := l.at(i)
	keyword := false
	switch c {
	case 'a':
		keyword = l.keyword(i+1, "nd")
	case 'e':
		keyword = l.keyword(i+1, "lse")
	case 'f':
		keyword = l.keyword(i+1, "or")
	case 'i':
		next := l.at(i + 1)
		keyword = next == 'f' || next == 'n' || next == 's'
	case 'o':
		keyword = l.keyword(i+1, "r")
	case 'n':
		keyword = l.keyword(i+1, "ot")
	}
	if !keyword && c >= 0 && c < utf8.RuneSelf && nameChar(c) {
		return l.fail(i-1, "invalid %s literal", kind)
	}
	return nil
}

// keyword reports whether rest appears at offset i as a complete word.
func (l *lexer) keyword(i int, rest string) bool {
	return strings.HasPrefix(l.src[i:], rest) && !nameChar(l.at(i+len(rest)))
}

// numeral emits a Number token for [start, end) and advances pos to end.
func (l *lexer) numeral(start, end int) error {
	l.pos = end
	l.emit(Number, start, end)
	return nil
}

// str scans a standard string or bytes literal with prefix at start and opening quote at q.
func (l *lexer) str(start, q int) error {
	quote := l.at(q)
	size, i := 1, q+1
	if l.at(i) == quote {
		if l.at(i+1) != quote {
			l.pos = i + 1
			l.emit(String, start, l.pos)
			return nil
		}
		size, i = 3, i+2
	}
	escaped := false
	for run := 0; run < size; {
		c := l.at(i)
		if c < 0 || size == 1 && (c == '\n' || c == '\r') {
			return l.unterminated(start, i, quote, size, escaped)
		}
		i++
		if c == quote {
			run++
			continue
		}
		run = 0
		if c != '\\' {
			continue
		}
		// Backslash escapes consume the following character or full line break.
		if l.at(i) == quote {
			escaped = true
		}
		if w := l.brk(i); w > 0 {
			i += w
		} else if l.at(i) >= 0 {
			i++
		}
	}
	l.pos = i
	l.emit(String, start, i)
	return nil
}

// unterminated returns a SyntaxError for an unterminated string literal starting at start.
func (l *lexer) unterminated(start, at, quote, size int, escaped bool) error {
	row := l.row(min(at, len(l.src)-1))
	if k := len(l.modes); k > 0 {
		// A matching quote inside an open replacement field indicates an unclosed '{' in the enclosing f-/t-string.
		if m := l.modes[k-1]; int(m.quote) == quote && m.size == size {
			return l.fail(start, "%c-string: expecting '}'", m.letter())
		}
	}
	switch {
	case size == 3:
		return l.fail(start, "unterminated triple-quoted string literal (detected at line %d)", row)
	case escaped:
		return l.fail(start, "unterminated string literal (detected at line %d); perhaps you escaped the end quote?", row)
	}
	return l.fail(start, "unterminated string literal (detected at line %d)", row)
}

// fstring scans the opening prefix and quotes of an f-string or t-string and pushes a new mode.
func (l *lexer) fstring(start, q int, t, raw bool) error {
	quote := l.src[q]
	size, end := 1, q+1
	if l.at(end) == int(quote) && l.at(end+1) == int(quote) {
		size, end = 3, end+2
	}
	if len(l.modes)+1 >= maxStrings {
		// CPython raises it with the tokenizer past the opening quotes
		col := l.charsBefore(end-1) + 1
		return l.report(classSyntax, start, l.row(start), col, col, "too many nested f-strings or t-strings")
	}
	l.modes = append(l.modes, &mode{quote: quote, size: size, start: start, t: t, raw: raw, literal: true, field: -1})
	l.pos = end
	kind := FStringStart
	if t {
		kind = TStringStart
	}
	l.emit(kind, start, end)
	return nil
}

// literal scans literal text, escaped braces, and closing quotes for the active f-/t-string mode m.
func (l *lexer) literal(m *mode) error {
	start := l.pos
	spec := m.spec && m.field >= 0
	named := false // inside the braces of a \N{...} escape
	i := start
	for run := 0; run < m.size; {
		c := l.at(i)
		if c < 0 {
			return l.cut(m, i)
		}
		if m.size == 1 && (c == '\n' || c == '\r') {
			if spec {
				return l.fail(i, "%c-string: newlines are not allowed in format specifiers for single quoted %c-strings", m.letter(), m.letter())
			}
			return l.cut(m, i)
		}
		if c == int(m.quote) {
			run++
			i++
			continue
		}
		run = 0
		switch c {
		case '{':
			// Treat "{{" as a literal brace outside format specs; otherwise open a replacement field.
			if l.at(i+1) == '{' && !spec {
				i += 2
				continue
			}
			m.field++
			if m.field >= maxFieldDepth {
				// CPython raises it with the tokenizer backed up before the brace
				col := l.charsBefore(i)
				return l.report(classSyntax, i, l.row(i), col, col, "%c-string: expressions nested too deeply", m.letter())
			}
			m.literal, m.spec = false, false
			l.middle(m, start, i)
			return nil
		case '}':
			if named {
				named = false
				i++
				continue
			}
			// Treat "}}" as a literal brace outside format specs and nested brackets; otherwise end the spec or treat as a lone '}'.
			if l.at(i+1) == '}' && !spec && m.depth == 0 {
				i += 2
				continue
			}
			m.literal, m.spec = false, false
			l.middle(m, start, i)
			return nil
		case '\\':
			i++
			if w := l.brk(i); w > 0 {
				i += w
				continue
			}
			// A brace after a backslash is still read as a brace
			if p := l.at(i); p >= 0 && p != '{' && p != '}' {
				i++
				if !m.raw && p == 'N' && l.at(i) == '{' {
					named = true
					i++
				}
			}
			continue
		}
		i++
	}
	end := i - m.size
	l.middle(m, start, end)
	kind := FStringEnd
	if m.t {
		kind = TStringEnd
	}
	l.emit(kind, end, i)
	l.pos = i
	l.modes = l.modes[:len(l.modes)-1]
	return nil
}

// middle emits an FStringMiddle or TStringMiddle token for [start, end) if non-empty and advances pos to end.
func (l *lexer) middle(m *mode, start, end int) {
	if end > start {
		kind := FStringMiddle
		if m.t {
			kind = TStringMiddle
		}
		l.emit(kind, start, end)
	}
	l.pos = end
}

// cut returns a SyntaxError for an unterminated f-string or t-string.
func (l *lexer) cut(m *mode, at int) error {
	row := l.row(min(at, len(l.src)-1))
	if m.size == 3 {
		return l.fail(m.start, "unterminated triple-quoted %c-string literal (detected at line %d)", m.letter(), row)
	}
	return l.fail(m.start, "unterminated %c-string literal (detected at line %d)", m.letter(), row)
}

// twoChars reports whether op is a two-character Python operator (including <> for Barry-as-FLUFL mode).
func twoChars(op string) bool {
	switch op {
	case "!=", "%=", "&=", "**", "*=", "+=", "-=", "->", "//", "/=", ":=", "<<", "<=", "<>", "==", ">=", ">>", "@=", "^=", "|=":
		return true
	}
	return false
}

// threeChars reports whether op is a three-character Python operator.
func threeChars(op string) bool {
	switch op {
	case "**=", "//=", "<<=", ">>=":
		return true
	}
	return false
}

// opWidth returns the byte length (1, 2, or 3) of the operator at the start of s.
func opWidth(s string) int {
	if len(s) < 2 || !twoChars(s[:2]) {
		return 1
	}
	if len(s) >= 3 && threeChars(s[:3]) {
		return 3
	}
	return 2
}

// operator scans an operator or bracket at start, updating open bracket depth and f-/t-string mode state.
func (l *lexer) operator(m *mode, start, c int) error {
	// A colon outside any bracket of a replacement field starts its format spec
	if m != nil && m.field >= 0 && c == ':' && m.depth-1 == m.field {
		m.literal, m.spec = true, true
		return l.op(start, start+1)
	}
	if w := opWidth(l.src[start:]); w > 1 {
		return l.op(start, start+w)
	}
	switch c {
	case '(', '[', '{':
		if len(l.opened) >= maxLevel {
			return l.fail(start, "too many nested parentheses")
		}
		l.opened = append(l.opened, bracket{byte(c), start})
		if m != nil {
			m.depth++
		}
	case ')', ']', '}':
		if err := l.close(m, start, byte(c)); err != nil {
			return err
		}
	default:
		if c < ' ' || c == 0x7f {
			return l.fail(start, "invalid non-printable character U+%04X", c)
		}
	}
	return l.op(start, start+1)
}

// close pops and validates a closing bracket c at start, exiting f-/t-string replacement fields when '}' closes one.
func (l *lexer) close(m *mode, start int, c byte) error {
	if m != nil && m.depth == 0 && c == '}' {
		return l.fail(start, "%c-string: single '}' is not allowed", m.letter())
	}
	k := len(l.opened)
	if k == 0 {
		return l.fail(start, "unmatched '%c'", c)
	}
	open := l.opened[k-1]
	l.opened = l.opened[:k-1]
	if closer(open.char) != c {
		if m != nil && open.char == '{' && m.depth-1 == m.field {
			return l.fail(start, "%c-string: unmatched '%c'", m.letter(), c)
		}
		if row := l.row(open.at); row != l.row(start) {
			return l.fail(start, "closing parenthesis '%c' does not match opening parenthesis '%c' on line %d", c, open.char, row)
		}
		return l.fail(start, "closing parenthesis '%c' does not match opening parenthesis '%c'", c, open.char)
	}
	if m == nil {
		return nil
	}
	m.depth--
	if m.depth < 0 {
		return l.fail(start, "%c-string: unmatched '%c'", m.letter(), c)
	}
	if c == '}' && m.depth == m.field {
		m.field--
		m.literal, m.spec = true, false
	}
	return nil
}

// closer returns the matching closing bracket for c.
func closer(c byte) byte {
	switch c {
	case '(':
		return ')'
	case '[':
		return ']'
	}
	return '}'
}

// place populates Text and 1-based line/column coordinates for all emitted tokens, clamping offsets to the original source length.
func (l *lexer) place() {
	row, col, at := 1, 0, 0
	advance := func(to int) {
		for at < to {
			if w := l.brk(at); w > 0 {
				row, col, at = row+1, 0, at+w
				continue
			}
			_, size := utf8.DecodeRuneInString(l.src[at:])
			col, at = col+1, at+size
		}
	}
	for i := range l.toks {
		t := &l.toks[i]
		advance(t.Start)
		t.Row, t.Col = row, col
		if t.Kind == Newline || t.Kind == NL {
			t.EndRow, t.EndCol = row, col+utf8.RuneCountInString(l.src[t.Start:t.End])
		} else {
			advance(t.End)
			t.EndRow, t.EndCol = row, col
		}
		t.Start, t.End = min(t.Start, l.n), min(t.End, l.n)
		t.Text = l.src[t.Start:t.End]
	}
}

// lineOf returns the 1-based line number of byte offset in src.
func lineOf(src string, offset int) int {
	line := 1
	for i := 0; i < min(offset, len(src)); i++ {
		if src[i] == '\n' || src[i] == '\r' && (i+1 >= len(src) || src[i+1] != '\n') {
			line++
		}
	}
	return line
}

// lineStartOf returns the starting byte offset of the line containing i.
func lineStartOf(src string, i int) int {
	i = min(i, len(src))
	j := i
	if j > 0 && j < len(src) && src[j] == '\n' && src[j-1] == '\r' {
		j--
	}
	for j > 0 {
		c := src[j-1]
		if c == '\n' || c == '\r' && (j >= len(src) || src[j] != '\n') {
			break
		}
		j--
	}
	return j
}

// countChars counts characters in s using CPython's error-replacing UTF-8 decoder rules.
func countChars(s string) int {
	n := 0
	for i := 0; i < len(s); {
		_, w := utf8.DecodeRuneInString(s[i:])
		if w == 1 && s[i] >= utf8.RuneSelf {
			// A truncated multi-byte sequence at the end of s counts as a single replacement character.
			if end, reason := utf8Fault(s, i); reason == "unexpected end of data" {
				i = end
				n++
				continue
			}
		}
		i += w
		n++
	}
	return n
}

// invalidUTF8 checks src (after any leading UTF-8 BOM) for invalid UTF-8 sequences and returns a CPython-formatted SyntaxError.
func invalidUTF8(src string) error {
	text := strings.TrimPrefix(src, "\xef\xbb\xbf")
	skip := len(src) - len(text)
	for i := 0; i < len(text); {
		r, w := utf8.DecodeRuneInString(text[i:])
		if r != utf8.RuneError || w > 1 {
			i += w
			continue
		}
		line := lineOf(text, i)
		col := countChars(text[lineStartOf(text, i):i]) + 1
		return &SyntaxError{Msg: fmt.Sprintf("Non-UTF-8 code starting with '\\x%02x' on line %d, but no encoding declared; see "+
			"https://peps.python.org/pep-0263/ for details", text[i], line), Offset: skip + i, Class: classSyntax, Line: line, Col: col,
			EndLine: line, EndCol: col}
	}
	return nil
}

// utf8Fault returns the end offset and reason for an invalid UTF-8 sequence starting at offset i.
func utf8Fault(src string, i int) (int, string) {
	b := src[i]
	follow := 0
	lo, hi := byte(0x80), byte(0xbf) // the second byte's range, narrower after E0, ED, F0 and F4
	switch {
	case b >= 0xc2 && b <= 0xdf:
		follow = 1
	case b >= 0xe0 && b <= 0xef:
		follow = 2
		if b == 0xe0 {
			lo = 0xa0
		} else if b == 0xed {
			hi = 0x9f
		}
	case b >= 0xf0 && b <= 0xf4:
		follow = 3
		if b == 0xf0 {
			lo = 0x90
		} else if b == 0xf4 {
			hi = 0x8f
		}
	default:
		return i + 1, "invalid start byte"
	}
	for k := 1; k <= follow; k++ {
		if i+k >= len(src) {
			return len(src), "unexpected end of data"
		}
		if c := src[i+k]; k == 1 && (c < lo || c > hi) || k > 1 && (c < 0x80 || c > 0xbf) {
			return i + k, "invalid continuation byte"
		}
	}
	// Every byte in range forms a valid sequence, so the decoder never stops here; the full sequence is reported.
	return i + follow + 1, "invalid continuation byte"
}

// isDigit reports whether c is an ASCII digit.
func isDigit(c int) bool {
	return c >= '0' && c <= '9'
}

// isHex reports whether c is a hexadecimal digit.
func isHex(c int) bool {
	return isDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// isOctal reports whether c is an octal digit.
func isOctal(c int) bool {
	return c >= '0' && c <= '7'
}

// isBinary reports whether c is a binary digit.
func isBinary(c int) bool {
	return c == '0' || c == '1'
}

// nameStart reports whether byte c can start an identifier (CPython's is_potential_identifier_start).
func nameStart(c int) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= utf8.RuneSelf
}

// nameChar reports whether byte c can continue an identifier (CPython's is_potential_identifier_char).
func nameChar(c int) bool {
	return nameStart(c) || isDigit(c)
}
