package detect

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// InertPython reports whether a Python cell provably cannot start or signal a process, so text in it that names a gateway lifecycle
// command is data (a printed runbook, a file written with open().write) rather than a command. The judgement is conservative and made
// from the syntax alone, never by tracing values from literals to sinks: the cell must parse as straight-line top-level code (only
// assignments, expressions, imports, pass and with blocks; no def, lambda, class, comprehension, branch, loop, try or walrus), import
// only modules from a small allowlist, touch no private, dunder, process-shaped or introspection attribute, and load no name it has
// not bound in an earlier statement apart from plain builtins. The last rule matters because the session kernel persists, so os,
// subprocess or a helper defined by an earlier cell is still reachable by name. Anything else returns false and is scanned as text.
// This is accident prevention for the gateway signalling itself, not a security boundary.
func InertPython(code string) bool {
	tokens, ok := pyTokenize(code)
	if !ok {
		return false
	}
	p := &pyParser{tokens: tokens}
	bound := map[string]bool{}
	for p.peek().kind != pyEnd {
		statements, ok := p.line()
		if !ok {
			return false
		}
		for _, s := range statements {
			if s.reaches(bound) {
				return false
			}
			s.bind(bound)
		}
	}
	return true
}

// Modules with no way to spawn, signal or exec anything; every other import keeps the text scan.
var inertImports = setOf("base64", "collections", "csv", "dataclasses", "datetime", "decimal", "difflib", "enum", "fractions", "functools",
	"hashlib", "html", "itertools", "json", "math", "pathlib", "pprint", "random", "re", "statistics", "string", "textwrap", "time",
	"unicodedata")

// Builtins a cell may load without binding them; exec, eval, compile, __import__, getattr, globals, vars, type and breakpoint reach code
// or objects the syntax cannot show, so they are not among them.
var safeBuiltins = setOf("abs", "all", "any", "ascii", "bin", "bool", "bytearray", "bytes", "chr", "dict", "divmod", "enumerate", "filter",
	"float", "format", "frozenset", "hash", "hex", "int", "isinstance", "issubclass", "iter", "len", "list", "map", "max", "min", "next", "oct",
	"open", "ord", "pow", "print", "range", "repr", "reversed", "round", "set", "slice", "sorted", "str", "sum", "tuple", "zip", "None", "True",
	"False", "Exception", "ValueError", "KeyError", "IndexError", "TypeError", "OSError", "StopIteration", "RuntimeError")

// Attribute names that reach a process, a module holding one, or dynamic code even when the base object came from an inert module.
var sinkAttrs = setOf("os", "sys", "subprocess", "system", "popen", "spawn", "exec", "eval", "kill", "killpg", "run", "call", "check_call",
	"check_output", "Popen", "import_module", "builtins", "get_type_hints")

// Attribute prefixes for private names, process calls, and frame, generator, coroutine or traceback introspection.
var sinkPrefixes = []string{"_", "exec", "spawn", "posix_spawn", "popen", "kill", "fork", "startfile", "gi_", "f_", "tb_", "cr_", "ag_"}

// Python keywords that never name a value.
var pyKeywords = setOf("False", "None", "True", "and", "as", "assert", "async", "await", "break", "class", "continue", "def", "del", "elif",
	"else", "except", "finally", "for", "from", "global", "if", "import", "in", "is", "lambda", "nonlocal", "not", "or", "pass", "raise",
	"return", "try", "while", "with", "yield")

func setOf(names ...string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}

