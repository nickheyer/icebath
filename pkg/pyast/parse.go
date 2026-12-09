package pyast

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Rules CPython's parser holds open at once before it refuses the source as too complex (MAXSTACK, the same on every platform but
// WASI)
const maxStack = 6000

// Kind of the token that stands past the last one Tokenize read when it failed: reading it fails the parse with the tokenizer's error
const brokenToken TokenKind = 0xff

// ErrTooComplex is the error of Parse for source nested deeper than CPython's parser goes, where ast.parse raises MemoryError and not
// SyntaxError
var ErrTooComplex = errors.New("Parser stack overflowed - Python source too complex to parse")

// Source CPython parses but cannot hold in a syntax tree, where ast.parse raises ValueError worded as Msg: a name that NFKC turns into
// None, True or False, refused as CPython's parser makes the identifier of each NAME it reads
type ValueError struct {
	Msg string
}

// The message
func (e *ValueError) Error() string {
	return e.Msg
}

// Parse reads src as CPython 3.14's ast.parse(src) does, in mode exec and without type comments, and gives the Module of its syntax
// tree. It fails with a *SyntaxError where ast.parse raises SyntaxError, IndentationError or TabError, worded, classed and placed as
// CPython does it, with a *ValueError where it raises ValueError, and with ErrTooComplex where CPython's parser runs out of stack. A
// first pass reads the grammar alone; when it fails without an error of its own, a second pass with the invalid_* rules looks for the
// specific message, and a fault the tokenizer finds further on in the source wins over the parser's error as it does in CPython. A
// module that parses then has its leading __future__ imports checked, as ast.parse checks them
func Parse(src string) (*Node, error) {
	l, err := lex(src)
	if err != nil && len(l.toks) == 0 {
		return nil, err
	}
	p := &parser{src: src, broken: err, lex: l, memo: map[memoKey]memoVal{}}
	p.load(l.toks)
	if mod := p.file(); mod != nil && p.err == nil {
		if err := p.futures(mod); err != nil {
			return nil, err
		}
		return mod, nil
	}
	return nil, p.failure()
}

// State of one parse (CPython's Parser)
type parser struct {
	src     string
	toks    []Token // the tokens the grammar reads: no comment or NL, ENDMARKER last, or a brokenToken where Tokenize failed
	levels  []int   // brackets open after each token (CPython's token level)
	broken  error   // the error of Tokenize, nil when it read the whole source
	lex     *lexer  // the tokenizer's state where it stopped
	starts  []int   // offset where each line of src starts, a \r\n, a lone \r and a \n each ending one
	last    int     // the last line CPython's tokenizer reads: the line the source ends on, its line break added when it has none
	pos     int     // the next token (CPython's mark)
	far     int     // the furthest token read (fill - 1)
	depth   int     // rules open (level)
	err     error   // the error raised (CPython's error indicator)
	invalid bool    // the second pass, which tries the invalid_* rules (call_invalid_rules)
	flufl   bool    // from __future__ import barry_as_FLUFL was read: <> is the inequality and != is refused
	inField rune    // non-zero ('f' or 't') inside the expression part of an f- or t-string replacement field
	memo    map[memoKey]memoVal
}

// Rules whose results CPython's parser keeps per position
type rule uint8

const (
	ruleSimpleStmt rule = iota
	ruleBlock
	ruleExpression
	ruleStarExpression
	ruleDisjunction
	ruleConjunction
	ruleInversion
	ruleFactor
	ruleAwaitPrimary
	ruleStarTarget
	ruleTargetWithStarAtom
	ruleDelTarget
	ruleClosedPattern
	ruleStarPattern
	ruleTypeParam
	ruleArguments
	ruleStrings
	ruleInvalidNamedExpression
	ruleTPrimary
)

type memoKey struct {
	pos  int
	rule rule
}

// What a rule read at a position: where it stopped and its result, ok false for a rule that failed there
type memoVal struct {
	end         int
	node        *Node
	nodes, more []*Node
	ok          bool
}

// Keeps the tokens the grammar reads and the bracket level after each, puts a brokenToken where Tokenize stopped at a fault, and
// notes where the lines of the source start
func (p *parser) load(toks []Token) {
	p.starts = []int{0}
	for i := 0; i < len(p.src); i++ {
		if c := p.src[i]; c == '\n' || c == '\r' && (i+1 >= len(p.src) || p.src[i+1] != '\n') {
			p.starts = append(p.starts, i+1)
		}
	}
	p.last = len(p.starts)
	if p.last > 1 && p.starts[p.last-1] == len(p.src) {
		p.last--
	}
	level := 0
	commentStart := -1
	for _, t := range toks {
		switch t.Kind {
		case Comment:
			if commentStart < 0 {
				commentStart = t.Start
			}
			continue
		case NL:
			commentStart = -1
			continue
		case Newline:
			if commentStart >= 0 {
				t.Start = commentStart
				commentStart = -1
			}
		default:
			commentStart = -1
		}
		if t.Kind == Op {
			switch t.Text {
			case "(", "[", "{":
				level++
			case ")", "]", "}":
				level = max(level-1, 0)
			}
		}
		p.toks = append(p.toks, t)
		p.levels = append(p.levels, level)
	}
	if p.broken != nil {
		end := 0
		if k := len(p.toks); k > 0 {
			end = p.toks[k-1].End
		}
		p.toks = append(p.toks, Token{Kind: brokenToken, Start: end, End: end})
		p.levels = append(p.levels, level)
	}
}

// Error of a parse that failed, chosen as CPython chooses it (_PyPegen_run_parser and _PyPegen_set_syntax_error): an error that is no
// SyntaxError stands, the second pass runs when the first raised nothing, a generic error points at the furthest token the first pass
// read, and a fault the tokenizer finds later in the source replaces a SyntaxError of the parser
func (p *parser) failure() error {
	if p.final() {
		return p.err
	}
	last := p.far
	if p.err == nil {
		p.pos, p.depth, p.invalid = 0, 0, true
		clear(p.memo)
		p.file()
		if p.final() {
			return p.err
		}
	}
	if p.err == nil {
		switch t := &p.toks[min(last, len(p.toks)-1)]; t.Kind {
		case Indent:
			p.raiseLast(classIndentation, "unexpected indent")
		case Dedent:
			p.raiseLast(classIndentation, "unexpected unindent")
		default:
			if !p.flufl && t.Kind == Op && t.Text == "<>" {
				short := *t
				short.Text = "<"
				short.End = short.Start + 1
				p.raiseSpan(classSyntax, p.tokSpan(&short), "invalid syntax")
			} else {
				p.raiseSpan(classSyntax, p.tokSpan(t), "invalid syntax")
			}
		}
	}
	if p.broken != nil {
		if se, ok := p.err.(*SyntaxError); ok && se.Class == classSyntax {
			if err := p.tokenizerWins(); err != nil {
				return err
			}
		}
	}
	return p.err
}

// Whether the error raised stands whatever follows: the stack ran out, the name of a ValueError, or the tokenizer's own fault, which
// the parser read
func (p *parser) final() bool {
	var value *ValueError
	return errors.Is(p.err, ErrTooComplex) || errors.As(p.err, &value) || p.broken != nil && p.err == p.broken
}

// The tokenizer's fault further on in the source that replaces the parser's SyntaxError, or nil, as CPython's check of the rest of
// the source decides (_PyPegen_tokenize_full_source_to_check_for_errors): a fault it raises wins unless it is met inside an f- or
// t-string; a fault it only signals never does, but where brackets are open at it, the innermost of them wins as never closed when it
// opened on a line before the one of the last token read
func (p *parser) tokenizerWins() error {
	if p.lex.inString {
		return nil
	}
	if !p.lex.quiet {
		return p.broken
	}
	if k := len(p.lex.opened); k > 0 {
		b := p.lex.opened[k-1]
		line, _, _, _ := p.ctok(&p.toks[min(p.far, len(p.toks)-1)])
		if line > lineOf(p.src, b.at) {
			return p.lex.unclosedAt(b)
		}
	}
	return nil
}

// Line from 1 that holds the byte offset i of the source
func (p *parser) lineAt(i int) int {
	return sort.SearchInts(p.starts, i+1)
}

// Text of line from 1 without its line break
func (p *parser) lineText(line int) string {
	if line < 1 || line > len(p.starts) {
		return ""
	}
	start := p.starts[line-1]
	end := start
	for end < len(p.src) && p.src[end] != '\n' && p.src[end] != '\r' {
		end++
	}
	return p.src[start:end]
}

// Where CPython's tokenizer gives the parser the token t: its line and byte column of both ends, -1 for the columns of INDENT, DEDENT
// and ENDMARKER, which have none. A NEWLINE spans its line break as one byte, as CPython reads \r\n as \n; a DEDENT and ENDMARKER at the
// end of the source sit on the last line read
func (p *parser) ctok(t *Token) (line, col, endLine, endCol int) {
	switch t.Kind {
	case Indent:
		return t.Row, -1, t.Row, -1
	case Dedent, EndMarker:
		if t.Start >= len(p.src) {
			return p.last, -1, p.last, -1
		}
		return t.Row, -1, t.Row, -1
	case Newline:
		line = p.lineAt(t.Start)
		col = t.Start - p.starts[line-1]
		return line, col, line, p.newlineEnd(t) - p.starts[line-1] + 1
	}
	line, endLine = p.lineAt(t.Start), p.lineAt(t.End)
	return line, t.Start - p.starts[line-1], endLine, t.End - p.starts[endLine-1]
}

// Where CPython's tokenizer stands once it gave the furthest token read: its line and byte column. After a NEWLINE it stands past the
// line break, after an INDENT or DEDENT past the indentation, and at the end of the source past the line break of the last line
func (p *parser) cursor() (line, col int) {
	t := &p.toks[min(p.far, len(p.toks)-1)]
	switch t.Kind {
	case Indent:
		return t.Row, t.End - p.starts[t.Row-1]
	case Dedent, EndMarker:
		if t.Start >= len(p.src) {
			return p.last, len(p.lineText(p.last)) + 1
		}
		return t.Row, t.Start - p.starts[t.Row-1]
	case Newline:
		line = p.lineAt(t.Start)
		return line, p.newlineEnd(t) - p.starts[line-1] + 1
	}
	line = p.lineAt(t.End)
	return line, t.End - p.starts[line-1]
}

// newlineEnd returns the byte offset just before the line break of a Newline token.
func (p *parser) newlineEnd(t *Token) int {
	nl := t.End
	if nl > t.Start && nl <= len(p.src) {
		if p.src[nl-1] == '\n' {
			nl--
			if nl > t.Start && p.src[nl-1] == '\r' {
				nl--
			}
		} else if p.src[nl-1] == '\r' {
			nl--
		}
	}
	return nl
}

// Where CPython's parser places an error before it turns byte columns into characters: lines from 1 and byte offsets in them from 1
// (0 and -1 kept as CPython passes them), and the byte offset in the source the error is about
type span struct {
	line, col, endLine, endCol, at int
}

// The span of the node n (RAISE_SYNTAX_ERROR_KNOWN_LOCATION of a node)
func (p *parser) nodeSpan(n *Node) span {
	line, endLine := p.lineAt(n.Start), p.lineAt(n.End)
	return span{line, n.Start - p.starts[line-1] + 1, endLine, n.End - p.starts[endLine-1] + 1, n.Start}
}

// The span of the token t, columns of -1 becoming 0 (RAISE_SYNTAX_ERROR_KNOWN_LOCATION of a token)
func (p *parser) tokSpan(t *Token) span {
	line, col, endLine, endCol := p.ctok(t)
	return span{line, col + 1, endLine, endCol + 1, t.Start}
}

// From the start of a to the end of b (RAISE_SYNTAX_ERROR_KNOWN_RANGE)
func to(a, b span) span {
	return span{a.line, a.col, b.endLine, b.endCol, a.at}
}

// From the start of a to where the tokenizer stands (RAISE_SYNTAX_ERROR_STARTING_FROM, the end CURRENT_POS)
func (p *parser) toCursor(a span) span {
	line, col := p.cursor()
	return span{a.line, a.col, line, col, a.at}
}

