package pyast

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Kind of a token as CPython's tokenize module reports it: every operator and bracket is an Op
type TokenKind uint8

const (
	EndMarker     TokenKind = iota // the end of the source, the last token of every list
	Name                           // a name: an identifier, a keyword or a soft keyword
	Number                         // a number, its j included for an imaginary one
	String                         // a string or bytes literal that is no f- or t-string, its prefix and quotes included
	Op                             // an operator, a bracket or other punctuation
	Comment                        // a comment, from its # to the end of its line
	Newline                        // the line break that ends a logical line
	NL                             // a line break inside brackets or ending a line that holds no more than a comment
	Indent                         // the indentation that opens a block
	Dedent                         // the end of a block
	FStringStart                   // the prefix and opening quotes of an f-string
	FStringMiddle                  // literal text of an f-string, of its format specs included
	FStringEnd                     // the closing quotes of an f-string
	TStringStart                   // the prefix and opening quotes of a t-string
	TStringMiddle                  // literal text of a t-string, of its format specs included
	TStringEnd                     // the closing quotes of a t-string
)

// Names of the token kinds as tokenize.tok_name holds them
var tokenNames = [...]string{EndMarker: "ENDMARKER", Name: "NAME", Number: "NUMBER", String: "STRING", Op: "OP", Comment: "COMMENT",
	Newline: "NEWLINE", NL: "NL", Indent: "INDENT", Dedent: "DEDENT", FStringStart: "FSTRING_START", FStringMiddle: "FSTRING_MIDDLE",
	FStringEnd: "FSTRING_END", TStringStart: "TSTRING_START", TStringMiddle: "TSTRING_MIDDLE", TStringEnd: "TSTRING_END"}

// The kind's name in CPython's tokenize module, such as NAME or FSTRING_MIDDLE
func (k TokenKind) String() string {
	if int(k) < len(tokenNames) {
		return tokenNames[k]
	}
	return fmt.Sprintf("TokenKind(%d)", uint8(k))
}

// One token: its kind and text, byte offsets [Start, End) in the source, and CPython's (row from 1, column in code points) of both ends.
// Text is the source at [Start, End). A NEWLINE or NL ends on its own row, one column past its start for each character of its line
// break (one for the empty one where the source ends without a line break); a DEDENT and ENDMARKER are empty, and those that close the
// source sit at column 0 of the row after its last line, as CPython reports them
type Token struct {
	Kind                     TokenKind
	Text                     string
	Start, End               int
	Row, Col, EndRow, EndCol int
}

// Source that CPython refuses: its message as CPython words it, the byte offset in the source of the character it is about, and the
// exception ast.parse raises for it as CPython reports it
type SyntaxError struct {
	Msg    string
	Offset int
	// The exception's class: SyntaxError, or its subclass IndentationError or TabError
	Class string
	// The exception's lineno, offset, end_lineno and end_offset: lines from 1 and offsets counting the characters of a line from 1, as
	// CPython computes them, 0 and -1 kept where it gives those, and all four 0 where it gives none (a source holding a NUL)
	Line, Col, EndLine, EndCol int
}

// The message with the offset it is about
func (e *SyntaxError) Error() string {
	return fmt.Sprintf("%s (at byte %d)", e.Msg, e.Offset)
}

// Limits of CPython's tokenizer
const (
	tabSize       = 8   // a tab moves indentation to the next multiple of this column (TABSIZE)
	maxIndent     = 100 // indentation levels open at once, the outermost included (MAXINDENT)
	maxLevel      = 200 // brackets open at once, the braces of f- and t-string replacement fields included (MAXLEVEL)
	maxStrings    = 150 // f- and t-strings open inside one another, plus one (MAXFSTRINGLEVEL)
	maxFieldDepth = 3   // replacement fields nested inside the format specs of one string, the outermost included (MAX_EXPR_NESTING)
)

// The classes of the exceptions ast.parse raises for source it refuses
const (
	classSyntax      = "SyntaxError"
	classIndentation = "IndentationError"
	classTab         = "TabError"
)