// sinkAttr reports whether an attribute name reaches a process, dynamic code, or introspection.
func sinkAttr(name string) bool {
	if sinkAttrs[name] {
		return true
	}
	for _, prefix := range sinkPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// Token kinds produced by pyTokenize.
const (
	pyName = iota
	pyNumber
	pyString
	pyOp
	pyNewline
	pyIndent
	pyDedent
	pyEnd
)

// pyToken is one Python token: a name, number, string (with its lowercase prefix and raw body), operator, or layout marker.
type pyToken struct {
	kind   int
	text   string
	prefix string
}

// Operators the subset recognizes, longest first so a longer spelling wins.
var pyOperators = []string{"**=", "//=", ">>=", "<<=", "...", "->", ":=", "**", "//", "<<", ">>", "<=", ">=", "==", "!=", "+=", "-=", "*=", "/=",
	"%=", "&=", "|=", "^=", "@=", "+", "-", "*", "/", "%", "@", "&", "|", "^", "~", "<", ">", "(", ")", "[", "]", "{", "}", ",", ":", ".", ";",
	"="}

// pyTokenize splits Python source into tokens with NEWLINE, INDENT and DEDENT markers, refusing anything it cannot read with certainty.
func pyTokenize(src string) ([]pyToken, bool) {
	src = strings.ReplaceAll(strings.ReplaceAll(src, "\r\n", "\n"), "\r", "\n")
	var out []pyToken
	indents := []int{0}
	depth := 0
	atLine := true
	lineHas := false
	i := 0
	for i < len(src) {
		if atLine && depth == 0 {
			column, j := 0, i
			for j < len(src) {
				switch src[j] {
				case ' ':
					column++
				case '\t':
					column = column/8*8 + 8
				case '\f':
					column = 0
				default:
					goto measured
				}
				j++
			}
		measured:
			if j >= len(src) {
				i = j
				break
			}
			if src[j] == '\n' || src[j] == '#' {
				for j < len(src) && src[j] != '\n' {
					j++
				}
				i = j + 1
				continue
			}
			if src[j] == '\\' && j+1 < len(src) && src[j+1] == '\n' {
				return nil, false
			}
			switch top := indents[len(indents)-1]; {
			case column > top:
				indents = append(indents, column)
				out = append(out, pyToken{kind: pyIndent})
			case column < top:
				for column < indents[len(indents)-1] {
					indents = indents[:len(indents)-1]
					out = append(out, pyToken{kind: pyDedent})
				}
				if column != indents[len(indents)-1] {
					return nil, false
				}
			}
			i, atLine = j, false
		}
		c := src[i]
		switch {
		case c == '\n':
			if depth == 0 && lineHas {
				out = append(out, pyToken{kind: pyNewline})
				lineHas = false
			}
			atLine = depth == 0
			i++
		case c == ' ' || c == '\t' || c == '\f':
			i++
		case c == '#':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '\\':
			if i+1 >= len(src) || src[i+1] != '\n' {
				return nil, false
			}
			i += 2
		case c == '"' || c == '\'':
			token, next, ok := pyStringAt(src, i, "")
			if !ok {
				return nil, false
			}
			out, i, lineHas = append(out, token), next, true
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9':
			j := i + 1
			hex := strings.HasPrefix(strings.ToLower(src[i:min(i+2, len(src))]), "0x")
			for j < len(src) {
				d := src[j]
				if d == '_' || d == '.' || d >= '0' && d <= '9' || d >= 'a' && d <= 'z' || d >= 'A' && d <= 'Z' {
					j++
					continue
				}
				if (d == '+' || d == '-') && !hex && (src[j-1] == 'e' || src[j-1] == 'E') {
					j++
					continue
				}
				break
			}
			out, i, lineHas = append(out, pyToken{kind: pyNumber, text: src[i:j]}), j, true
		default:
			r, size := utf8.DecodeRuneInString(src[i:])
			if r == '_' || unicode.IsLetter(r) {
				j := i + size
				for j < len(src) {
					r, size := utf8.DecodeRuneInString(src[j:])
					if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.In(r, unicode.Mn, unicode.Mc, unicode.Pc, unicode.Nl) {
						break
					}
					j += size
				}
				word := src[i:j]
				if j < len(src) && (src[j] == '"' || src[j] == '\'') && stringPrefix(word) {
					token, next, ok := pyStringAt(src, j, strings.ToLower(word))
					if !ok {
						return nil, false
					}
					out, i, lineHas = append(out, token), next, true
					continue
				}
				out, i, lineHas = append(out, pyToken{kind: pyName, text: word}), j, true
				continue
			}
			matched := ""
			for _, op := range pyOperators {
				if strings.HasPrefix(src[i:], op) {
					matched = op
					break
				}
			}
			if matched == "" {
				return nil, false
			}
			switch matched {
			case "(", "[", "{":
				// Python refuses deeper nesting, and a bound keeps the recursive parse shallow.
				if depth++; depth > maxNesting {
					return nil, false
				}
			case ")", "]", "}":
				if depth == 0 {
					return nil, false
				}
				depth--
			}
			out, i, lineHas = append(out, pyToken{kind: pyOp, text: matched}), i+len(matched), true
		}
	}
	if depth != 0 {
		return nil, false
	}
	if lineHas {
		out = append(out, pyToken{kind: pyNewline})
	}
	for range indents[1:] {
		out = append(out, pyToken{kind: pyDedent})
	}
	return append(out, pyToken{kind: pyEnd}), true
}

// stringPrefix reports whether word is a valid string prefix the subset reads (bytes, raw, unicode and f-string prefixes).
func stringPrefix(word string) bool {
	switch strings.ToLower(word) {
	case "r", "u", "b", "f", "br", "rb", "fr", "rf":
		return true
	}
	return false
}

// pyStringAt reads the string literal whose opening quote is at src[at], returning its token and the offset after the closing quote.
func pyStringAt(src string, at int, prefix string) (pyToken, int, bool) {
	quote := src[at : at+1]
	if strings.HasPrefix(src[at:], strings.Repeat(quote, 3)) {
		quote = strings.Repeat(quote, 3)
	}
	start := at + len(quote)
	for i := start; i < len(src); i++ {
		switch {
		case src[i] == '\\':
			i++
		case len(quote) == 1 && src[i] == '\n':
			return pyToken{}, 0, false
		case strings.HasPrefix(src[i:], quote):
			return pyToken{kind: pyString, text: src[start:i], prefix: prefix}, i + len(quote), true
		}
	}
	return pyToken{}, 0, false
}

// Node kinds of a parsed expression.
const (
	nodeName = iota
	nodeAttr
	nodeSubscript
	nodeSequence
	nodeStarred
	nodeOther
)

// pyNode is a parsed expression: a name, an attribute of a base, a subscript, a tuple or list display, a starred item, or any other
// expression whose children carry its names and attributes.
type pyNode struct {
	kind int
	name string
	kids []*pyNode
}

// loads reports whether walking n in load context reaches a process: an attribute sink, or a name neither a safe builtin nor bound.
func (n *pyNode) loads(bound map[string]bool) bool {
	switch n.kind {
	case nodeName:
		return !safeBuiltins[n.name] && !bound[n.name]
	case nodeAttr:
		if sinkAttr(n.name) {
			return true
		}
	}
	for _, kid := range n.kids {
		if kid.loads(bound) {
			return true
		}
	}
	return false
}

// stores reports whether walking n as an assignment target reaches a process: names are stored, but attribute and subscript bases
// and indexes are loaded.
func (n *pyNode) stores(bound map[string]bool) bool {
	switch n.kind {
	case nodeName:
		return false
	case nodeSequence, nodeStarred:
		for _, kid := range n.kids {
			if kid.stores(bound) {
				return true
			}
		}
		return false
	}
	return n.loads(bound)
}

// target reports whether n may stand on the left of an assignment.
func (n *pyNode) target() bool {
	switch n.kind {
	case nodeName, nodeAttr, nodeSubscript:
		return true
	case nodeSequence, nodeStarred:
		for _, kid := range n.kids {
			if !kid.target() {
				return false
			}
		}
		return true
	}
	return false
}

// names adds every name node in n to into, matching what an assignment target binds.
func (n *pyNode) names(into map[string]bool) {
	if n.kind == nodeName {
		into[n.name] = true
	}
	for _, kid := range n.kids {
		kid.names(into)
	}
}

// Statement kinds of the straight-line subset.
const (
	stmtAssign = iota
	stmtAnnotated
	stmtExpr
	stmtImport
	stmtFrom
	stmtPass
	stmtWith
)

// pyStmt is one straight-line statement: targets and the loaded expressions, imported modules and their bound names, or a with block.
type pyStmt struct {
	kind     int
	targets  []*pyNode
	loads    []*pyNode
	modules  []string
	imported []string
	relative bool
	// Whether an annotated assignment has a value, so its target is bound.
	valued bool
	body   []*pyStmt
}

// reaches reports whether s may start or signal a process given the names bound by earlier statements.
func (s *pyStmt) reaches(bound map[string]bool) bool {
	switch s.kind {
	case stmtImport:
		for _, module := range s.modules {
			if !inertImports[module] {
				return true
			}
		}
		return false
	case stmtFrom:
		return s.relative || !inertImports[s.modules[0]]
	case stmtPass:
		return false
	}
	for _, n := range s.loads {
		if n.loads(bound) {
			return true
		}
	}
	for _, n := range s.targets {
		if n.stores(bound) {
			return true
		}
	}
	if s.kind != stmtWith {
		return false
	}
	inner := make(map[string]bool, len(bound))
	for name := range bound {
		inner[name] = true
	}
	for _, n := range s.targets {
		n.names(inner)
	}
	for _, child := range s.body {
		if child.reaches(inner) {
			return true
		}
		child.bind(inner)
	}
	return false
}

// bind adds the names s binds, including those bound inside a with block, to bound.
func (s *pyStmt) bind(bound map[string]bool) {
	switch s.kind {
	case stmtImport, stmtFrom:
		for _, name := range s.imported {
			bound[name] = true
		}
	case stmtAnnotated:
		if s.valued {
			for _, n := range s.targets {
				n.names(bound)
			}
		}
	case stmtAssign, stmtWith:
		for _, n := range s.targets {
			n.names(bound)
		}
		for _, child := range s.body {
			child.bind(bound)
		}
	}
}

// Deepest bracket nesting or unary, power and conditional chain the parse follows before it gives up, as Python's own parser does.
const maxNesting = 200

// pyParser recognizes the straight-line subset over a token stream; anything outside it fails the parse.
type pyParser struct {
	tokens []pyToken
	at     int
	// Current depth of self-recursive expression rules.
	nest int
}

// deeper enters a self-recursive expression rule, reporting false once the chain is too deep to follow.
func (p *pyParser) deeper() bool {
	p.nest++
	return p.nest <= maxNesting
}

func (p *pyParser) peek() pyToken { return p.tokens[p.at] }

func (p *pyParser) next() pyToken {
	t := p.tokens[p.at]
	if t.kind != pyEnd {
		p.at++
	}
	return t
}

// op reports whether the next token is the operator text.
func (p *pyParser) op(text string) bool {
	t := p.peek()
	return t.kind == pyOp && t.text == text
}

// word reports whether the next token is the keyword or name text.
func (p *pyParser) word(text string) bool {
	t := p.peek()
	return t.kind == pyName && t.text == text
}

// eat consumes the operator text when it is next.
func (p *pyParser) eat(text string) bool {
	if p.op(text) {
		p.at++
		return true
	}
	return false
}

// line parses one logical line: a with block, or simple statements separated by semicolons and closed by NEWLINE.
func (p *pyParser) line() ([]*pyStmt, bool) {
	if p.word("with") {
		s, ok := p.with()
		return []*pyStmt{s}, ok
	}
	var out []*pyStmt
	for {
		s, ok := p.simple()
		if !ok {
			return nil, false
		}
		out = append(out, s)
		if !p.eat(";") || p.peek().kind == pyNewline {
			break
		}
	}
	if p.next().kind != pyNewline {
		return nil, false
	}
	return out, true
}

// with parses a with block: its items, optional targets, and an indented or same-line body.
func (p *pyParser) with() (*pyStmt, bool) {
	p.next()
	s := &pyStmt{kind: stmtWith}
	for {
		item, ok := p.test()
		if !ok {
			return nil, false
		}
		s.loads = append(s.loads, item)
		if p.word("as") {
			p.next()
			target, ok := p.primary()
			if !ok || !target.target() {
				return nil, false
			}
			s.targets = append(s.targets, target)
		}
		if !p.eat(",") {
			break
		}
	}
	if !p.eat(":") {
		return nil, false
	}
	if p.peek().kind != pyNewline {
		body, ok := p.line()
		s.body = body
		return s, ok
	}
	p.next()
	if p.next().kind != pyIndent {
		return nil, false
	}
	for p.peek().kind != pyDedent {
		if p.peek().kind == pyEnd {
			return nil, false
		}
		body, ok := p.line()
		if !ok {
			return nil, false
		}
		s.body = append(s.body, body...)
	}
	p.next()
	return s, true
}

// simple parses one small statement: pass, an import, an assignment, an annotated assignment, or an expression.
func (p *pyParser) simple() (*pyStmt, bool) {
	t := p.peek()
	if t.kind == pyName {
		switch t.text {
		case "pass":
			p.next()
			return &pyStmt{kind: stmtPass}, true
		case "import":
			return p.imports()
		case "from":
			return p.from()
		}
		if pyKeywords[t.text] && t.text != "None" && t.text != "True" && t.text != "False" && t.text != "not" && t.text != "await" &&
			t.text != "lambda" && t.text != "yield" {
			return nil, false
		}
	}
	first, ok := p.list()
	if !ok {
		return nil, false
	}
	switch {
	case p.eat(":"):
		if first.kind != nodeName && first.kind != nodeAttr && first.kind != nodeSubscript {
			return nil, false
		}
		annotation, ok := p.test()
		if !ok {
			return nil, false
		}
		s := &pyStmt{kind: stmtAnnotated, targets: []*pyNode{first}, loads: []*pyNode{annotation}}
		if p.eat("=") {
			value, ok := p.list()
			if !ok {
				return nil, false
			}
			s.loads, s.valued = append(s.loads, value), true
		}
		return s, true
	case p.op("="):
		s := &pyStmt{kind: stmtAssign}
		value := first
		for p.eat("=") {
			if !value.target() {
				return nil, false
			}
			s.targets = append(s.targets, value)
			if value, ok = p.list(); !ok {
				return nil, false
			}
		}
		s.loads = []*pyNode{value}
		return s, true
	}
	return &pyStmt{kind: stmtExpr, loads: []*pyNode{first}}, true
}

// dotted parses a dotted module name and returns it whole.
func (p *pyParser) dotted() (string, bool) {
	var parts []string
	for {
		t := p.next()
		if t.kind != pyName || pyKeywords[t.text] {
			return "", false
		}
		parts = append(parts, t.text)
		if !p.eat(".") {
			return strings.Join(parts, "."), true
		}
	}
}

// alias parses an optional "as name" and returns the name.
func (p *pyParser) alias() (string, bool) {
	if !p.word("as") {
		return "", true
	}
	p.next()
	t := p.next()
	if t.kind != pyName || pyKeywords[t.text] {
		return "", false
	}
	return t.text, true
}

// imports parses "import a.b as c, d".
func (p *pyParser) imports() (*pyStmt, bool) {
	p.next()
	s := &pyStmt{kind: stmtImport}
	for {
		module, ok := p.dotted()
		if !ok {
			return nil, false
		}
		as, ok := p.alias()
		if !ok {
			return nil, false
		}
		top, _, _ := strings.Cut(module, ".")
		s.modules = append(s.modules, top)
		if as != "" {
			s.imported = append(s.imported, as)
		} else {
			s.imported = append(s.imported, top)
		}
		if !p.eat(",") {
			return s, true
		}
	}
}

// from parses "from module import names", noting relative imports.
func (p *pyParser) from() (*pyStmt, bool) {
	p.next()
	s := &pyStmt{kind: stmtFrom}
	for p.op(".") || p.op("...") {
		p.next()
		s.relative = true
	}
	module := ""
	if !p.word("import") {
		named, ok := p.dotted()
		if !ok {
			return nil, false
		}
		module = named
	}
	if !p.word("import") {
		return nil, false
	}
	p.next()
	top, _, _ := strings.Cut(module, ".")
	s.modules = []string{top}
	if p.eat("*") {
		s.imported = []string{"*"}
		return s, true
	}
	grouped := p.eat("(")
	for {
		t := p.next()
		if t.kind != pyName || pyKeywords[t.text] {
			return nil, false
		}
		as, ok := p.alias()
		if !ok {
			return nil, false
		}
		s.imported = append(s.imported, strings.SplitN(cmpOr(as, t.text), ".", 2)[0])
		if !p.eat(",") {
			break
		}
		if grouped && p.op(")") {
			break
		}
	}
	if grouped && !p.eat(")") {
		return nil, false
	}
	return s, true
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// list parses a comma-separated expression list, returning a tuple when it has a comma.
func (p *pyParser) list() (*pyNode, bool) {
	first, ok := p.item()
	if !ok {
		return nil, false
	}
	if !p.op(",") {
		return first, true
	}
	tuple := &pyNode{kind: nodeSequence, kids: []*pyNode{first}}
	for p.eat(",") {
		if p.ends() {
			break
		}
		next, ok := p.item()
		if !ok {
			return nil, false
		}
		tuple.kids = append(tuple.kids, next)
	}
	return tuple, true
}

// ends reports whether the next token closes an expression list.
func (p *pyParser) ends() bool {
	t := p.peek()
	return t.kind == pyNewline || t.kind == pyEnd || t.kind == pyOp && (t.text == ")" || t.text == "]" || t.text == "}" || t.text == "=" ||
		t.text == ";" || t.text == ":")
}

// item parses an expression or a starred expression.
func (p *pyParser) item() (*pyNode, bool) {
	if p.eat("*") {
		inner, ok := p.binary(0)
		if !ok {
			return nil, false
		}
		return &pyNode{kind: nodeStarred, kids: []*pyNode{inner}}, true
	}
	return p.test()
}

// test parses a conditional expression; lambda, yield, await and the walrus operator fail the parse.
func (p *pyParser) test() (*pyNode, bool) {
	defer func() { p.nest-- }()
	if !p.deeper() {
		return nil, false
	}
	if p.word("lambda") || p.word("yield") || p.word("await") {
		return nil, false
	}
	body, ok := p.or()
	if !ok {
		return nil, false
	}
	if p.op(":=") {
		return nil, false
	}
	if !p.word("if") {
		return body, true
	}
	p.next()
	condition, ok := p.or()
	if !ok || !p.word("else") {
		return nil, false
	}
	p.next()
	other, ok := p.test()
	if !ok {
		return nil, false
	}
	return &pyNode{kind: nodeOther, kids: []*pyNode{body, condition, other}}, true
}

// or parses boolean or, and, and not.
func (p *pyParser) or() (*pyNode, bool) {
	left, ok := p.and()
	for ok && p.word("or") {
		p.next()
		var right *pyNode
		right, ok = p.and()
		left = &pyNode{kind: nodeOther, kids: []*pyNode{left, right}}
	}
	return left, ok
}

func (p *pyParser) and() (*pyNode, bool) {
	left, ok := p.not()
	for ok && p.word("and") {
		p.next()
		var right *pyNode
		right, ok = p.not()
		left = &pyNode{kind: nodeOther, kids: []*pyNode{left, right}}
	}
	return left, ok
}

func (p *pyParser) not() (*pyNode, bool) {
	defer func() { p.nest-- }()
	if !p.deeper() {
		return nil, false
	}
	if p.word("not") {
		p.next()
		inner, ok := p.not()
		return &pyNode{kind: nodeOther, kids: []*pyNode{inner}}, ok
	}
	return p.comparison()
}

// comparison parses chained comparisons, including in, not in, is and is not.
func (p *pyParser) comparison() (*pyNode, bool) {
	left, ok := p.binary(0)
	if !ok {
		return nil, false
	}
	node := left
	for {
		t := p.peek()
		switch {
		case t.kind == pyOp && (t.text == "<" || t.text == ">" || t.text == "==" || t.text == ">=" || t.text == "<=" || t.text == "!="):
			p.next()
		case t.kind == pyName && t.text == "in":
			p.next()
		case t.kind == pyName && t.text == "not":
			p.next()
			if !p.word("in") {
				return nil, false
			}
			p.next()
		case t.kind == pyName && t.text == "is":
			p.next()
			if p.word("not") {
				p.next()
			}
		default:
			return node, true
		}
		right, ok := p.binary(0)
		if !ok {
			return nil, false
		}
		node = &pyNode{kind: nodeOther, kids: []*pyNode{node, right}}
	}
}

// Binary operator tiers from loosest to tightest: |, ^, &, shifts, additive, multiplicative.
var binaryTiers = [][]string{{"|"}, {"^"}, {"&"}, {"<<", ">>"}, {"+", "-"}, {"*", "@", "/", "%", "//"}}

// binary parses the binary operator tier at level and those binding tighter.
func (p *pyParser) binary(level int) (*pyNode, bool) {
	if level == len(binaryTiers) {
		return p.factor()
	}
	left, ok := p.binary(level + 1)
	for ok {
		t := p.peek()
		if t.kind != pyOp || !contains(binaryTiers[level], t.text) {
			break
		}
		p.next()
		var right *pyNode
		right, ok = p.binary(level + 1)
		left = &pyNode{kind: nodeOther, kids: []*pyNode{left, right}}
	}
	return left, ok
}

func contains(list []string, text string) bool {
	for _, item := range list {
		if item == text {
			return true
		}
	}
	return false
}

// factor parses unary operators and the power operator.
func (p *pyParser) factor() (*pyNode, bool) {
	defer func() { p.nest-- }()
	if !p.deeper() {
		return nil, false
	}
	if p.op("+") || p.op("-") || p.op("~") {
		p.next()
		inner, ok := p.factor()
		return &pyNode{kind: nodeOther, kids: []*pyNode{inner}}, ok
	}
	if p.word("await") {
		return nil, false
	}
	base, ok := p.primary()
	if ok && p.eat("**") {
		var exponent *pyNode
		exponent, ok = p.factor()
		base = &pyNode{kind: nodeOther, kids: []*pyNode{base, exponent}}
	}
	return base, ok
}

// primary parses an atom followed by calls, subscripts and attribute accesses.
func (p *pyParser) primary() (*pyNode, bool) {
	node, ok := p.atom()
	for ok {
		switch {
		case p.eat("."):
			t := p.next()
			if t.kind != pyName || pyKeywords[t.text] {
				return nil, false
			}
			node = &pyNode{kind: nodeAttr, name: t.text, kids: []*pyNode{node}}
		case p.eat("("):
			args, good := p.arguments()
			if !good {
				return nil, false
			}
			node = &pyNode{kind: nodeOther, kids: append([]*pyNode{node}, args...)}
		case p.eat("["):
			index, good := p.subscripts()
			if !good {
				return nil, false
			}
			node = &pyNode{kind: nodeSubscript, kids: append([]*pyNode{node}, index...)}
		default:
			return node, true
		}
	}
	return nil, false
}

// arguments parses a call's arguments up to the closing parenthesis; a generator argument fails the parse.
func (p *pyParser) arguments() ([]*pyNode, bool) {
	var out []*pyNode
	for !p.eat(")") {
		switch {
		case p.eat("**"), p.eat("*"):
		case p.peek().kind == pyName && p.tokens[p.at+1].kind == pyOp && p.tokens[p.at+1].text == "=":
			if pyKeywords[p.peek().text] {
				return nil, false
			}
			p.at += 2
		}
		value, ok := p.test()
		if !ok || p.word("for") || p.word("async") {
			return nil, false
		}
		out = append(out, value)
		if !p.eat(",") {
			if !p.eat(")") {
				return nil, false
			}
			return out, true
		}
	}
	return out, true
}

// subscripts parses an index or slice list up to the closing bracket.
func (p *pyParser) subscripts() ([]*pyNode, bool) {
	var out []*pyNode
	for !p.eat("]") {
		for {
			if p.op(":") || p.op(",") || p.op("]") {
				if !p.eat(":") {
					break
				}
				continue
			}
			part, ok := p.item()
			if !ok {
				return nil, false
			}
			out = append(out, part)
			if !p.eat(":") {
				break
			}
		}
		if !p.eat(",") {
			if !p.eat("]") {
				return nil, false
			}
			return out, true
		}
	}
	return out, true
}

// atom parses a name, number, string run, ellipsis, or a parenthesized, list, dict or set display; comprehensions fail the parse.
func (p *pyParser) atom() (*pyNode, bool) {
	t := p.next()
	switch t.kind {
	case pyName:
		switch {
		case t.text == "None" || t.text == "True" || t.text == "False":
			return &pyNode{kind: nodeOther}, true
		case pyKeywords[t.text]:
			return nil, false
		}
		return &pyNode{kind: nodeName, name: t.text}, true
	case pyNumber:
		return &pyNode{kind: nodeOther}, true
	case pyString:
		node := &pyNode{kind: nodeOther}
		for {
			if strings.Contains(t.prefix, "f") {
				fields, ok := fieldsOf(t.text)
				if !ok {
					return nil, false
				}
				node.kids = append(node.kids, fields...)
			}
			if p.peek().kind != pyString {
				return node, true
			}
			t = p.next()
		}
	case pyOp:
		switch t.text {
		case "...":
			return &pyNode{kind: nodeOther}, true
		case "(":
			return p.display(")", true)
		case "[":
			return p.display("]", false)
		case "{":
			return p.braces()
		}
	}
	return nil, false
}

// display parses the inside of a parenthesized expression, tuple, or list display up to close.
func (p *pyParser) display(close string, parens bool) (*pyNode, bool) {
	if p.eat(close) {
		return &pyNode{kind: nodeSequence}, true
	}
	first, ok := p.item()
	if !ok || p.word("for") || p.word("async") {
		return nil, false
	}
	if parens && p.eat(close) {
		return first, true
	}
	out := &pyNode{kind: nodeSequence, kids: []*pyNode{first}}
	for p.eat(",") {
		if p.op(close) {
			break
		}
		next, ok := p.item()
		if !ok {
			return nil, false
		}
		out.kids = append(out.kids, next)
	}
	if !p.eat(close) {
		return nil, false
	}
	return out, true
}

// braces parses a dict or set display; neither can be an assignment target.
func (p *pyParser) braces() (*pyNode, bool) {
	out := &pyNode{kind: nodeOther}
	for !p.eat("}") {
		if p.eat("**") {
			value, ok := p.binary(0)
			if !ok {
				return nil, false
			}
			out.kids = append(out.kids, value)
		} else {
			key, ok := p.item()
			if !ok {
				return nil, false
			}
			out.kids = append(out.kids, key)
			if p.eat(":") {
				value, ok := p.test()
				if !ok {
					return nil, false
				}
				out.kids = append(out.kids, value)
			}
		}
		if p.word("for") || p.word("async") {
			return nil, false
		}
		if !p.eat(",") {
			if !p.eat("}") {
				return nil, false
			}
			return out, true
		}
	}
	return out, true
}

// fieldsOf parses the replacement fields of an f-string body into the expressions they evaluate, including fields nested in format
// specs. Literal text is data; a field that does not parse fails the whole cell.
func fieldsOf(body string) ([]*pyNode, bool) {
	var out []*pyNode
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '}':
			if i+1 < len(body) && body[i+1] == '}' {
				i++
			}
			continue
		case '{':
			if i+1 < len(body) && body[i+1] == '{' {
				i++
				continue
			}
		default:
			continue
		}
		end, ok := fieldEnd(body, i+1)
		if !ok {
			return nil, false
		}
		expr, spec := splitField(body[i+1 : end])
		node, ok := pyExpression(expr)
		if !ok {
			return nil, false
		}
		out = append(out, node)
		if spec != "" {
			nested, ok := fieldsOf(spec)
			if !ok {
				return nil, false
			}
			out = append(out, nested...)
		}
		i = end
	}
	return out, true
}