// The span _PyPegen_raise_error gives the token t: its start, or where the tokenizer stands for a token with no columns, and its end,
// or none (-1)
func (p *parser) lastSpan(t *Token) span {
	line, col, endLine, endCol := p.ctok(t)
	s := span{line, col + 1, endLine, endCol + 1, t.Start}
	if col < 0 {
		cline, ccol := p.cursor()
		s.col = ccol
		s.at = min(p.starts[min(cline, len(p.starts))-1]+ccol, len(p.src))
	}
	if endCol < 0 {
		s.endCol = -1
	}
	return s
}

// Raises the error of the class the message format fills at s, unless an error is raised already. Its columns become characters as
// CPython's _PyPegen_raise_error_known_location makes them, counted in the text of the error's first line, with its line break when
// the tokenizer stands on that line, and each held to one past that text
func (p *parser) raiseSpan(class string, s span, format string, args ...any) {
	if p.err != nil {
		return
	}
	text := p.lineText(s.line)
	if line, _ := p.cursor(); line <= s.line {
		text += "\n"
	}
	col, endCol := charOffset(text, s.col), s.endCol
	if endCol > 0 {
		endCol = charOffset(text, endCol)
	}
	p.err = &SyntaxError{Msg: fmt.Sprintf(format, args...), Offset: min(s.at, len(p.src)), Class: class, Line: s.line, Col: col,
		EndLine: s.endLine, EndCol: endCol}
}

// Characters of the first n bytes of text, n held to one past its end where CPython's terminating NUL counts as one more
// (_PyPegen_byte_offset_to_character_offset)
func charOffset(text string, n int) int {
	switch {
	case n <= 0:
		return 0
	case n > len(text):
		return countChars(text) + 1
	}
	return countChars(text[:n])
}

// Raises the error of the class at the furthest token read (RAISE_SYNTAX_ERROR and RAISE_INDENTATION_ERROR)
func (p *parser) raiseLast(class, format string, args ...any) {
	p.raiseSpan(class, p.lastSpan(&p.toks[min(p.far, len(p.toks)-1)]), format, args...)
}

// Raises the SyntaxError at the next token, which it reads (RAISE_SYNTAX_ERROR_ON_NEXT_TOKEN)
func (p *parser) raiseNext(format string, args ...any) {
	if p.err != nil {
		return
	}
	p.raiseSpan(classSyntax, p.lastSpan(p.tok()), format, args...)
}

// Raises the SyntaxError at s
func (p *parser) raise(s span, format string, args ...any) {
	p.raiseSpan(classSyntax, s, format, args...)
}

// Raises the ValueError CPython's parser raises making the identifier of a name that NFKC turns into None, True or False
// (_PyPegen_new_identifier), unless an error is raised already
func (p *parser) forbidden(t *Token) bool {
	if p.err != nil {
		return true
	}
	for i := 0; i < len(t.Text); i++ {
		if t.Text[i] >= utf8.RuneSelf {
			switch id := identifier(t.Text); id {
			case "None", "True", "False":
				p.err = &ValueError{Msg: fmt.Sprintf("identifier field can't represent '%s' constant", id)}
				return true
			}
			return false
		}
	}
	return false
}

// The SyntaxError of CPython's check of the __future__ imports that open the module, after its docstring (future_parse): a feature it
// does not know, and braces, placed at the alias with its columns in bytes from 1, as CPython leaves them; nil when they pass
func (p *parser) futures(mod *Node) error {
	body := mod.Fields[0]
	i := 0
	if len(body) > 0 && body[0].Kind == Expr && body[0].Fields[0][0].Kind == Constant && body[0].Fields[0][0].IsStr {
		i = 1
	}
	for ; i < len(body); i++ {
		s := body[i]
		if s.Kind != ImportFrom || s.Int != 0 || s.Ident != "__future__" {
			return nil
		}
		for _, a := range s.Fields[0] {
			var msg string
			switch a.Ident {
			case "nested_scopes", "generators", "division", "absolute_import", "with_statement", "print_function", "unicode_literals",
				"barry_as_FLUFL", "generator_stop", "annotations":
				continue
			case "braces":
				msg = "not a chance"
			default:
				// CPython formats the feature with %.100s: its first 100 bytes, a character they cut short replaced
				name := a.Ident
				if len(name) > 100 {
					name = strings.ToValidUTF8(name[:100], "\xef\xbf\xbd")
				}
				msg = "future feature " + name + " is not defined"
			}
			s := p.nodeSpan(a)
			return &SyntaxError{Msg: msg, Offset: a.Start, Class: classSyntax, Line: s.line, Col: s.col, EndLine: s.endLine,
				EndCol: s.endCol}
		}
	}
	return nil
}

// Opens levels more rules, as CPython counts them; false when the parse already failed or the stack would pass maxStack
func (p *parser) enter(levels int) bool {
	if p.err != nil {
		return false
	}
	if p.depth+levels > maxStack {
		p.err = ErrTooComplex
		return false
	}
	p.depth += levels
	return true
}

// Closes levels rules
func (p *parser) leave(levels int) {
	p.depth -= levels
}

// Result of rule r at the position, read once by parse and then kept
func (p *parser) memoNode(r rule, parse func() *Node) *Node {
	start := p.pos
	if v, ok := p.memo[memoKey{start, r}]; ok {
		p.pos = v.end
		return v.node
	}
	n := parse()
	if n == nil {
		p.pos = start
	}
	p.memo[memoKey{start, r}] = memoVal{end: p.pos, node: n, ok: n != nil}
	return n
}

// Token at index i, which counts as read; reading the brokenToken raises the tokenizer's fault
func (p *parser) at(i int) *Token {
	i = min(i, len(p.toks)-1)
	p.far = max(p.far, i)
	t := &p.toks[i]
	if t.Kind == brokenToken && p.err == nil {
		p.err = p.broken
	}
	return t
}

// The next token
func (p *parser) tok() *Token {
	return p.at(p.pos)
}

// Reads the next token when it has kind k
func (p *parser) kind(k TokenKind) *Token {
	if t := p.tok(); t.Kind == k {
		p.pos++
		return t
	}
	return nil
}

// Reads the next token when it is the operator s
func (p *parser) op(s string) *Token {
	if t := p.tok(); t.Kind == Op && t.Text == s {
		p.pos++
		return t
	}
	return nil
}

// Reads the next token when it is the keyword or soft keyword s
func (p *parser) word(s string) *Token {
	if t := p.tok(); t.Kind == Name && t.Text == s {
		p.pos++
		return t
	}
	return nil
}

// Whether the next token is the operator or keyword s, read without moving on
func (p *parser) is(s string) bool {
	t := p.tok()
	return (t.Kind == Op || t.Kind == Name) && t.Text == s
}

// Reads the next token when it is a NAME: a name that is no keyword
func (p *parser) name() *Token {
	if t := p.tok(); t.Kind == Name && !keyword(t.Text) && !p.forbidden(t) {
		p.pos++
		return t
	}
	return nil
}

// Whether the next token is a soft keyword
func (p *parser) softKeyword() bool {
	t := p.tok()
	if t.Kind != Name {
		return false
	}
	switch t.Text {
	case "_", "case", "match", "type":
		return true
	}
	return false
}

// Whether s is a hard keyword of Python 3.14, never a NAME
func keyword(s string) bool {
	switch s {
	case "False", "None", "True", "and", "as", "assert", "async", "await", "break", "class", "continue", "def", "del", "elif", "else",
		"except", "finally", "for", "from", "global", "if", "import", "in", "is", "lambda", "nonlocal", "not", "or", "pass", "raise",
		"return", "try", "while", "with", "yield":
		return true
	}
	return false
}

// Reads the operator s that must come next, and raises "expected 's'" at the next token when it does not (a forced token)
func (p *parser) forced(s string) bool {
	if p.op(s) != nil {
		return true
	}
	if t := p.tok(); p.err == nil {
		p.raise(p.tokSpan(t), "expected '%s'", s)
	}
	return false
}

// End of what a rule read: the end of the last token it read that is no NEWLINE, INDENT, DEDENT or ENDMARKER
func (p *parser) endAt() int {
	for i := p.pos - 1; i >= 0; i-- {
		switch p.toks[i].Kind {
		case Newline, Indent, Dedent, EndMarker:
			continue
		}
		return p.toks[i].End
	}
	return 0
}

// Node of kind k for what the rule read from token start on, with its fields in the order of k.Fields()
func (p *parser) make(k Kind, start int, fields ...[]*Node) *Node {
	return &Node{Kind: k, Start: p.toks[start].Start, End: p.endAt(), Fields: fields}
}

// Node of kind k as make gives it, with its last field the expression context c
func (p *parser) withCtx(k Kind, start int, c Kind, fields ...[]*Node) *Node {
	n := p.make(k, start, fields...)
	n.Fields = append(n.Fields, ctxOf(c, n))
	return n
}

// Context field c of the expression n, a node empty at the start of n
func ctxOf(c Kind, n *Node) []*Node {
	return []*Node{{Kind: c, Start: n.Start, End: n.Start}}
}

// The field of one node, empty when n is nil
func one(n *Node) []*Node {
	if n == nil {
		return nil
	}
	return []*Node{n}
}

// Operator node k of the tokens from first to last
func opNode(k Kind, first, last *Token) []*Node {
	return []*Node{{Kind: k, Start: first.Start, End: last.End}}
}

// Identifier of a NAME token, NFKC-normalized when it is not ASCII
func (p *parser) ident(t *Token) string {
	return identifier(t.Text)
}

// Name of the NAME token t in context c
func (p *parser) nameExpr(t *Token, c Kind) *Node {
	n := &Node{Kind: NameExpr, Start: t.Start, End: t.End, Ident: p.ident(t)}
	n.Fields = [][]*Node{ctxOf(c, n)}
	return n
}

// elem (sep elem)*, nil when the first elem fails; a sep no elem follows is left unread (CPython's gather)
func (p *parser) gather(sep string, elem func() *Node) []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	first := elem()
	if first == nil {
		return nil
	}
	out := []*Node{first}
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	for {
		mark := p.pos
		if p.op(sep) == nil {
			break
		}
		n := elem()
		if n == nil {
			p.pos = mark
			break
		}
		out = append(out, n)
	}
	return out
}

// elem*, the nodes read until elem fails (CPython's loop)
func (p *parser) many(elem func() *Node) []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	var out []*Node
	for {
		n := elem()
		if n == nil {
			return out
		}
		out = append(out, n)
	}
}

// file: [statements] ENDMARKER
func (p *parser) file() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	body := p.statements()
	if p.kind(EndMarker) == nil {
		return nil
	}
	return &Node{Kind: Module, Start: 0, End: len(p.src), Fields: [][]*Node{body, nil}}
}

// statements: statement+
func (p *parser) statements() []*Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	var out []*Node
	for {
		s := p.statement()
		if s == nil {
			return out
		}
		out = append(out, s...)
	}
}

// statement: compound_stmt | simple_stmts
func (p *parser) statement() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	if s := p.compoundStmt(); s != nil {
		return []*Node{s}
	}
	return p.simpleStmts()
}

// simple_stmts: simple_stmt !';' NEWLINE | ';'.simple_stmt+ [';'] NEWLINE
func (p *parser) simpleStmts() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if s := p.simpleStmt(); s != nil && !p.is(";") && p.kind(Newline) != nil {
		return []*Node{s}
	}
	p.pos = start
	out := p.gather(";", p.simpleStmt)
	if out == nil {
		p.pos = start
		return nil
	}
	p.op(";")
	if p.kind(Newline) == nil {
		p.pos = start
		return nil
	}
	return out
}

// simple_stmt (memo): assignment | type_alias | star_expressions | the statements a keyword starts
func (p *parser) simpleStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleSimpleStmt, func() *Node {
		start := p.pos
		if a := p.assignment(); a != nil {
			return a
		}
		if p.is("type") {
			if t := p.typeAlias(); t != nil {
				return t
			}
		}
		if e := p.starExpressions(); e != nil {
			return p.make(Expr, start, one(e))
		}
		t := p.tok()
		if t.Kind != Name {
			return nil
		}
		switch t.Text {
		case "return":
			return p.returnStmt()
		case "import", "from":
			return p.importStmt()
		case "raise":
			return p.raiseStmt()
		case "pass":
			p.pos++
			return p.make(Pass, start)
		case "break":
			p.pos++
			return p.make(Break, start)
		case "continue":
			p.pos++
			return p.make(Continue, start)
		case "del":
			return p.delStmt()
		case "yield":
			if y := p.yieldExpr(); y != nil {
				return p.make(Expr, start, one(y))
			}
		case "assert":
			return p.assertStmt()
		case "global", "nonlocal":
			return p.globalStmt()
		}
		return nil
	})
}