// Tokenize reads src as CPython 3.14 reads Python source for ast.parse and gives the tokens its tokenize module gives: comments and NL
// tokens included, every operator and bracket an Op, an INDENT holding the indentation and a NEWLINE or NL the line break as written
// (\n, \r\n and a lone \r all end a line), an empty NEWLINE or NL where the source ends without a line break, and ENDMARKER last. The
// literal text of an f- or t-string between its quotes and replacement fields is one FStringMiddle or TStringMiddle token spanning
// exactly what is written, its escapes and doubled braces included (CPython's tokenizer cuts it after the first brace of each pair),
// and never an empty one.
//
// It fails with a *SyntaxError, and the tokens read before the fault, wherever ast.parse fails in its tokenizer: a NUL byte, text that
// is no UTF-8, a string the end of its line or of the source cuts off, a bracket left open, closed when none is open or by the wrong
// kind, more than 200 brackets open, an unindent to no outer level, tabs and spaces that disagree about indentation, more than 99
// indentation levels, a backslash that does not end its line or that ends the source, an invalid number, a character no identifier
// may hold, incompatible string prefixes, and the faults of f- and t-strings: a single }, a newline in the format spec of one quoted
// with a single quote, replacement fields nested more than three deep in format specs and more than 149 strings nested
func Tokenize(src string) ([]Token, error) {
	l, err := lex(src)
	return l.toks, err
}

// Reads src whole, as Tokenize does, and gives the reading state with the tokens and what the fault, if any, leaves for the parser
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

// Reading state of Tokenize (CPython's tok_state)
type lexer struct {
	src     string    // the source, with the line break CPython adds when it ends without one
	n       int       // length of the source as given
	pos     int       // offset of the next byte to read
	toks    []Token   // the tokens read
	bol     bool      // a line starts at pos, so its indentation is read next
	lone    bool      // the comment just read is alone on its line, which then ends in NL (comment_newline)
	indents []indent  // the indentation levels open, the outermost first
	pending int       // INDENT tokens still to give when above zero, DEDENT tokens when below
	line    int       // offset where the line whose indentation was read last starts
	opened  []bracket // the brackets open, the innermost last
	modes   []*mode   // the f- and t-strings open, the innermost last
	// The fault is one CPython's tokenizer reports without raising (E_DEDENT, E_TABSPACE, E_TOODEEP, E_LINECONT and E_EOF): the
	// parser raises it when it reads that far, and CPython's check of the rest of the source never puts it before another error
	quiet bool
	// The fault was met inside an f- or t-string, where CPython's check of the rest of the source keeps the parser's error
	inString bool
}

// One indentation level: its column with a tab moving to the next multiple of 8, and with a tab as one column; every line must agree
// on both
type indent struct{ col, alt int }

// An open bracket and its offset
type bracket struct {
	char byte
	at   int
}

// An f- or t-string being read (CPython's tokenizer_mode)
type mode struct {
	quote   byte
	size    int  // 1, or 3 for a triple-quoted string
	start   int  // offset of its prefix
	t       bool // a t-string
	raw     bool // its prefix holds r, so backslashes escape nothing
	literal bool // its literal text is read next, else the expression of a replacement field
	depth   int  // brackets open inside it, the braces of its replacement fields included (curly_bracket_depth)
	field   int  // nesting of the replacement field read: 0 in the literal text, 1 in that field's format spec, -1 outside any
	spec    bool // a format spec is read
}

// Letter of the string's prefix that CPython names it by in messages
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

// Length of the line break at offset i: 2 for \r\n, 1 for a lone \r or \n, 0 where none starts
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

// Offset of the line break that ends the line holding offset i, or the end of the source
func (l *lexer) lineEnd(i int) int {
	for i < len(l.src) && l.brk(i) == 0 {
		i++
	}
	return i
}

// Row from 1 of the line holding offset i, a \r\n counted once
func (l *lexer) row(i int) int {
	return lineOf(l.src, i)
}

// Offset where the line holding offset i starts: after the line break before it, the \n of a \r\n read with its \r
func (l *lexer) lineStart(i int) int {
	return lineStartOf(l.src, i)
}

// The characters of the line holding offset i that come before it, a character cut short counted whole
func (l *lexer) charsBefore(i int) int {
	return countChars(l.src[l.lineStart(i):min(i, len(l.src))])
}

// Records a token of the kind over [start, end); its text, row and columns are set when reading ends
func (l *lexer) emit(kind TokenKind, start, end int) {
	l.toks = append(l.toks, Token{Kind: kind, Start: start, End: end})
}

// Records an Op over [start, end) and goes on after it
func (l *lexer) op(start, end int) error {
	l.pos = end
	l.emit(Op, start, end)
	return nil
}

// Error of the class about the character at offset at, which CPython places on the given line from offset col to offset endCol
func (l *lexer) report(class string, at, line, col, endCol int, format string, args ...any) error {
	return &SyntaxError{Msg: fmt.Sprintf(format, args...), Offset: min(at, l.n), Class: class, Line: line, Col: col, EndLine: line,
		EndCol: endCol}
}

// SyntaxError about the character at offset at, CPython's tokenizer standing right after it (_PyTokenizer_syntaxerror): its offset
// counts the characters of the line up to and with it
func (l *lexer) fail(at int, format string, args ...any) error {
	col := l.charsBefore(at) + 1
	return l.report(classSyntax, at, l.row(at), col, col, format, args...)
}