// fieldEnd returns the index of the brace closing the replacement field that starts at from, skipping nested brackets and quotes.
func fieldEnd(body string, from int) (int, bool) {
	depth := 0
	for i := from; i < len(body); i++ {
		switch c := body[i]; c {
		case '\'', '"':
			closing := strings.IndexByte(body[i+1:], c)
			if closing < 0 {
				return 0, false
			}
			i += closing + 1
		case '(', '[', '{':
			depth++
		case ')', ']':
			depth--
		case '}':
			if depth == 0 {
				return i, true
			}
			depth--
		}
	}
	return 0, false
}

// splitField separates a replacement field into its expression and its format spec, dropping a conversion and a trailing debug "=".
func splitField(field string) (string, string) {
	depth := 0
	expr, spec := field, ""
	for i := 0; i < len(field); i++ {
		switch c := field[i]; c {
		case '\'', '"':
			if closing := strings.IndexByte(field[i+1:], c); closing >= 0 {
				i += closing + 1
			}
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case '!':
			if depth == 0 && (i+1 >= len(field) || field[i+1] != '=') {
				expr = field[:i]
				if colon := strings.IndexByte(field[i:], ':'); colon >= 0 {
					spec = field[i+colon+1:]
				}
				goto split
			}
		case ':':
			if depth == 0 {
				expr, spec = field[:i], field[i+1:]
				goto split
			}
		}
	}
split:
	trimmed := strings.TrimRight(expr, " \t\n")
	if strings.HasSuffix(trimmed, "=") && !strings.HasSuffix(trimmed, "==") && !strings.HasSuffix(trimmed, "!=") &&
		!strings.HasSuffix(trimmed, "<=") && !strings.HasSuffix(trimmed, ">=") {
		expr = trimmed[:len(trimmed)-1]
	}
	return expr, spec
}

// pyExpression parses one expression on its own, as an f-string field evaluates it.
func pyExpression(text string) (*pyNode, bool) {
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	tokens, ok := pyTokenize("(" + text + ")")
	if !ok {
		return nil, false
	}
	p := &pyParser{tokens: tokens}
	node, ok := p.list()
	if !ok || p.next().kind != pyNewline || p.next().kind != pyEnd {
		return nil, false
	}
	return node, true
}