// compound_stmt: function_def | if_stmt | class_def | with_stmt | for_stmt | try_stmt | while_stmt | match_stmt
func (p *parser) compoundStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	if p.is("def") || p.is("@") || p.is("async") {
		if f := p.functionDef(); f != nil {
			return f
		}
	}
	if p.is("if") {
		if s := p.ifStmt("if"); s != nil {
			return s
		}
	}
	if p.is("class") || p.is("@") {
		if c := p.classDef(); c != nil {
			return c
		}
	}
	if p.is("with") || p.is("async") {
		if w := p.withStmt(); w != nil {
			return w
		}
	}
	if p.is("for") || p.is("async") {
		if f := p.forStmt(); f != nil {
			return f
		}
	}
	if p.is("try") {
		if t := p.tryStmt(); t != nil {
			return t
		}
	}
	if p.is("while") {
		if w := p.whileStmt(); w != nil {
			return w
		}
	}
	return p.matchStmt()
}

// assignment: the annotated, plain and augmented assignments, then invalid_assignment
func (p *parser) assignment() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	// NAME ':' expression ['=' annotated_rhs]
	if a := p.name(); a != nil && p.op(":") != nil {
		if b := p.expression(); b != nil {
			value := p.assignedValue()
			n := p.make(AnnAssign, start, one(p.nameExpr(a, Store)), one(b), one(value))
			n.Int = 1
			return n
		}
	}
	p.pos = start
	// ('(' single_target ')' | single_subscript_attribute_target) ':' expression ['=' annotated_rhs]
	var target *Node
	if p.enter(1) {
		if p.op("(") != nil {
			if t := p.singleTarget(); t != nil && p.op(")") != nil {
				target = t
			}
		}
		if target == nil {
			p.pos = start
			target = p.singleSubscriptAttributeTarget()
		}
		p.leave(1)
	}
	if target != nil && p.op(":") != nil {
		if b := p.expression(); b != nil {
			value := p.assignedValue()
			return p.make(AnnAssign, start, one(target), one(b), one(value))
		}
	}
	p.pos = start
	// (star_targets '=')+ annotated_rhs !'=' [TYPE_COMMENT]
	var targets []*Node
	if p.enter(1) {
		for {
			mark := p.pos
			t := p.starTargets()
			if t == nil || p.op("=") == nil {
				p.pos = mark
				break
			}
			targets = append(targets, t)
		}
		p.leave(1)
	}
	if len(targets) > 0 {
		if v := p.annotatedRHS(); v != nil && !p.is("=") {
			return p.make(Assign, start, targets, one(v))
		}
	}
	p.pos = start
	// single_target augassign ~ annotated_rhs
	if t := p.singleTarget(); t != nil {
		if op := p.augassign(); op != nil {
			v := p.annotatedRHS()
			if v == nil {
				p.pos = start
				return nil
			}
			return p.make(AugAssign, start, one(t), op, one(v))
		}
	}
	p.pos = start
	if p.invalid {
		p.invalidAssignment()
		p.pos = start
	}
	return nil
}

// ['=' annotated_rhs]: the value of an annotated assignment, nil when it has none
func (p *parser) assignedValue() *Node {
	mark := p.pos
	if p.op("=") == nil {
		return nil
	}
	v := p.annotatedRHS()
	if v == nil {
		p.pos = mark
	}
	return v
}

// annotated_rhs: yield_expr | star_expressions
func (p *parser) annotatedRHS() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	if y := p.yieldExpr(); y != nil {
		return y
	}
	return p.starExpressions()
}

// Operators of the augmented assignments
var augOps = map[string]Kind{"+=": Add, "-=": Sub, "*=": Mult, "@=": MatMult, "/=": Div, "%=": Mod, "&=": BitAnd, "|=": BitOr,
	"^=": BitXor, "<<=": LShift, ">>=": RShift, "**=": Pow, "//=": FloorDiv}

// augassign: '+=' | '-=' | ... | '//=', as the op field of AugAssign
func (p *parser) augassign() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	t := p.tok()
	if k, ok := augOps[t.Text]; ok && t.Kind == Op {
		p.pos++
		return opNode(k, t, t)
	}
	return nil
}

// return_stmt: 'return' [star_expressions]
func (p *parser) returnStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("return") == nil {
		return nil
	}
	return p.make(Return, start, one(p.starExpressions()))
}

// raise_stmt: 'raise' expression ['from' expression] | 'raise'
func (p *parser) raiseStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("raise") == nil {
		return nil
	}
	exc := p.expression()
	var cause *Node
	if exc != nil {
		mark := p.pos
		if p.word("from") != nil {
			if cause = p.expression(); cause == nil {
				p.pos = mark
			}
		}
	}
	return p.make(Raise, start, one(exc), one(cause))
}

// global_stmt: 'global' ','.NAME+ and nonlocal_stmt: 'nonlocal' ','.NAME+
func (p *parser) globalStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	kind := Global
	if p.word("nonlocal") != nil {
		kind = Nonlocal
	} else if p.word("global") == nil {
		return nil
	}
	var names []string
	for {
		t := p.name()
		if t == nil {
			break
		}
		names = append(names, p.ident(t))
		mark := p.pos
		if p.op(",") == nil {
			break
		}
		if !p.atName() {
			p.pos = mark
			break
		}
	}
	if names == nil {
		p.pos = start
		return nil
	}
	n := p.make(kind, start)
	n.Names = names
	return n
}

// Whether the next token is a NAME
func (p *parser) atName() bool {
	t := p.tok()
	return t.Kind == Name && !keyword(t.Text) && !p.forbidden(t)
}

// del_stmt: 'del' del_targets &(';' | NEWLINE) | invalid_del_stmt
func (p *parser) delStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("del") != nil {
		if t := p.delTargets(); t != nil && (p.is(";") || p.tok().Kind == Newline) {
			return p.make(Delete, start, t)
		}
	}
	p.pos = start
	if p.invalid {
		// invalid_del_stmt: 'del' star_expressions
		if p.word("del") != nil {
			if a := p.starExpressions(); a != nil {
				p.invalidTarget(delTargets, a)
			}
		}
		p.pos = start
	}
	return nil
}

// assert_stmt: 'assert' expression [',' expression]
func (p *parser) assertStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("assert") == nil {
		return nil
	}
	test := p.expression()
	if test == nil {
		p.pos = start
		return nil
	}
	var msg *Node
	mark := p.pos
	if p.op(",") != nil {
		if msg = p.expression(); msg == nil {
			p.pos = mark
		}
	}
	return p.make(Assert, start, one(test), one(msg))
}

// import_stmt: invalid_import | import_name | import_from
func (p *parser) importStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidImport()
		p.pos = start
	}
	// import_name: 'import' dotted_as_names
	if p.word("import") != nil {
		if names := p.gather(",", p.dottedAsName); names != nil {
			return p.make(Import, start, names)
		}
		p.pos = start
		return nil
	}
	return p.importFrom()
}

// import_from: 'from' ('.' | '...')* dotted_name 'import' import_from_targets | 'from' ('.' | '...')+ 'import' import_from_targets
func (p *parser) importFrom() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("from") == nil {
		return nil
	}
	level := 0
	for {
		if p.op(".") != nil {
			level++
		} else if p.op("...") != nil {
			level += 3
		} else {
			break
		}
	}
	dots := p.pos
	module, ok := p.dottedName()
	if !ok {
		p.pos = dots
	}
	if (ok || level > 0) && p.word("import") != nil {
		if names := p.importFromTargets(); names != nil {
			if ok && level == 0 && module == "__future__" {
				for _, a := range names {
					if a.Ident == "barry_as_FLUFL" {
						p.flufl = true
					}
				}
			}
			n := p.make(ImportFrom, start, names)
			n.Ident, n.Int = module, level
			return n
		}
	}
	p.pos = start
	return nil
}

// import_from_targets: '(' import_from_as_names [','] ')' | import_from_as_names !',' | '*' | invalid_import_from_targets
func (p *parser) importFromTargets() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op("(") != nil {
		if names := p.gather(",", p.importFromAsName); names != nil {
			p.op(",")
			if p.op(")") != nil {
				return names
			}
		}
	}
	p.pos = start
	if names := p.gather(",", p.importFromAsName); names != nil && !p.is(",") {
		return names
	}
	p.pos = start
	if t := p.op("*"); t != nil {
		return []*Node{{Kind: Alias, Start: t.Start, End: t.End, Ident: "*"}}
	}
	if p.invalid {
		// invalid_import_from_targets: import_from_as_names ',' NEWLINE | NEWLINE
		if p.gather(",", p.importFromAsName) != nil && p.op(",") != nil && p.kind(Newline) != nil {
			p.raiseLast(classSyntax, "trailing comma not allowed without surrounding parentheses")
		}
		p.pos = start
		if t := p.kind(Newline); t != nil {
			p.raise(p.toCursor(p.tokSpan(t)), "Expected one or more names after 'import'")
		}
		p.pos = start
	}
	return nil
}

// import_from_as_name: invalid_import_from_as_name | NAME ['as' NAME]
func (p *parser) importFromAsName() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		if p.name() != nil {
			p.invalidImportTarget()
		}
		p.pos = start
	}
	t := p.name()
	if t == nil {
		return nil
	}
	as := p.asName()
	n := p.make(Alias, start)
	n.Ident = p.ident(t)
	if as != nil {
		n.Str = p.ident(as)
	}
	return n
}

// dotted_as_name: invalid_dotted_as_name | dotted_name ['as' NAME]
func (p *parser) dottedAsName() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		if _, ok := p.dottedName(); ok {
			p.invalidImportTarget()
		}
		p.pos = start
	}
	name, ok := p.dottedName()
	if !ok {
		return nil
	}
	as := p.asName()
	n := p.make(Alias, start)
	n.Ident = name
	if as != nil {
		n.Str = p.ident(as)
	}
	return n
}

// ['as' NAME]: the NAME token, nil when there is none
func (p *parser) asName() *Token {
	mark := p.pos
	if p.word("as") != nil {
		if t := p.name(); t != nil {
			return t
		}
	}
	p.pos = mark
	return nil
}

// The rest of invalid_dotted_as_name and invalid_import_from_as_name after the name: 'as' !(NAME (',' | ')' | ';' | NEWLINE))
// expression
func (p *parser) invalidImportTarget() {
	if p.word("as") == nil {
		return
	}
	mark := p.pos
	if p.name() != nil && (p.is(",") || p.is(")") || p.is(";") || p.tok().Kind == Newline) {
		return
	}
	p.pos = mark
	if a := p.expression(); a != nil {
		p.raise(p.nodeSpan(a), "cannot use %s as import target", p.exprName(a))
	}
}

// dotted_name: dotted_name '.' NAME | NAME, the names joined with dots
func (p *parser) dottedName() (string, bool) {
	if !p.enter(2) {
		return "", false
	}
	defer p.leave(2)
	t := p.name()
	if t == nil {
		return "", false
	}
	name := p.ident(t)
	for {
		mark := p.pos
		if p.op(".") == nil {
			break
		}
		next := p.name()
		if next == nil {
			p.pos = mark
			break
		}
		name += "." + p.ident(next)
	}
	return name, true
}

// block (memo): NEWLINE INDENT statements DEDENT | simple_stmts | invalid_block
func (p *parser) block() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if v, ok := p.memo[memoKey{start, ruleBlock}]; ok {
		p.pos = v.end
		return v.nodes
	}
	var out []*Node
	if p.kind(Newline) != nil && p.kind(Indent) != nil {
		if s := p.statements(); s != nil && p.kind(Dedent) != nil {
			out = s
		}
	}
	if out == nil {
		p.pos = start
		out = p.simpleStmts()
	}
	if out == nil {
		p.pos = start
		if p.invalid {
			// invalid_block: NEWLINE !INDENT
			if p.kind(Newline) != nil && p.tok().Kind != Indent {
				p.raiseLast(classIndentation, "expected an indented block")
			}
			p.pos = start
		}
	}
	p.memo[memoKey{start, ruleBlock}] = memoVal{end: p.pos, nodes: out, ok: out != nil}
	return out
}