// Error about the byte offset at that CPython's parser raises for a tokenizer fault it learns of only by its code, the tokenizer
// standing at the end of the line holding offset i (tok->cur = tok->inp): one character past the line's text, its line break, with no
// end (an end of -1)
func (l *lexer) failLineEnd(class string, at, i int, format string, args ...any) error {
	l.quiet = true
	col := countChars(l.src[l.lineStart(i):l.lineEnd(i)]) + 1
	return l.report(class, at, l.row(i), col, -1, format, args...)
}

// Reads every token of the source, ENDMARKER last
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

// Reads the next token outside the literal text of f- and t-strings, m being the innermost string open or nil (CPython's
// tok_get_normal_mode); reports whether it was ENDMARKER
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

// Reads the indentation of the line that starts at pos and opens or closes indentation levels by it (the atbol block of
// tok_get_normal_mode); reports whether the line is blank, holding no more than whitespace and a comment. A fault of the indentation
// is raised by CPython's parser from its code, at the start of the line with no end, the unindent at the end of the line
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
			// The first backslash of the indentation fixes its column, whatever the joined line adds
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

// Joins the line ending in the backslash at offset at to the next one (CPython's tok_continuation_line). A character after the
// backslash and the end of the source after it are faults CPython's parser raises from their codes: the first where the tokenizer
// stands after that character with no end (E_LINECONT), the second at the end of the backslash's line (E_EOF)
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

// Error about the innermost bracket left open where the source ends (raise_unclosed_parentheses_error): at the bracket, with an end of
// 0, as CPython's parser raises it from the tokenizer's E_EOF
func (l *lexer) unclosed() error {
	l.quiet = true
	return l.unclosedAt(l.opened[len(l.opened)-1])
}

// Error that the bracket b was never closed, at the bracket with an end of 0
func (l *lexer) unclosedAt(b bracket) error {
	return l.report(classSyntax, b.at, l.row(b.at), l.charsBefore(b.at)+1, 0, "'%c' was never closed", b.char)
}

// Reads the token whose first byte c is at start; blank tells that the line holds nothing before it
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

// Reads a name, or the prefix of the string that follows it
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

// The two letters of a string prefix that may not stand together, quoted and joined by "and" as CPython names them, empty when the
// prefix is valid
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

// Checks that the name at [start, end), which holds a character past ASCII, is an identifier as CPython 3.14's tables read one: an
// XID_Start character or _, then XID_Continue characters, each as written (CPython's verify_identifier; NFKC comes after, when the
// parser makes the name)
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

// Reads a number whose first digit is at start (CPython's number branch of tok_get_normal_mode)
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

// Reads the digits of a hexadecimal, octal or binary number starting at start, after its 0x, 0o or 0b at i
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

// Reads a decimal number starting with 0 at start: its integer part may hold no other digit than 0 unless a point, an exponent or a j
// follows it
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

// Reads decimal digits from i, a single underscore allowed between two of them (CPython's tok_decimal_tail); returns the offset after
// them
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

// Reads the digits that follow the point of a number starting at start, i being the offset after the point, then its exponent and j
func (l *lexer) fraction(start, i int) error {
	if isDigit(l.at(i)) {
		var err error
		if i, err = l.digits(i); err != nil {
			return err
		}
	}
	return l.exponent(start, i)
}

// Reads the exponent and the j of an imaginary number that may follow the digits of a number starting at start and ending at i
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

// Checks the character at offset i, right after a number (CPython's verify_end_of_number): one of the keywords that may follow a number
// in valid code (and, else, for, if, in, is, not, or) is allowed, any other ASCII letter, digit or underscore makes the literal invalid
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

// Whether rest is written at offset i with no character of a name right after it
func (l *lexer) keyword(i int, rest string) bool {
	return strings.HasPrefix(l.src[i:], rest) && !nameChar(l.at(i+len(rest)))
}

// Records the number at [start, end) and goes on after it
func (l *lexer) numeral(start, end int) error {
	l.pos = end
	l.emit(Number, start, end)
	return nil
}

// Reads a string that is no f- or t-string, its prefix starting at start and its opening quote at q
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
		// A backslash takes the character after it, a whole line break included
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