// decorators: ('@' named_expression NEWLINE)+
func (p *parser) decorators() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.many(func() *Node {
		mark := p.pos
		if p.op("@") != nil {
			if f := p.namedExpression(); f != nil && p.kind(Newline) != nil {
				return f
			}
		}
		p.pos = mark
		return nil
	})
}

// function_def: decorators function_def_raw | function_def_raw
func (p *parser) functionDef() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if d := p.decorators(); d != nil {
		if f := p.functionDefRaw(); f != nil {
			f.Fields[2] = d
			return f
		}
		p.pos = start
	}
	return p.functionDefRaw()
}

// function_def_raw: invalid_def_raw | ['async'] 'def' NAME [type_params] '(' [params] ')' ['->' expression] ':' block; the forced
// '(' and ':' are invalid_def_raw's alone, so the first pass raises neither
func (p *parser) functionDefRaw() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidDefRaw()
		p.pos = start
	}
	kind := FunctionDef
	if p.word("async") != nil {
		kind = AsyncFunctionDef
	}
	if p.word("def") == nil {
		p.pos = start
		return nil
	}
	n := p.name()
	if n == nil {
		p.pos = start
		return nil
	}
	tp := p.typeParams()
	if p.op("(") == nil {
		p.pos = start
		return nil
	}
	params := p.params(false)
	if params == nil {
		params = p.emptyArguments()
	}
	if p.op(")") == nil {
		p.pos = start
		return nil
	}
	returns := p.returnAnnotation()
	if p.op(":") == nil {
		p.pos = start
		return nil
	}
	body := p.block()
	if body == nil {
		p.pos = start
		return nil
	}
	f := p.make(kind, start, one(params), body, nil, one(returns), tp)
	f.Ident = p.ident(n)
	return f
}

// ['->' expression]: the return annotation, nil when there is none
func (p *parser) returnAnnotation() *Node {
	mark := p.pos
	if p.op("->") != nil {
		if r := p.expression(); r != nil {
			return r
		}
	}
	p.pos = mark
	return nil
}

// class_def: decorators class_def_raw | class_def_raw
func (p *parser) classDef() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if d := p.decorators(); d != nil {
		if c := p.classDefRaw(); c != nil {
			c.Fields[3] = d
			return c
		}
		p.pos = start
	}
	return p.classDefRaw()
}

// class_def_raw: invalid_class_def_raw | 'class' NAME [type_params] ['(' [arguments] ')'] ':' block
func (p *parser) classDefRaw() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidClassDefRaw()
		p.pos = start
	}
	if p.word("class") == nil {
		return nil
	}
	n := p.name()
	if n == nil {
		p.pos = start
		return nil
	}
	tp := p.typeParams()
	bases := p.classBases()
	if p.op(":") == nil {
		p.pos = start
		return nil
	}
	body := p.block()
	if body == nil {
		p.pos = start
		return nil
	}
	c := p.make(ClassDef, start, bases.args, bases.keywords, body, nil, tp)
	c.Ident = p.ident(n)
	return c
}

// ['(' [arguments] ')']: the bases and keywords of a class, none when it has no parentheses
func (p *parser) classBases() callArgs {
	mark := p.pos
	if p.op("(") == nil {
		return callArgs{}
	}
	a, _ := p.arguments()
	if p.op(")") == nil {
		p.pos = mark
		return callArgs{}
	}
	return a
}

// if_stmt: invalid_if_stmt | 'if' named_expression ':' block elif_stmt | 'if' named_expression ':' block [else_block]; elif_stmt the
// same with 'elif'
func (p *parser) ifStmt(word string) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidCondition(word)
		p.pos = start
	}
	if p.word(word) == nil {
		return nil
	}
	test := p.namedExpression()
	if test == nil || p.op(":") == nil {
		p.pos = start
		return nil
	}
	body := p.block()
	if body == nil {
		p.pos = start
		return nil
	}
	mark := p.pos
	if p.is("elif") {
		if elif := p.ifStmt("elif"); elif != nil {
			return p.make(If, start, one(test), body, one(elif))
		}
		p.pos = mark
	}
	return p.make(If, start, one(test), body, p.elseBlock())
}

// else_block: invalid_else_stmt | 'else' &&':' block
func (p *parser) elseBlock() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		// invalid_else_stmt: 'else' ':' NEWLINE !INDENT | 'else' ':' block 'elif'
		if a := p.word("else"); a != nil && p.op(":") != nil {
			mark := p.pos
			if p.kind(Newline) != nil && p.tok().Kind != Indent {
				p.raiseLast(classIndentation, "expected an indented block after 'else' statement on line %d", a.Row)
			}
			p.pos = mark
			if p.block() != nil && p.is("elif") {
				p.raiseLast(classSyntax, "'elif' block follows an 'else' block")
			}
		}
		p.pos = start
	}
	if p.word("else") == nil || !p.forced(":") {
		p.pos = start
		return nil
	}
	b := p.block()
	if b == nil {
		p.pos = start
	}
	return b
}

// while_stmt: invalid_while_stmt | 'while' named_expression ':' block [else_block]
func (p *parser) whileStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidCondition("while")
		p.pos = start
	}
	if p.word("while") == nil {
		return nil
	}
	test := p.namedExpression()
	if test == nil || p.op(":") == nil {
		p.pos = start
		return nil
	}
	body := p.block()
	if body == nil {
		p.pos = start
		return nil
	}
	return p.make(While, start, one(test), body, p.elseBlock())
}

// invalid_if_stmt, invalid_elif_stmt and invalid_while_stmt: word named_expression NEWLINE | word named_expression ':' NEWLINE !INDENT.
// The line in the message of if and elif is the line of the condition, as their grammar rule binds a to it
func (p *parser) invalidCondition(word string) {
	start := p.pos
	a := p.word(word)
	if a == nil {
		return
	}
	test := p.namedExpression()
	if test == nil {
		return
	}
	if p.kind(Newline) != nil {
		p.raiseLast(classSyntax, "expected ':'")
		return
	}
	line := a.Row
	if word != "while" {
		line = lineOf(p.src, test.Start)
	}
	if p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
		p.raiseLast(classIndentation, "expected an indented block after '%s' statement on line %d", word, line)
	}
	p.pos = start
}

// for_stmt: invalid_for_stmt | ['async'] 'for' star_targets 'in' ~ star_expressions ':' block [else_block] | invalid_for_target
func (p *parser) forStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidForStmt()
		p.pos = start
	}
	kind := For
	if p.word("async") != nil {
		kind = AsyncFor
	}
	if p.word("for") != nil {
		if t := p.starTargets(); t != nil && p.word("in") != nil {
			iter := p.starExpressions()
			if iter == nil || p.op(":") == nil {
				p.pos = start
				return nil
			}
			body := p.block()
			if body == nil {
				p.pos = start
				return nil
			}
			return p.make(kind, start, one(t), one(iter), body, p.elseBlock())
		}
	}
	p.pos = start
	if p.invalid {
		p.invalidForTarget()
		p.pos = start
	}
	return nil
}

// invalid_for_stmt: ['async'] 'for' star_targets 'in' star_expressions NEWLINE | the same with ':' NEWLINE !INDENT
func (p *parser) invalidForStmt() {
	p.word("async")
	a := p.word("for")
	if a == nil || p.starTargets() == nil || p.word("in") == nil || p.starExpressions() == nil {
		return
	}
	if p.kind(Newline) != nil {
		p.raiseLast(classSyntax, "expected ':'")
		return
	}
	if p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
		p.raiseLast(classIndentation, "expected an indented block after 'for' statement on line %d", a.Row)
	}
}

// invalid_for_target: 'async'? 'for' star_expressions
func (p *parser) invalidForTarget() {
	p.word("async")
	if p.word("for") == nil {
		return
	}
	if a := p.starExpressions(); a != nil {
		p.invalidTarget(forTargets, a)
	}
}

// with_stmt: invalid_with_stmt_indent | ['async'] 'with' '(' ','.with_item+ ','? ')' ':' block | ['async'] 'with' ','.with_item+ ':'
// block | invalid_with_stmt
func (p *parser) withStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidWithStmt(true)
		p.pos = start
	}
	kind := With
	if p.word("async") != nil {
		kind = AsyncWith
	}
	if p.word("with") == nil {
		p.pos = start
		return nil
	}
	after := p.pos
	if p.op("(") != nil {
		if items := p.gather(",", p.withItem); items != nil {
			p.op(",")
			if p.op(")") != nil && p.op(":") != nil {
				if body := p.block(); body != nil {
					return p.make(kind, start, items, body)
				}
			}
		}
	}
	p.pos = after
	if items := p.gather(",", p.withItem); items != nil && p.op(":") != nil {
		if body := p.block(); body != nil {
			return p.make(kind, start, items, body)
		}
	}
	p.pos = start
	if p.invalid {
		p.invalidWithStmt(false)
		p.pos = start
	}
	return nil
}

// invalid_with_stmt_indent (indent) and invalid_with_stmt: ['async'] 'with' ','.(expression ['as' star_target])+ and the parenthesized
// form ','.(expressions ['as' star_target])+, followed by NEWLINE ("expected ':'") or by ':' NEWLINE !INDENT
func (p *parser) invalidWithStmt(indent bool) {
	start := p.pos
	p.word("async")
	a := p.word("with")
	if a == nil {
		return
	}
	after := p.pos
	item := func(head func() *Node) func() *Node {
		return func() *Node {
			e := head()
			if e == nil {
				return nil
			}
			mark := p.pos
			if p.word("as") == nil || p.starTarget() == nil {
				p.pos = mark
			}
			return e
		}
	}
	for _, parens := range []bool{false, true} {
		p.pos = after
		if parens {
			if p.op("(") == nil || p.gather(",", item(p.expressions)) == nil {
				continue
			}
			p.op(",")
			if p.op(")") == nil {
				continue
			}
		} else if p.gather(",", item(p.expression)) == nil {
			continue
		}
		if !indent {
			if p.kind(Newline) != nil {
				p.raiseLast(classSyntax, "expected ':'")
				return
			}
			continue
		}
		if p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
			p.raiseLast(classIndentation, "expected an indented block after 'with' statement on line %d", a.Row)
			return
		}
	}
	p.pos = start
}

// with_item: expression 'as' star_target &(',' | ')' | ':') | invalid_with_item | expression
func (p *parser) withItem() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if e := p.expression(); e != nil && p.word("as") != nil {
		if t := p.starTarget(); t != nil && (p.is(",") || p.is(")") || p.is(":")) {
			return p.make(WithItem, start, one(e), one(t))
		}
	}
	p.pos = start
	if p.invalid {
		// invalid_with_item: expression 'as' expression &(',' | ')' | ':')
		if p.expression() != nil && p.word("as") != nil {
			if a := p.expression(); a != nil && (p.is(",") || p.is(")") || p.is(":")) {
				p.invalidTarget(starTargets, a)
			}
		}
		p.pos = start
	}
	if e := p.expression(); e != nil {
		return p.make(WithItem, start, one(e), nil)
	}
	return nil
}

// try_stmt: invalid_try_stmt | 'try' &&':' block finally_block | 'try' &&':' block except_block+ [else_block] [finally_block] |
// 'try' &&':' block except_star_block+ [else_block] [finally_block]
func (p *parser) tryStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidTryStmt()
		p.pos = start
	}
	if p.word("try") == nil || !p.forced(":") {
		p.pos = start
		return nil
	}
	body := p.block()
	if body == nil {
		p.pos = start
		return nil
	}
	after := p.pos
	if f := p.finallyBlock(); f != nil {
		return p.make(Try, start, body, nil, nil, f)
	}
	p.pos = after
	for _, star := range []bool{false, true} {
		p.pos = after
		handlers := p.many(func() *Node { return p.exceptBlock(star) })
		if len(handlers) == 0 {
			continue
		}
		orelse := p.elseBlock()
		final := p.finallyBlock()
		kind := Try
		if star {
			kind = TryStar
		}
		return p.make(kind, start, body, handlers, orelse, final)
	}
	p.pos = start
	return nil
}

// invalid_try_stmt
func (p *parser) invalidTryStmt() {
	start := p.pos
	a := p.word("try")
	if a == nil || p.op(":") == nil {
		return
	}
	afterColon := p.pos
	if p.kind(Newline) != nil && p.tok().Kind != Indent {
		p.raiseLast(classIndentation, "expected an indented block after 'try' statement on line %d", a.Row)
		return
	}
	p.pos = afterColon
	if p.block() != nil && !p.is("except") && !p.is("finally") {
		p.raiseLast(classSyntax, "expected 'except' or 'finally' block")
		return
	}
	for _, star := range []bool{false, true} {
		p.pos = afterColon
		p.many(func() *Node {
			if b := p.block(); b != nil {
				return b[0]
			}
			return nil
		})
		if len(p.many(func() *Node { return p.exceptBlock(star) })) == 0 {
			continue
		}
		e := p.word("except")
		if e == nil {
			continue
		}
		if !star {
			// except_block+ 'except' '*' expression ['as' NAME] ':'
			if star := p.op("*"); star != nil && p.expression() != nil {
				p.asName()
				if p.op(":") != nil {
					p.raise(to(p.tokSpan(e), p.tokSpan(star)), "cannot have both 'except' and 'except*' on the same 'try'")
					return
				}
			}
			continue
		}
		// except_star_block+ 'except' [expression ['as' NAME]] ':'
		mark := p.pos
		if p.expression() != nil {
			p.asName()
		} else {
			p.pos = mark
		}
		if p.op(":") != nil {
			p.raise(p.tokSpan(e), "cannot have both 'except' and 'except*' on the same 'try'")
			return
		}
	}
	p.pos = start
}

// except_block and except_star_block (star): invalid indent | 'except' ['*'] expression ':' block | 'except' ['*'] expression 'as'
// NAME ':' block | 'except' ['*'] expressions ':' block | 'except' ':' block (except_block only) | invalid_except_stmt
func (p *parser) exceptBlock(star bool) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidExceptIndent(star)
		p.pos = start
	}
	if p.word("except") != nil && (!star || p.op("*") != nil) {
		after := p.pos
		if e := p.expression(); e != nil {
			mark := p.pos
			if p.op(":") != nil {
				if b := p.block(); b != nil {
					return p.make(ExceptHandler, start, one(e), b)
				}
			}
			p.pos = mark
			if p.word("as") != nil {
				if t := p.name(); t != nil && p.op(":") != nil {
					if b := p.block(); b != nil {
						h := p.make(ExceptHandler, start, one(e), b)
						h.Ident = p.ident(t)
						return h
					}
				}
			}
		}
		p.pos = after
		if e := p.expressions(); e != nil && p.op(":") != nil {
			if b := p.block(); b != nil {
				return p.make(ExceptHandler, start, one(e), b)
			}
		}
		p.pos = after
		if !star && p.op(":") != nil {
			if b := p.block(); b != nil {
				return p.make(ExceptHandler, start, nil, b)
			}
		}
	}
	p.pos = start
	if p.invalid {
		p.invalidExceptStmt(star)
		p.pos = start
	}
	return nil
}

// invalid_except_stmt_indent and invalid_except_star_stmt_indent
func (p *parser) invalidExceptIndent(star bool) {
	a := p.word("except")
	if a == nil {
		return
	}
	label := "except"
	if star {
		if p.op("*") == nil {
			return
		}
		label = "except*"
	}
	after := p.pos
	if p.expression() != nil {
		p.asName()
	} else if p.pos = after; star {
		return
	}
	if p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
		p.raiseLast(classIndentation, "expected an indented block after '%s' statement on line %d", label, a.Row)
	}
}

// invalid_except_stmt and invalid_except_star_stmt
func (p *parser) invalidExceptStmt(star bool) {
	start := p.pos
	label := "except"
	head := func() bool {
		p.pos = start
		if p.word("except") == nil {
			return false
		}
		return !star || p.op("*") != nil
	}
	if star {
		label = "except*"
	}
	// 'except' ['*'] expression ',' expressions 'as' NAME ':'
	if head() {
		if a := p.expression(); a != nil && p.op(",") != nil && p.expressions() != nil && p.word("as") != nil && p.name() != nil &&
			p.op(":") != nil {
			p.raise(p.toCursor(p.nodeSpan(a)), "multiple exception types must be parenthesized when using 'as'")
			return
		}
	}
	// 'except' ['*'] expression ['as' NAME] NEWLINE
	if head() && p.expression() != nil {
		p.asName()
		if p.kind(Newline) != nil {
			p.raiseLast(classSyntax, "expected ':'")
			return
		}
	}
	if head() {
		if star {
			// 'except' '*' (NEWLINE | ':')
			if p.kind(Newline) != nil || p.op(":") != nil {
				p.raiseLast(classSyntax, "expected one or more exception types")
				return
			}
		} else if p.kind(Newline) != nil {
			p.raiseLast(classSyntax, "expected ':'")
			return
		}
	}
	// 'except' ['*'] expression 'as' expression ':' block
	if head() && p.expression() != nil && p.word("as") != nil {
		if a := p.expression(); a != nil && p.op(":") != nil && p.block() != nil {
			p.raise(p.nodeSpan(a), "cannot use %s statement with %s", label, p.exprName(a))
			return
		}
	}
	p.pos = start
}

// finally_block: invalid_finally_stmt | 'finally' &&':' block
func (p *parser) finallyBlock() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		if a := p.word("finally"); a != nil && p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
			p.raiseLast(classIndentation, "expected an indented block after 'finally' statement on line %d", a.Row)
		}
		p.pos = start
	}
	if p.word("finally") == nil || !p.forced(":") {
		p.pos = start
		return nil
	}
	b := p.block()
	if b == nil {
		p.pos = start
	}
	return b
}

// match_stmt: "match" subject_expr ':' NEWLINE INDENT case_block+ DEDENT | invalid_match_stmt
func (p *parser) matchStmt() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("match") != nil {
		if subject := p.subjectExpr(); subject != nil && p.op(":") != nil && p.kind(Newline) != nil && p.kind(Indent) != nil {
			if cases := p.many(p.caseBlock); len(cases) > 0 && p.kind(Dedent) != nil {
				return p.make(Match, start, one(subject), cases)
			}
		}
	}
	p.pos = start
	if p.invalid {
		// invalid_match_stmt: "match" subject_expr NEWLINE | "match" subject_expr ':' NEWLINE !INDENT
		if a := p.word("match"); a != nil && p.subjectExpr() != nil {
			if p.kind(Newline) != nil {
				p.raiseLast(classSyntax, "expected ':'")
			} else if p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
				p.raiseLast(classIndentation, "expected an indented block after 'match' statement on line %d", a.Row)
			}
		}
		p.pos = start
	}
	return nil
}

// subject_expr: star_named_expression ',' star_named_expressions? | named_expression
func (p *parser) subjectExpr() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if v := p.starNamedExpression(); v != nil && p.op(",") != nil {
		elts := append([]*Node{v}, p.starNamedExpressions()...)
		return p.withCtx(Tuple, start, Load, elts)
	}
	p.pos = start
	return p.namedExpression()
}

// case_block: invalid_case_block | "case" patterns guard? ':' block
func (p *parser) caseBlock() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		// invalid_case_block: "case" patterns guard? NEWLINE | "case" patterns guard? ':' NEWLINE !INDENT
		if a := p.word("case"); a != nil && p.patterns() != nil {
			p.guard()
			if p.kind(Newline) != nil {
				p.raiseLast(classSyntax, "expected ':'")
			} else if p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
				p.raiseLast(classIndentation, "expected an indented block after 'case' statement on line %d", a.Row)
			}
		}
		p.pos = start
	}
	if p.word("case") == nil {
		return nil
	}
	pattern := p.patterns()
	if pattern == nil {
		p.pos = start
		return nil
	}
	guard := p.guard()
	if p.op(":") == nil {
		p.pos = start
		return nil
	}
	body := p.block()
	if body == nil {
		p.pos = start
		return nil
	}
	return p.make(MatchCase, start, one(pattern), one(guard), body)
}

// guard: 'if' named_expression, nil when there is none
func (p *parser) guard() *Node {
	mark := p.pos
	if p.word("if") != nil {
		if g := p.namedExpression(); g != nil {
			return g
		}
	}
	p.pos = mark
	return nil
}

// patterns: open_sequence_pattern | pattern
func (p *parser) patterns() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if ps := p.openSequencePattern(); ps != nil {
		return p.make(MatchSequence, start, ps)
	}
	p.pos = start
	return p.pattern()
}

// pattern: as_pattern | or_pattern
func (p *parser) pattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if a := p.asPattern(); a != nil {
		return a
	}
	p.pos = start
	return p.orPattern()
}

// as_pattern: or_pattern 'as' pattern_capture_target | invalid_as_pattern
func (p *parser) asPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if pattern := p.orPattern(); pattern != nil && p.word("as") != nil {
		if t := p.patternCaptureTarget(); t != nil {
			n := p.make(MatchAs, start, one(pattern))
			n.Ident = p.ident(t)
			return n
		}
	}
	p.pos = start
	if p.invalid {
		// invalid_as_pattern: or_pattern 'as' "_" | or_pattern 'as' expression
		if p.orPattern() != nil && p.word("as") != nil {
			if a := p.word("_"); a != nil {
				p.raise(p.tokSpan(a), "cannot use '_' as a target")
			} else if a := p.expression(); a != nil {
				p.raise(p.nodeSpan(a), "cannot use %s as pattern target", p.exprName(a))
			}
		}
		p.pos = start
	}
	return nil
}

// or_pattern: '|'.closed_pattern+, the one pattern alone or a MatchOr of them
func (p *parser) orPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	ps := p.gather("|", p.closedPattern)
	switch len(ps) {
	case 0:
		return nil
	case 1:
		return ps[0]
	}
	return p.make(MatchOr, start, ps)
}

// closed_pattern (memo): literal_pattern | capture_pattern | wildcard_pattern | value_pattern | group_pattern | sequence_pattern |
// mapping_pattern | class_pattern
func (p *parser) closedPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleClosedPattern, func() *Node {
		for _, alt := range []func() *Node{p.literalPattern, p.capturePattern, p.wildcardPattern, p.valuePattern, p.groupPattern,
			p.sequencePattern, p.mappingPattern, p.classPattern} {
			start := p.pos
			if n := alt(); n != nil {
				return n
			}
			p.pos = start
		}
		return nil
	})
}

// literal_pattern: signed_number !('+' | '-') | complex_number | strings | 'None' | 'True' | 'False', as MatchValue or MatchSingleton
func (p *parser) literalPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if t := p.tok(); t.Kind == Name && (t.Text == "None" || t.Text == "True" || t.Text == "False") {
		p.pos++
		return p.make(MatchSingleton, start)
	}
	if v := p.literalExpr(); v != nil {
		return p.make(MatchValue, start, one(v))
	}
	return nil
}

// literal_expr: signed_number !('+' | '-') | complex_number | strings | 'None' | 'True' | 'False'
func (p *parser) literalExpr() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if n := p.signedNumber(); n != nil && !p.is("+") && !p.is("-") {
		return n
	}
	p.pos = start
	if c := p.complexNumber(); c != nil {
		return c
	}
	p.pos = start
	switch t := p.tok(); t.Kind {
	case String, FStringStart, TStringStart:
		return p.strings()
	case Name:
		if t.Text == "None" || t.Text == "True" || t.Text == "False" {
			p.pos++
			return p.make(Constant, start)
		}
	}
	return nil
}

// complex_number: signed_real_number ('+' | '-') imaginary_number
func (p *parser) complexNumber() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	// signed_real_number: real_number | '-' real_number, real_number: NUMBER that must not be imaginary
	realPart := p.signedNumber()
	if realPart == nil {
		return nil
	}
	number := realPart
	if realPart.Kind == UnaryOp {
		number = realPart.Fields[1][0]
	}
	if p.imaginary(number) {
		p.raise(p.nodeSpan(number), "real number required in complex literal")
		return nil
	}
	t := p.tok()
	var kind Kind
	switch {
	case t.Kind == Op && t.Text == "+":
		kind = Add
	case t.Kind == Op && t.Text == "-":
		kind = Sub
	default:
		p.pos = start
		return nil
	}
	p.pos++
	// imaginary_number: NUMBER that must be imaginary
	n := p.kind(Number)
	if n == nil {
		p.pos = start
		return nil
	}
	imag := p.number(n)
	if imag == nil {
		return nil
	}
	if !p.imaginary(imag) {
		p.raise(p.nodeSpan(imag), "imaginary number required in complex literal")
		return nil
	}
	return p.make(BinOp, start, one(realPart), opNode(kind, t, t), one(imag))
}