// Error about the string starting at start that the line break or end of the source at offset at cuts off; escaped tells that a
// backslash came before one of its quotes
func (l *lexer) unterminated(start, at, quote, size int, escaped bool) error {
	row := l.row(min(at, len(l.src)-1))
	if k := len(l.modes); k > 0 {
		// A string quoted as the f- or t-string around it is that string's end, reached with a replacement field open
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

// Reads the prefix and opening quotes of an f- or t-string, its prefix starting at start and its opening quote at q, and opens it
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

// Reads the literal text of the f- or t-string m from pos up to its next replacement field, the end of a format spec or its closing
// quotes, and the closing quotes (CPython's tok_get_fstring_mode)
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
			// Doubled, a brace of the text; else a replacement field opens, which a format spec always does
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
			// Doubled in the text outside any field, a brace of the text; else it ends a format spec, or is read as a lone }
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

// Records the literal text [start, end) of m as one FStringMiddle or TStringMiddle token when it holds any, and goes on at end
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

// Error about the f- or t-string m that the line break or end of the source at offset at cuts off
func (l *lexer) cut(m *mode, at int) error {
	row := l.row(min(at, len(l.src)-1))
	if m.size == 3 {
		return l.fail(m.start, "unterminated triple-quoted %c-string literal (detected at line %d)", m.letter(), row)
	}
	return l.fail(m.start, "unterminated %c-string literal (detected at line %d)", m.letter(), row)
}

// CPython's operators of two characters, <> among them (the parser refuses it), and of three
var (
	twoChars = map[string]bool{"!=": true, "%=": true, "&=": true, "**": true, "*=": true, "+=": true, "-=": true, "->": true,
		"//": true, "/=": true, ":=": true, "<<": true, "<=": true, "<>": true, "==": true, ">=": true, ">>": true, "@=": true, "^=": true,
		"|=": true}
	threeChars = map[string]bool{"**=": true, "//=": true, "<<=": true, ">>=": true}
)

// Length of the operator at the start of s: three or two characters where CPython has such an operator, else one
func opWidth(s string) int {
	if len(s) < 2 || !twoChars[s[:2]] {
		return 1
	}
	if len(s) >= 3 && threeChars[s[:3]] {
		return 3
	}
	return 2
}

// Reads the operator or bracket at start, keeping count of the brackets open, m being the innermost f- or t-string open or nil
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

// Closes the innermost bracket open with the closer c at start, refusing one that closes no open bracket or another kind of bracket,
// and ends a replacement field its brace closes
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

// The bracket that closes the opening bracket c
func closer(c byte) byte {
	switch c {
	case '(':
		return ')'
	case '[':
		return ']'
	}
	return '}'
}

// Sets the text, rows and columns of every token, and moves offsets past the source as given (the line break added at its end) back
// to its end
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

// Row from 1 of the byte offset in src, each of \r\n, \r and \n ending a line
func lineOf(src string, offset int) int {
	line := 1
	for i := 0; i < min(offset, len(src)); i++ {
		if src[i] == '\n' || src[i] == '\r' && (i+1 >= len(src) || src[i+1] != '\n') {
			line++
		}
	}
	return line
}

// Offset where the line holding offset i of src starts, each of \r\n, \r and \n ending a line; the \n of a \r\n belongs to the line
// its \r ends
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

// Characters of s as CPython's decoder counts them with errors replaced: a valid sequence and each byte that starts no valid sequence
// are one character, and a sequence cut short at the end is one
func countChars(s string) int {
	n := 0
	for i := 0; i < len(s); {
		_, w := utf8.DecodeRuneInString(s[i:])
		if w == 1 && s[i] >= utf8.RuneSelf {
			// A lead byte whose sequence the end of s cuts short decodes, replaced, as one character with its continuation bytes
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

// Error about the first bytes of src that are no UTF-8, worded and placed as CPython 3.14 refuses source of bytes without an encoding
// declaration that does not decode: the first byte of the sequence that fails, its line, and its column counting the characters
// before it on the line, a leading byte order mark left out as CPython drops it before decoding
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

// End and reason of the invalid UTF-8 sequence at offset i, as CPython's decoder reports them: a byte no sequence starts with, a byte
// that cannot follow those before it, or the end of the text before the sequence is whole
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
	// Every byte in range makes a sequence that decodes, so the decoder never stops here; the whole sequence is reported
	return i + follow + 1, "invalid continuation byte"
}

// Whether c is an ASCII digit
func isDigit(c int) bool {
	return c >= '0' && c <= '9'
}

// Whether c is a hexadecimal digit
func isHex(c int) bool {
	return isDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// Whether c is an octal digit
func isOctal(c int) bool {
	return c >= '0' && c <= '7'
}

// Whether c is a binary digit
func isBinary(c int) bool {
	return c == '0' || c == '1'
}

// Whether the byte c may start a name: an ASCII letter, _, or any byte of a character past ASCII (CPython's
// is_potential_identifier_start)
func nameStart(c int) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= utf8.RuneSelf
}

// Whether the byte c may continue a name (CPython's is_potential_identifier_char)
func nameChar(c int) bool {
	return nameStart(c) || isDigit(c)
}