// Whether the number constant n is imaginary
func (p *parser) imaginary(n *Node) bool {
	return n.Kind == Constant && n.End > n.Start && (p.src[n.End-1] == 'j' || p.src[n.End-1] == 'J')
}

// signed_number: NUMBER | '-' NUMBER
func (p *parser) signedNumber() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	minus := p.op("-")
	t := p.kind(Number)
	if t == nil {
		p.pos = start
		return nil
	}
	n := p.number(t)
	if n == nil || minus == nil {
		return n
	}
	return p.make(UnaryOp, start, opNode(USub, minus, minus), one(n))
}

// capture_pattern: pattern_capture_target, a MatchAs of no pattern
func (p *parser) capturePattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	t := p.patternCaptureTarget()
	if t == nil {
		return nil
	}
	n := p.make(MatchAs, start, nil)
	n.Ident = p.ident(t)
	return n
}

// pattern_capture_target: !"_" NAME !('.' | '(' | '=')
func (p *parser) patternCaptureTarget() *Token {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	if p.is("_") {
		return nil
	}
	t := p.name()
	if t == nil {
		return nil
	}
	if p.is(".") || p.is("(") || p.is("=") {
		p.pos--
		return nil
	}
	return t
}

// wildcard_pattern: "_", a MatchAs of no pattern and no name
func (p *parser) wildcardPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("_") == nil {
		return nil
	}
	return p.make(MatchAs, start, nil)
}

// value_pattern: attr !('.' | '(' | '=')
func (p *parser) valuePattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	a := p.attr()
	if a == nil || p.is(".") || p.is("(") || p.is("=") {
		p.pos = start
		return nil
	}
	return p.make(MatchValue, start, one(a))
}

// attr: name_or_attr '.' NAME, a dotted name of at least two names
func (p *parser) attr() *Node {
	start := p.pos
	if n := p.nameOrAttr(); n != nil && n.Kind == Attribute {
		return n
	}
	p.pos = start
	return nil
}

// name_or_attr: attr | NAME
func (p *parser) nameOrAttr() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	start := p.pos
	t := p.name()
	if t == nil {
		return nil
	}
	n := p.nameExpr(t, Load)
	for {
		mark := p.pos
		if p.op(".") == nil {
			return n
		}
		a := p.name()
		if a == nil {
			p.pos = mark
			return n
		}
		n = p.withCtx(Attribute, start, Load, one(n))
		n.Ident = p.ident(a)
	}
}

// group_pattern: '(' pattern ')'
func (p *parser) groupPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op("(") != nil {
		if n := p.pattern(); n != nil && p.op(")") != nil {
			return n
		}
	}
	p.pos = start
	return nil
}

// sequence_pattern: '[' maybe_sequence_pattern? ']' | '(' open_sequence_pattern? ')'
func (p *parser) sequencePattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op("[") != nil {
		ps := p.maybeSequencePattern()
		if p.op("]") != nil {
			return p.make(MatchSequence, start, ps)
		}
	}
	p.pos = start
	if p.op("(") != nil {
		ps := p.openSequencePattern()
		if p.op(")") != nil {
			return p.make(MatchSequence, start, ps)
		}
	}
	p.pos = start
	return nil
}

// open_sequence_pattern: maybe_star_pattern ',' maybe_sequence_pattern?
func (p *parser) openSequencePattern() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	head := p.maybeStarPattern()
	if head == nil || p.op(",") == nil {
		p.pos = start
		return nil
	}
	return append([]*Node{head}, p.maybeSequencePattern()...)
}

// maybe_sequence_pattern: ','.maybe_star_pattern+ ','?
func (p *parser) maybeSequencePattern() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	ps := p.gather(",", p.maybeStarPattern)
	if ps != nil {
		p.op(",")
	}
	return ps
}

// maybe_star_pattern: star_pattern | pattern
func (p *parser) maybeStarPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	if s := p.starPattern(); s != nil {
		return s
	}
	return p.pattern()
}

// star_pattern (memo): '*' pattern_capture_target | '*' wildcard_pattern
func (p *parser) starPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleStarPattern, func() *Node {
		start := p.pos
		if p.op("*") == nil {
			return nil
		}
		if t := p.patternCaptureTarget(); t != nil {
			n := p.make(MatchStar, start)
			n.Ident = p.ident(t)
			return n
		}
		if p.word("_") != nil {
			return p.make(MatchStar, start)
		}
		return nil
	})
}

// mapping_pattern: '{' '}' | '{' double_star_pattern ','? '}' | '{' items_pattern ',' double_star_pattern ','? '}' | '{'
// items_pattern ','? '}'
func (p *parser) mappingPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op("{") == nil {
		return nil
	}
	after := p.pos
	mapping := func(keys, values []*Node, rest *Token) *Node {
		n := p.make(MatchMapping, start, keys, values)
		if rest != nil {
			n.Ident = p.ident(rest)
		}
		return n
	}
	if p.op("}") != nil {
		return mapping(nil, nil, nil)
	}
	if rest := p.doubleStarPattern(); rest != nil {
		p.op(",")
		if p.op("}") != nil {
			return mapping(nil, nil, rest)
		}
	}
	p.pos = after
	if keys, values := p.itemsPattern(); keys != nil {
		mark := p.pos
		if p.op(",") != nil {
			if rest := p.doubleStarPattern(); rest != nil {
				p.op(",")
				if p.op("}") != nil {
					return mapping(keys, values, rest)
				}
			}
		}
		p.pos = mark
		p.op(",")
		if p.op("}") != nil {
			return mapping(keys, values, nil)
		}
	}
	p.pos = start
	return nil
}

// items_pattern: ','.key_value_pattern+, key_value_pattern: (literal_expr | attr) ':' pattern; the keys and their patterns
func (p *parser) itemsPattern() ([]*Node, []*Node) {
	var keys, values []*Node
	for {
		mark := p.pos
		if keys != nil && p.op(",") == nil {
			break
		}
		key := p.literalExpr()
		if key == nil {
			key = p.attr()
		}
		var value *Node
		if key != nil && p.op(":") != nil {
			value = p.pattern()
		}
		if value == nil {
			p.pos = mark
			break
		}
		keys, values = append(keys, key), append(values, value)
	}
	return keys, values
}

// double_star_pattern: '**' pattern_capture_target
func (p *parser) doubleStarPattern() *Token {
	mark := p.pos
	if p.op("**") != nil {
		if t := p.patternCaptureTarget(); t != nil {
			return t
		}
	}
	p.pos = mark
	return nil
}

// class_pattern: name_or_attr '(' [positional_patterns ','] [keyword_patterns] ','? ')' | invalid_class_pattern
func (p *parser) classPattern() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	cls := p.nameOrAttr()
	if cls == nil || p.op("(") == nil {
		p.pos = start
		return nil
	}
	after := p.pos
	positional := p.gather(",", p.pattern)
	var names []string
	var keywords []*Node
	if positional == nil || p.op(",") != nil {
		names, keywords = p.keywordPatterns()
		if keywords != nil {
			p.op(",")
		}
	}
	if p.op(")") != nil {
		n := p.make(MatchClass, start, one(cls), positional, keywords)
		n.Names = names
		return n
	}
	p.pos = start
	if p.invalid {
		// invalid_class_pattern: name_or_attr '(' [positional_patterns ','] keyword_patterns ',' positional_patterns
		p.pos = after
		mark := p.pos
		if p.gather(",", p.pattern) == nil || p.op(",") == nil {
			p.pos = mark
		}
		if _, kw := p.keywordPatterns(); kw != nil && p.op(",") != nil {
			if a := p.gather(",", p.pattern); a != nil {
				p.raise(to(p.nodeSpan(a[0]), p.nodeSpan(a[len(a)-1])), "positional patterns follow keyword patterns")
			}
		}
		p.pos = start
	}
	return nil
}

// keyword_patterns: ','.keyword_pattern+, keyword_pattern: NAME '=' pattern; the names and the patterns
func (p *parser) keywordPatterns() ([]string, []*Node) {
	var names []string
	var patterns []*Node
	for {
		mark := p.pos
		if names != nil && p.op(",") == nil {
			break
		}
		t := p.name()
		var value *Node
		if t != nil && p.op("=") != nil {
			value = p.pattern()
		}
		if value == nil {
			p.pos = mark
			break
		}
		names, patterns = append(names, p.ident(t)), append(patterns, value)
	}
	return names, patterns
}

// type_alias: "type" NAME [type_params] '=' expression
func (p *parser) typeAlias() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("type") == nil {
		return nil
	}
	n := p.name()
	if n == nil {
		p.pos = start
		return nil
	}
	tp := p.typeParams()
	if p.op("=") == nil {
		p.pos = start
		return nil
	}
	value := p.expression()
	if value == nil {
		p.pos = start
		return nil
	}
	return p.make(TypeAlias, start, one(p.nameExpr(n, Store)), tp, one(value))
}

// type_params: invalid_type_params | '[' ','.type_param+ [','] ']'; nil when there are none
func (p *parser) typeParams() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		// invalid_type_params: '[' ']'
		if p.op("[") != nil {
			if t := p.op("]"); t != nil {
				p.raise(p.toCursor(p.tokSpan(t)), "Type parameter list cannot be empty")
				return nil
			}
		}
		p.pos = start
	}
	if p.op("[") == nil {
		return nil
	}
	ps := p.gather(",", p.typeParam)
	if ps != nil {
		p.op(",")
	}
	if ps == nil || p.op("]") == nil {
		p.pos = start
		return nil
	}
	return ps
}

// type_param (memo): NAME [':' expression] ['=' expression] | invalid_type_param | '*' NAME ['=' star_expression] | '**' NAME ['='
// expression]
func (p *parser) typeParam() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleTypeParam, func() *Node {
		start := p.pos
		if t := p.name(); t != nil {
			var bound *Node
			mark := p.pos
			if p.op(":") != nil {
				if bound = p.expression(); bound == nil {
					p.pos = mark
				}
			}
			n := p.make(TypeVar, start, one(bound), one(p.typeParamDefault(p.expression)))
			n.Ident = p.ident(t)
			return n
		}
		if p.invalid {
			// invalid_type_param: '*' NAME ':' expression | '**' NAME ':' expression
			for _, alt := range [][2]string{{"*", "TypeVarTuple"}, {"**", "ParamSpec"}} {
				star, kind := alt[0], alt[1]
				p.pos = start
				if p.op(star) != nil && p.name() != nil {
					if colon := p.op(":"); colon != nil {
						if e := p.expression(); e != nil {
							if e.Kind == Tuple {
								p.raise(p.toCursor(p.tokSpan(colon)), "cannot use constraints with %s", kind)
							} else {
								p.raise(p.toCursor(p.tokSpan(colon)), "cannot use bound with %s", kind)
							}
							return nil
						}
					}
				}
			}
			p.pos = start
		}
		if p.op("*") != nil {
			if t := p.name(); t != nil {
				n := p.make(TypeVarTuple, start, one(p.typeParamDefault(p.starExpression)))
				n.Ident = p.ident(t)
				return n
			}
		}
		p.pos = start
		if p.op("**") != nil {
			if t := p.name(); t != nil {
				n := p.make(ParamSpec, start, one(p.typeParamDefault(p.expression)))
				n.Ident = p.ident(t)
				return n
			}
		}
		return nil
	})
}

// type_param_default: '=' expression (type_param_starred_default with star_expression); nil when there is none
func (p *parser) typeParamDefault(value func() *Node) *Node {
	mark := p.pos
	if p.op("=") != nil {
		if v := value(); v != nil {
			return v
		}
	}
	p.pos = mark
	return nil
}

// Parameters read from a parameter list: what _PyPegen_make_arguments puts in an arguments node
type paramList struct {
	posonly, args, defaults []*Node
	vararg, kwarg           *Node
	kwonly, kwDefaults      []*Node
}

// The arguments node of the parameters read from token start on
func (p *parser) argumentsNode(start int, a *paramList) *Node {
	return p.make(Arguments, start, a.posonly, a.args, one(a.vararg), a.kwonly, a.kwDefaults, one(a.kwarg), a.defaults)
}

// The arguments node of a definition without parameters, empty at the next token
func (p *parser) emptyArguments() *Node {
	if p.err != nil {
		return nil
	}
	at := p.tok().Start
	return &Node{Kind: Arguments, Start: at, End: at, Fields: make([][]*Node, 7)}
}

// params: invalid_parameters | parameters, and lambda_params (lambda) the same for a lambda; nil when none read
func (p *parser) params(lambda bool) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidParameters(lambda)
		p.pos = start
	}
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	var a paramList
	switch {
	case p.slashNoDefault(lambda, &a.posonly):
		a.args = p.many(func() *Node { return p.paramNoDefault(lambda) })
		p.withDefaults(lambda, &a.args, &a.defaults)
	case p.slashWithDefault(lambda, &a.posonly, &a.defaults):
		p.withDefaults(lambda, &a.args, &a.defaults)
	default:
		a.args = p.many(func() *Node { return p.paramNoDefault(lambda) })
		if !p.withDefaults(lambda, &a.args, &a.defaults) && a.args == nil {
			if !p.starEtc(lambda, &a) {
				p.pos = start
				return nil
			}
			return p.argumentsNode(start, &a)
		}
	}
	p.starEtc(lambda, &a)
	return p.argumentsNode(start, &a)
}

// param_with_default*: appends each parameter to args and its default to defaults; whether any was read
func (p *parser) withDefaults(lambda bool, args, defaults *[]*Node) bool {
	read := false
	for {
		arg, def := p.paramWithDefault(lambda)
		if arg == nil {
			return read
		}
		*args, *defaults, read = append(*args, arg), append(*defaults, def), true
	}
}

// slash_no_default: param_no_default+ '/' ',' | param_no_default+ '/' &')'
func (p *parser) slashNoDefault(lambda bool, posonly *[]*Node) bool {
	if !p.enter(1) {
		return false
	}
	defer p.leave(1)
	start := p.pos
	args := p.many(func() *Node { return p.paramNoDefault(lambda) })
	if args != nil && p.op("/") != nil && p.paramEnd(lambda) {
		*posonly = args
		return true
	}
	p.pos = start
	return false
}

// slash_with_default: param_no_default* param_with_default+ '/' ',' | the same with '/' &')'
func (p *parser) slashWithDefault(lambda bool, posonly, defaults *[]*Node) bool {
	if !p.enter(1) {
		return false
	}
	defer p.leave(1)
	start := p.pos
	args := p.many(func() *Node { return p.paramNoDefault(lambda) })
	var defs []*Node
	if p.withDefaults(lambda, &args, &defs) && p.op("/") != nil && p.paramEnd(lambda) {
		*posonly, *defaults = args, defs
		return true
	}
	p.pos = start
	return false
}

// The end of one parameter: a ',' read, or the ')' (':' for a lambda) that closes the list, left unread
func (p *parser) paramEnd(lambda bool) bool {
	if p.op(",") != nil {
		return true
	}
	if lambda {
		return p.is(":")
	}
	return p.is(")")
}

// star_etc and lambda_star_etc: '*' param_no_default param_maybe_default* [kwds] | '*' param_no_default_star_annotation
// param_maybe_default* [kwds] | '*' ',' param_maybe_default+ [kwds] | kwds; whether one was read
func (p *parser) starEtc(lambda bool, a *paramList) bool {
	if !p.enter(1) {
		return false
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidStarEtc(lambda)
		p.pos = start
		if p.err != nil {
			return false
		}
	}
	if p.op("*") != nil {
		after := p.pos
		vararg := p.paramNoDefault(lambda)
		if vararg == nil && !lambda {
			p.pos = after
			vararg = p.paramStarAnnotation()
		}
		bare := false
		if vararg == nil {
			p.pos = after
			bare = p.op(",") != nil
		}
		if vararg != nil || bare {
			for {
				arg, def := p.paramMaybeDefault(lambda)
				if arg == nil {
					break
				}
				a.kwonly, a.kwDefaults = append(a.kwonly, arg), append(a.kwDefaults, def)
			}
			if vararg != nil || a.kwonly != nil {
				a.vararg = vararg
				a.kwarg = p.kwds(lambda)
				return true
			}
		}
		p.pos = start
		a.kwonly, a.kwDefaults = nil, nil
		return false
	}
	a.kwarg = p.kwds(lambda)
	return a.kwarg != nil
}

// kwds: invalid_kwds | '**' param_no_default
func (p *parser) kwds(lambda bool) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid {
		p.invalidKwds(lambda)
		p.pos = start
	}
	if p.op("**") != nil {
		if n := p.paramNoDefault(lambda); n != nil {
			return n
		}
	}
	p.pos = start
	return nil
}

// param_no_default: param ',' | param &')' (a lambda's &':')
func (p *parser) paramNoDefault(lambda bool) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if a := p.param(lambda); a != nil && p.paramEnd(lambda) {
		return a
	}
	p.pos = start
	return nil
}

// param_no_default_star_annotation: NAME ':' star_expression followed by ',' or &')'
func (p *parser) paramStarAnnotation() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if t := p.name(); t != nil && p.op(":") != nil {
		if ann := p.starExpression(); ann != nil {
			arg := p.make(Arg, start, one(ann))
			arg.Ident = p.ident(t)
			if p.paramEnd(false) {
				return arg
			}
		}
	}
	p.pos = start
	return nil
}

// param_with_default: param default ',' | param default &')'
func (p *parser) paramWithDefault(lambda bool) (*Node, *Node) {
	if !p.enter(1) {
		return nil, nil
	}
	defer p.leave(1)
	start := p.pos
	if a := p.param(lambda); a != nil {
		if d := p.paramDefault(); d != nil && p.paramEnd(lambda) {
			return a, d
		}
	}
	p.pos = start
	return nil, nil
}

// param_maybe_default: param default? ',' | param default? &')'
func (p *parser) paramMaybeDefault(lambda bool) (*Node, *Node) {
	if !p.enter(1) {
		return nil, nil
	}
	defer p.leave(1)
	start := p.pos
	if a := p.param(lambda); a != nil {
		d := p.paramDefault()
		if p.paramEnd(lambda) {
			return a, d
		}
	}
	p.pos = start
	return nil, nil
}

// param: NAME annotation?, a lambda's NAME alone
func (p *parser) param(lambda bool) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	t := p.name()
	if t == nil {
		return nil
	}
	var ann *Node
	if !lambda {
		mark := p.pos
		if p.op(":") != nil {
			if ann = p.expression(); ann == nil {
				p.pos = mark
			}
		}
	}
	arg := p.make(Arg, start, one(ann))
	arg.Ident = p.ident(t)
	return arg
}

// default: '=' expression | invalid_default
func (p *parser) paramDefault() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op("=") != nil {
		if e := p.expression(); e != nil {
			return e
		}
	}
	p.pos = start
	if p.invalid {
		if a := p.op("="); a != nil && (p.is(")") || p.is(",")) {
			p.raise(p.tokSpan(a), "expected default value expression")
		}
		p.pos = start
	}
	return nil
}

// invalid_parameters and invalid_lambda_parameters
func (p *parser) invalidParameters(lambda bool) {
	start := p.pos
	noDefaults := func() []*Node { return p.many(func() *Node { return p.paramNoDefault(lambda) }) }
	maybeDefaults := func() int {
		read := 0
		for {
			if arg, _ := p.paramMaybeDefault(lambda); arg == nil {
				return read
			}
			read++
		}
	}
	slash := func() bool {
		var posonly, defaults []*Node
		return p.slashNoDefault(lambda, &posonly) || p.slashWithDefault(lambda, &posonly, &defaults)
	}
	// "/" ','
	if a := p.op("/"); a != nil && p.op(",") != nil {
		p.raise(p.tokSpan(a), "at least one argument must precede /")
		return
	}
	// (slash_no_default | slash_with_default) param_maybe_default* '/'
	p.pos = start
	if slash() {
		maybeDefaults()
		if a := p.op("/"); a != nil {
			p.raise(p.tokSpan(a), "/ may appear only once")
			return
		}
	}
	// slash_no_default? param_no_default* invalid_parameters_helper param_no_default
	p.pos = start
	var posonly []*Node
	if !p.slashNoDefault(lambda, &posonly) {
		p.pos = start
	}
	noDefaults()
	var args, defaults []*Node
	if p.slashWithDefault(lambda, &posonly, &defaults) || p.withDefaults(lambda, &args, &defaults) {
		if a := p.paramNoDefault(lambda); a != nil {
			p.raise(p.nodeSpan(a), "parameter without a default follows parameter with a default")
			return
		}
	}
	// param_no_default* '(' param_no_default+ ','? ')', a lambda's lambda_param_no_default* '(' ','.lambda_param+ ','? ')'
	p.pos = start
	noDefaults()
	if a := p.op("("); a != nil {
		var inner []*Node
		if lambda {
			inner = p.gather(",", func() *Node { return p.param(true) })
		} else {
			inner = noDefaults()
		}
		if inner != nil {
			p.op(",")
			if b := p.op(")"); b != nil {
				if lambda {
					p.raise(to(p.tokSpan(a), p.tokSpan(b)), "Lambda expression parameters cannot be parenthesized")
				} else {
					p.raise(to(p.tokSpan(a), p.tokSpan(b)), "Function parameters cannot be parenthesized")
				}
				return
			}
		}
	}
	// (slash_no_default | slash_with_default)? param_maybe_default* '*' (',' | param_no_default) param_maybe_default* '/'
	p.pos = start
	if !slash() {
		p.pos = start
	}
	maybeDefaults()
	if p.op("*") != nil && (p.op(",") != nil || p.paramNoDefault(lambda) != nil) {
		maybeDefaults()
		if a := p.op("/"); a != nil {
			p.raise(p.tokSpan(a), "/ must be ahead of *")
			return
		}
	}
	// param_maybe_default+ '/' '*'
	p.pos = start
	if maybeDefaults() > 0 && p.op("/") != nil {
		if a := p.op("*"); a != nil {
			p.raise(p.tokSpan(a), "expected comma between / and *")
			return
		}
	}
	p.pos = start
}

// invalid_star_etc and invalid_lambda_star_etc
func (p *parser) invalidStarEtc(lambda bool) {
	start := p.pos
	closer := ")"
	if lambda {
		closer = ":"
	}
	// '*' (')' | ',' (')' | '**')), a lambda's ':' for ')'
	a := p.op("*")
	if a == nil {
		return
	}
	after := p.pos
	if p.op(closer) != nil || p.op(",") != nil && (p.op(closer) != nil || p.op("**") != nil) {
		if lambda {
			p.raiseLast(classSyntax, "named arguments must follow bare *")
		} else {
			p.raise(p.tokSpan(a), "named arguments must follow bare *")
		}
		return
	}
	// '*' param '='
	p.pos = after
	if p.param(lambda) != nil {
		if eq := p.op("="); eq != nil {
			p.raise(p.tokSpan(eq), "var-positional argument cannot have default value")
			return
		}
	}
	// '*' (param_no_default | ',') param_maybe_default* '*' (param_no_default | ',')
	p.pos = after
	if p.paramNoDefault(lambda) != nil || p.op(",") != nil {
		for {
			if arg, _ := p.paramMaybeDefault(lambda); arg == nil {
				break
			}
		}
		if again := p.op("*"); again != nil && (p.paramNoDefault(lambda) != nil || p.op(",") != nil) {
			p.raise(p.tokSpan(again), "* argument may appear only once")
			return
		}
	}
	p.pos = start
}

// invalid_kwds and invalid_lambda_kwds: '**' param '=' | '**' param ',' param | '**' param ',' ('*' | '**' | '/')
func (p *parser) invalidKwds(lambda bool) {
	if p.op("**") == nil || p.param(lambda) == nil {
		return
	}
	if eq := p.op("="); eq != nil {
		p.raise(p.tokSpan(eq), "var-keyword argument cannot have default value")
		return
	}
	if p.op(",") == nil {
		return
	}
	if a := p.param(lambda); a != nil {
		p.raise(p.nodeSpan(a), "arguments cannot follow var-keyword argument")
		return
	}
	for _, s := range []string{"*", "**", "/"} {
		if t := p.op(s); t != nil {
			p.raise(p.tokSpan(t), "arguments cannot follow var-keyword argument")
			return
		}
	}
}

// invalid_def_raw: ['async'] 'def' NAME [type_params] '(' [params] ')' ['->' expression] ':' NEWLINE !INDENT | ['async'] 'def' NAME
// [type_params] &&'(' [params] ')' ['->' expression] &&':' block
func (p *parser) invalidDefRaw() {
	start := p.pos
	p.word("async")
	a := p.word("def")
	if a == nil || p.name() == nil {
		return
	}
	afterName := p.pos
	p.typeParams()
	if p.op("(") != nil {
		p.params(false)
		if p.op(")") != nil {
			p.returnAnnotation()
			if p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
				p.raiseLast(classIndentation, "expected an indented block after function definition on line %d", a.Row)
				return
			}
		}
	}
	p.pos = afterName
	p.typeParams()
	if !p.forced("(") {
		return
	}
	p.params(false)
	if p.op(")") != nil {
		p.returnAnnotation()
		if p.forced(":") {
			p.block()
		}
	}
	p.pos = start
}

// invalid_class_def_raw: 'class' NAME [type_params] ['(' [arguments] ')'] NEWLINE | the same with ':' NEWLINE !INDENT
func (p *parser) invalidClassDefRaw() {
	a := p.word("class")
	if a == nil || p.name() == nil {
		return
	}
	p.typeParams()
	p.classBases()
	if p.kind(Newline) != nil {
		p.raiseLast(classSyntax, "expected ':'")
		return
	}
	if p.op(":") != nil && p.kind(Newline) != nil && p.tok().Kind != Indent {
		p.raiseLast(classIndentation, "expected an indented block after class definition on line %d", a.Row)
	}
}

// invalid_import: 'import' ','.dotted_name+ 'from' dotted_name | 'import' NEWLINE
func (p *parser) invalidImport() {
	a := p.word("import")
	if a == nil {
		return
	}
	after := p.pos
	if t := p.kind(Newline); t != nil {
		p.raise(p.toCursor(p.tokSpan(t)), "Expected one or more names after 'import'")
		return
	}
	p.pos = after
	dotted := func() *Node {
		if _, ok := p.dottedName(); ok {
			return &Node{}
		}
		return nil
	}
	if p.gather(",", dotted) != nil && p.word("from") != nil && dotted() != nil {
		p.raise(p.toCursor(p.tokSpan(a)), "Did you mean to use 'from ... import ...' instead?")
	}
}

// invalid_assignment
func (p *parser) invalidAssignment() {
	start := p.pos
	// invalid_ann_assign_target ':' expression
	if a := p.invalidAnnAssignTarget(); a != nil && p.op(":") != nil && p.expression() != nil {
		p.raise(p.nodeSpan(a), "only single target (not %s) can be annotated", p.exprName(a))
		return
	}
	// star_named_expression ',' star_named_expressions* ':' expression
	p.pos = start
	if a := p.starNamedExpression(); a != nil && p.op(",") != nil {
		p.many(func() *Node {
			if es := p.starNamedExpressions(); es != nil {
				return es[0]
			}
			return nil
		})
		if p.op(":") != nil && p.expression() != nil {
			p.raise(p.nodeSpan(a), "only single target (not tuple) can be annotated")
			return
		}
	}
	// expression ':' expression
	p.pos = start
	if a := p.expression(); a != nil && p.op(":") != nil && p.expression() != nil {
		p.raise(p.nodeSpan(a), "illegal target for annotation")
		return
	}
	// (star_targets '=')* star_expressions '=' and (star_targets '=')* yield_expr '='
	p.pos = start
	targets := func() {
		for {
			mark := p.pos
			if p.starTargets() == nil || p.op("=") == nil {
				p.pos = mark
				return
			}
		}
	}
	targets()
	if a := p.starExpressions(); a != nil && p.op("=") != nil {
		p.invalidTarget(starTargets, a)
		if p.err != nil {
			return
		}
	}
	p.pos = start
	targets()
	if a := p.yieldExpr(); a != nil && p.op("=") != nil {
		p.raise(p.nodeSpan(a), "assignment to yield expression not possible")
		return
	}
	// star_expressions augassign annotated_rhs
	p.pos = start
	if a := p.starExpressions(); a != nil && p.augassign() != nil && p.annotatedRHS() != nil {
		p.raise(p.nodeSpan(a), "'%s' is an illegal expression for augmented assignment", p.exprName(a))
		return
	}
	p.pos = start
}

// invalid_ann_assign_target: list | tuple | '(' invalid_ann_assign_target ')'
func (p *parser) invalidAnnAssignTarget() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if l := p.list(); l != nil {
		return l
	}
	if t := p.tuple(); t != nil {
		return t
	}
	if p.op("(") != nil {
		if a := p.invalidAnnAssignTarget(); a != nil && p.op(")") != nil {
			return a
		}
	}
	p.pos = start
	return nil
}

// star_targets: star_target !',' | star_target (',' star_target)* [',']
func (p *parser) starTargets() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	a := p.starTarget()
	if a == nil {
		return nil
	}
	if !p.is(",") {
		return a
	}
	elts := []*Node{a}
	for {
		mark := p.pos
		if p.op(",") == nil {
			break
		}
		b := p.starTarget()
		if b == nil {
			p.pos = mark
			break
		}
		elts = append(elts, b)
	}
	p.op(",")
	return p.withCtx(Tuple, start, Store, elts)
}

// star_targets_list_seq: ','.star_target+ [',']
func (p *parser) starTargetsListSeq() []*Node {
	ts := p.gather(",", p.starTarget)
	if ts != nil {
		p.op(",")
	}
	return ts
}

// star_targets_tuple_seq: star_target (',' star_target)+ [','] | star_target ','
func (p *parser) starTargetsTupleSeq() []*Node {
	start := p.pos
	a := p.starTarget()
	if a == nil || !p.is(",") {
		p.pos = start
		return nil
	}
	ts := []*Node{a}
	for {
		mark := p.pos
		if p.op(",") == nil {
			break
		}
		b := p.starTarget()
		if b == nil {
			p.pos = mark
			p.op(",")
			break
		}
		ts = append(ts, b)
	}
	return ts
}

// star_target (memo): '*' (!'*' star_target) | target_with_star_atom
func (p *parser) starTarget() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleStarTarget, func() *Node {
		start := p.pos
		if p.op("*") != nil {
			if !p.is("*") && p.enter(1) {
				a := p.starTarget()
				p.leave(1)
				if a != nil {
					return p.withCtx(Starred, start, Store, one(setCtx(a, Store)))
				}
			}
			p.pos = start
			return nil
		}
		return p.targetWithStarAtom()
	})
}

// target_with_star_atom (memo): t_primary '.' NAME !t_lookahead | t_primary '[' slices ']' !t_lookahead | star_atom
func (p *parser) targetWithStarAtom() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleTargetWithStarAtom, func() *Node {
		if t := p.subscriptAttributeTarget(Store); t != nil {
			return t
		}
		return p.starAtom()
	})
}

// t_primary '.' NAME !t_lookahead | t_primary '[' slices ']' !t_lookahead, an Attribute or Subscript in context c
func (p *parser) subscriptAttributeTarget(c Kind) *Node {
	start := p.pos
	if a := p.tPrimary(); a != nil {
		after := p.pos
		if p.op(".") != nil {
			if n := p.name(); n != nil && !p.tLookahead() {
				t := p.withCtx(Attribute, start, c, one(a))
				t.Ident = p.ident(n)
				return t
			}
		}
		p.pos = after
		if p.op("[") != nil {
			if s := p.slices(); s != nil && p.op("]") != nil && !p.tLookahead() {
				return p.withCtx(Subscript, start, c, one(a), one(s))
			}
		}
	}
	p.pos = start
	return nil
}

// star_atom: NAME | '(' target_with_star_atom ')' | '(' [star_targets_tuple_seq] ')' | '[' [star_targets_list_seq] ']'
func (p *parser) starAtom() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if t := p.name(); t != nil {
		return p.nameExpr(t, Store)
	}
	if p.op("(") != nil {
		if a := p.targetWithStarAtom(); a != nil && p.op(")") != nil {
			return setCtx(a, Store)
		}
		p.pos = start + 1
		elts := p.starTargetsTupleSeq()
		if p.op(")") != nil {
			return p.withCtx(Tuple, start, Store, elts)
		}
	}
	p.pos = start
	if p.op("[") != nil {
		elts := p.starTargetsListSeq()
		if p.op("]") != nil {
			return p.withCtx(List, start, Store, elts)
		}
	}
	p.pos = start
	return nil
}

// single_target: single_subscript_attribute_target | NAME | '(' single_target ')'
func (p *parser) singleTarget() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if t := p.singleSubscriptAttributeTarget(); t != nil {
		return t
	}
	if t := p.name(); t != nil {
		return p.nameExpr(t, Store)
	}
	if p.op("(") != nil {
		if t := p.singleTarget(); t != nil && p.op(")") != nil {
			return t
		}
	}
	p.pos = start
	return nil
}

// single_subscript_attribute_target: t_primary '.' NAME !t_lookahead | t_primary '[' slices ']' !t_lookahead
func (p *parser) singleSubscriptAttributeTarget() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.subscriptAttributeTarget(Store)
}

// t_primary: t_primary '.' NAME &t_lookahead | t_primary '[' slices ']' &t_lookahead | t_primary genexp &t_lookahead | t_primary '('
// [arguments] ')' &t_lookahead | atom &t_lookahead
func (p *parser) tPrimary() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	return p.memoNode(ruleTPrimary, func() *Node {
		start := p.pos
		a := p.atom()
		if a == nil || !p.tLookahead() {
			return nil
		}
		for {
			mark := p.pos
			if n := p.primarySuffix(a, start, true); n != nil {
				a = n
				continue
			}
			p.pos = mark
			return a
		}
	})
}

// t_lookahead: '(' | '[' | '.'
func (p *parser) tLookahead() bool {
	return p.is("(") || p.is("[") || p.is(".")
}

// del_targets: ','.del_target+ [',']
func (p *parser) delTargets() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	ts := p.gather(",", p.delTarget)
	if ts != nil {
		p.op(",")
	}
	return ts
}

// del_target (memo): t_primary '.' NAME !t_lookahead | t_primary '[' slices ']' !t_lookahead | del_t_atom
func (p *parser) delTarget() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleDelTarget, func() *Node {
		if t := p.subscriptAttributeTarget(Del); t != nil {
			return t
		}
		// del_t_atom: NAME | '(' del_target ')' | '(' [del_targets] ')' | '[' [del_targets] ']'
		start := p.pos
		if t := p.name(); t != nil {
			return p.nameExpr(t, Del)
		}
		if p.op("(") != nil {
			if a := p.delTarget(); a != nil && p.op(")") != nil {
				return setCtx(a, Del)
			}
			p.pos = start + 1
			elts := p.delTargets()
			if p.op(")") != nil {
				return p.withCtx(Tuple, start, Del, elts)
			}
		}
		p.pos = start
		if p.op("[") != nil {
			elts := p.delTargets()
			if p.op("]") != nil {
				return p.withCtx(List, start, Del, elts)
			}
		}
		p.pos = start
		return nil
	})
}

// Kinds of targets CPython's _PyPegen_get_invalid_target looks through
type targets uint8

const (
	starTargets targets = iota
	delTargets
	forTargets
)

// Raises "cannot assign to ..." or "cannot delete ..." at the first part of e that cannot be such a target, and nothing when every
// part can (RAISE_SYNTAX_ERROR_INVALID_TARGET)
func (p *parser) invalidTarget(kind targets, e *Node) {
	bad := p.firstInvalidTarget(kind, e)
	if bad == nil {
		return
	}
	if kind == delTargets {
		p.raise(p.nodeSpan(bad), "cannot delete %s", p.exprName(bad))
		return
	}
	p.raise(p.nodeSpan(bad), "cannot assign to %s", p.exprName(bad))
}

// The first part of e that cannot be a target of the kind, nil when there is none (_PyPegen_get_invalid_target)
func (p *parser) firstInvalidTarget(kind targets, e *Node) *Node {
	for e != nil {
		switch e.Kind {
		case List, Tuple:
			for _, elt := range e.Fields[0] {
				if bad := p.firstInvalidTarget(kind, elt); bad != nil {
					return bad
				}
			}
			return nil
		case Starred:
			if kind == delTargets {
				return e
			}
			e = e.Fields[0][0]
		case Compare:
			// The 'a in b' of 'for a in b' reads as a comparison, whose left side holds the target
			if kind != forTargets {
				return e
			}
			if e.Fields[1][0].Kind != In {
				return nil
			}
			e = e.Fields[0][0]
		case NameExpr, Subscript, Attribute:
			return nil
		default:
			return e
		}
	}
	return nil
}
