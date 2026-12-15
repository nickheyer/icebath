package chat

import (
	"fmt"
	"strings"
)

// expr represents a template expression AST node.
type expr interface{}

type (
	literal struct{ v any }
	name    struct{ n string }
	listLit struct {
		items []expr
		tuple bool
	}
	dictLit struct{ keys, values []expr }
	attr    struct {
		obj  expr
		name string
	}
	index struct{ obj, key expr }
	slice struct {
		obj               expr
		start, stop, step expr
	}
	keyword struct {
		name string
		v    expr
	}
	callExpr struct {
		fn     expr
		args   []expr
		kwargs []keyword
	}
	filterExpr struct {
		obj    expr
		name   string
		args   []expr
		kwargs []keyword
	}
	testExpr struct {
		obj     expr
		name    string
		args    []expr
		negated bool
	}
	unary struct {
		op string
		x  expr
	}
	binary struct {
		op   string
		l, r expr
	}
	cond struct{ test, yes, no expr }
)

// node represents a template statement AST node.
type node interface{}

type (
	textNode   struct{ s string }
	outputNode struct{ e expr }
	ifNode     struct {
		conds  []expr
		bodies [][]node
		els    []node
	}
	forNode struct {
		targets   []string
		iter      expr
		filter    expr
		body, els []node
		recursive bool
	}
	setNode struct {
		names []string
		attr  *attr
		value expr
		body  []node
		block bool
	}
	param struct {
		name string
		def  expr
	}
	macroNode struct {
		name   string
		params []param
		body   []node
	}
	callBlock struct {
		call   callExpr
		params []param
		body   []node
	}
	filterBlock struct {
		filters []filterExpr
		body    []node
	}
	withNode struct {
		names  []string
		values []expr
		body   []node
	}
	doNode       struct{ e expr }
	breakNode    struct{}
	continueNode struct{}
)

// parser parses lexed template chunks into AST statement nodes.
type parser struct {
	chunks []chunk
	at     int
	// toks stores the tokens for the tag currently being parsed.
	toks []token
	pos  int
	line int
	// depth tracks current block and expression nesting across tags.
	depth int
}

// deeper increments parser nesting depth and returns a decrement callback. Every recursive parser path goes through a block,
// expression, not, or unary sign so deeply nested input cannot overflow the stack.
func (p *parser) deeper() (func(), error) {
	if p.depth++; p.depth > maxDepth {
		return nil, limitError(fmt.Sprintf("line %d: the template is nested more than %d levels deep", p.line, maxDepth))
	}
	return func() { p.depth-- }, nil
}

// parseTemplate parses chunks into a slice of top-level template AST nodes.
func parseTemplate(chunks []chunk) ([]node, error) {
	p := &parser{chunks: chunks}
	body, end, err := p.block(nil)
	if err != nil {
		return nil, err
	}
	if end != "" {
		return nil, fmt.Errorf("chat: line %d: unexpected closing tag %q", p.line, end)
	}
	return body, nil
}

// block parses statements until encountering a tag starting with one of ends (or EOF if ends is empty).
func (p *parser) block(ends []string) ([]node, string, error) {
	shallower, err := p.deeper()
	if err != nil {
		return nil, "", err
	}
	defer shallower()
	var out []node
	for p.at < len(p.chunks) {
		c := p.chunks[p.at]
		p.at++
		p.line = c.line
		switch c.kind {
		case 't':
			if c.body != "" {
				out = append(out, textNode{c.body})
			}
		case 'c':
		case 'v':
			if err := p.load(c.body); err != nil {
				return nil, "", err
			}
			e, err := p.expr()
			if err != nil {
				return nil, "", err
			}
			if err := p.done(); err != nil {
				return nil, "", err
			}
			out = append(out, outputNode{e})
		case 'b':
			if err := p.load(c.body); err != nil {
				return nil, "", err
			}
			word := p.peek().text
			for _, end := range ends {
				if word == end {
					p.pos++
					return out, word, nil
				}
			}
			n, err := p.statement(word)
			if err != nil {
				return nil, "", err
			}
			if n != nil {
				out = append(out, n)
			}
		}
	}
	if len(ends) > 0 {
		return nil, "", fmt.Errorf("chat: unexpected EOF before %s", strings.Join(ends, " or "))
	}
	return out, "", nil
}

func (p *parser) load(body string) error {
	toks, err := lexExpr(body)
	if err != nil {
		return fmt.Errorf("line %d: %w", p.line, err)
	}
	p.toks, p.pos = toks, 0
	return nil
}

func (p *parser) peek() token { return p.toks[p.pos] }

func (p *parser) next() token {
	t := p.toks[p.pos]
	if t.kind != 'e' {
		p.pos++
	}
	return t
}

// accept consumes the next token if it is an operator or identifier matching text.
func (p *parser) accept(text string) bool {
	t := p.peek()
	if (t.kind == 'o' || t.kind == 'n') && t.text == text {
		p.pos++
		return true
	}
	return false
}

func (p *parser) expect(text string) error {
	if !p.accept(text) {
		return p.fail("expected %q, found %q", text, p.peek().text)
	}
	return nil
}

func (p *parser) fail(format string, args ...any) error {
	return fmt.Errorf("chat: line %d: %s", p.line, fmt.Sprintf(format, args...))
}

// done verifies no unconsumed tokens remain in the current tag.
func (p *parser) done() error {
	if p.peek().kind != 'e' {
		return p.fail("unexpected token %q in tag", p.peek().text)
	}
	return nil
}

func (p *parser) ident() (string, error) {
	t := p.next()
	if t.kind != 'n' {
		return "", p.fail("expected identifier, got %q", t.text)
	}
	return t.text, nil
}

// statement parses one block statement through its matching end tag.
func (p *parser) statement(word string) (node, error) {
	p.pos++
	switch word {
	case "if":
		return p.ifStatement()
	case "for":
		return p.forStatement()
	case "set":
		return p.setStatement()
	case "macro":
		return p.macroStatement()
	case "call":
		return p.callStatement()
	case "filter":
		return p.filterStatement()
	case "with":
		return p.withStatement()
	case "do":
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		return doNode{e}, p.done()
	case "break":
		return breakNode{}, p.done()
	case "continue":
		return continueNode{}, p.done()
	case "generation":
		if err := p.done(); err != nil {
			return nil, err
		}
		body, _, err := p.block([]string{"endgeneration"})
		if err != nil {
			return nil, err
		}
		return withNode{body: body}, nil
	case "raw":
		if err := p.done(); err != nil {
			return nil, err
		}
		body, _, err := p.block([]string{"endraw"})
		return withNode{body: body}, err
	}
	return nil, p.fail("unknown statement %q", word)
}

func (p *parser) ifStatement() (node, error) {
	n := ifNode{}
	test, err := p.expr()
	if err != nil {
		return nil, err
	}
	if err := p.done(); err != nil {
		return nil, err
	}
	for {
		body, end, err := p.block([]string{"elif", "else", "endif"})
		if err != nil {
			return nil, err
		}
		n.conds, n.bodies = append(n.conds, test), append(n.bodies, body)
		switch end {
		case "elif":
			if test, err = p.expr(); err != nil {
				return nil, err
			}
			if err := p.done(); err != nil {
				return nil, err
			}
			continue
		case "else":
			if err := p.done(); err != nil {
				return nil, err
			}
			if n.els, _, err = p.block([]string{"endif"}); err != nil {
				return nil, err
			}
		}
		return n, nil
	}
}

func (p *parser) targets() ([]string, error) {
	paren := p.accept("(")
	var names []string
	for {
		n, err := p.ident()
		if err != nil {
			return nil, err
		}
		names = append(names, n)
		if !p.accept(",") {
			break
		}
		if t := p.peek(); t.kind != 'n' || t.text == "in" {
			break
		}
	}
	if paren {
		if err := p.expect(")"); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func (p *parser) forStatement() (node, error) {
	targets, err := p.targets()
	if err != nil {
		return nil, err
	}
	if err := p.expect("in"); err != nil {
		return nil, err
	}
	iter, err := p.orExpr()
	if err != nil {
		return nil, err
	}
	n := forNode{targets: targets, iter: iter}
	if p.accept("if") {
		if n.filter, err = p.orExpr(); err != nil {
			return nil, err
		}
	}
	n.recursive = p.accept("recursive")
	if err := p.done(); err != nil {
		return nil, err
	}
	body, end, err := p.block([]string{"else", "endfor"})
	if err != nil {
		return nil, err
	}
	n.body = body
	if end == "else" {
		if n.els, _, err = p.block([]string{"endfor"}); err != nil {
			return nil, err
		}
	}
	return n, nil
}

func (p *parser) setStatement() (node, error) {
	first, err := p.ident()
	if err != nil {
		return nil, err
	}
	n := setNode{names: []string{first}}
	if p.accept(".") {
		field, err := p.ident()
		if err != nil {
			return nil, err
		}
		n.attr = &attr{obj: name{first}, name: field}
	}
	for p.accept(",") {
		more, err := p.ident()
		if err != nil {
			return nil, err
		}
		n.names = append(n.names, more)
	}
	if p.accept("=") {
		if n.value, err = p.tuple(); err != nil {
			return nil, err
		}
		return n, p.done()
	}
	var filters []filterExpr
	for p.accept("|") {
		f, err := p.filterCall(nil)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)
	}
	if err := p.done(); err != nil {
		return nil, err
	}
	body, _, err := p.block([]string{"endset"})
	if err != nil {
		return nil, err
	}
	if len(filters) > 0 {
		body = []node{filterBlock{filters: filters, body: body}}
	}
	n.body, n.block = body, true
	return n, nil
}

func (p *parser) params() ([]param, error) {
	var out []param
	if !p.accept("(") {
		return nil, nil
	}
	for !p.accept(")") {
		n, err := p.ident()
		if err != nil {
			return nil, err
		}
		pm := param{name: n}
		if p.accept("=") {
			if pm.def, err = p.expr(); err != nil {
				return nil, err
			}
		}
		out = append(out, pm)
		if !p.accept(",") {
			if err := p.expect(")"); err != nil {
				return nil, err
			}
			break
		}
	}
	return out, nil
}

func (p *parser) macroStatement() (node, error) {
	n, err := p.ident()
	if err != nil {
		return nil, err
	}
	params, err := p.params()
	if err != nil {
		return nil, err
	}
	if err := p.done(); err != nil {
		return nil, err
	}
	body, _, err := p.block([]string{"endmacro"})
	if err != nil {
		return nil, err
	}
	return macroNode{name: n, params: params, body: body}, nil
}

func (p *parser) callStatement() (node, error) {
	var params []param
	var err error
	if p.peek().text == "(" {
		if params, err = p.params(); err != nil {
			return nil, err
		}
	}
	e, err := p.primary()
	if err != nil {
		return nil, err
	}
	e, err = p.postfix(e)
	if err != nil {
		return nil, err
	}
	c, ok := e.(callExpr)
	if !ok {
		return nil, p.fail("call block requires a call expression")
	}
	if err := p.done(); err != nil {
		return nil, err
	}
	body, _, err := p.block([]string{"endcall"})
	if err != nil {
		return nil, err
	}
	return callBlock{call: c, params: params, body: body}, nil
}

func (p *parser) filterStatement() (node, error) {
	var filters []filterExpr
	for {
		f, err := p.filterCall(nil)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)
		if !p.accept("|") {
			break
		}
	}
	if err := p.done(); err != nil {
		return nil, err
	}
	body, _, err := p.block([]string{"endfilter"})
	if err != nil {
		return nil, err
	}
	return filterBlock{filters: filters, body: body}, nil
}

func (p *parser) withStatement() (node, error) {
	n := withNode{}
	for p.peek().kind == 'n' {
		target, err := p.ident()
		if err != nil {
			return nil, err
		}
		if err := p.expect("="); err != nil {
			return nil, err
		}
		v, err := p.expr()
		if err != nil {
			return nil, err
		}
		n.names, n.values = append(n.names, target), append(n.values, v)
		if !p.accept(",") {
			break
		}
	}
	if err := p.done(); err != nil {
		return nil, err
	}
	body, _, err := p.block([]string{"endwith"})
	n.body = body
	return n, err
}

// tuple parses a single expression or a comma-separated implicit tuple.
func (p *parser) tuple() (expr, error) {
	first, err := p.expr()
	if err != nil {
		return nil, err
	}
	if p.peek().text != "," || p.peek().kind != 'o' {
		return first, nil
	}
	items := []expr{first}
	for p.accept(",") {
		if t := p.peek(); t.kind == 'e' {
			break
		}
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		items = append(items, e)
	}
	return listLit{items: items, tuple: true}, nil
}

// expr parses a ternary conditional expression: or ['if' or ['else' expr]].
func (p *parser) expr() (expr, error) {
	shallower, err := p.deeper()
	if err != nil {
		return nil, err
	}
	defer shallower()
	e, err := p.orExpr()
	if err != nil {
		return nil, err
	}
	for p.accept("if") {
		test, err := p.orExpr()
		if err != nil {
			return nil, err
		}
		c := cond{test: test, yes: e}
		if p.accept("else") {
			if c.no, err = p.expr(); err != nil {
				return nil, err
			}
		}
		e = c
	}
	return e, nil
}

func (p *parser) orExpr() (expr, error) {
	l, err := p.andExpr()
	if err != nil {
		return nil, err
	}
	for p.accept("or") {
		r, err := p.andExpr()
		if err != nil {
			return nil, err
		}
		l = binary{"or", l, r}
	}
	return l, nil
}

func (p *parser) andExpr() (expr, error) {
	l, err := p.notExpr()
	if err != nil {
		return nil, err
	}
	for p.accept("and") {
		r, err := p.notExpr()
		if err != nil {
			return nil, err
		}
		l = binary{"and", l, r}
	}
	return l, nil
}

func (p *parser) notExpr() (expr, error) {
	if p.accept("not") {
		shallower, err := p.deeper()
		if err != nil {
			return nil, err
		}
		defer shallower()
		x, err := p.notExpr()
		if err != nil {
			return nil, err
		}
		return unary{"not", x}, nil
	}
	return p.compare()
}

func (p *parser) compare() (expr, error) {
	l, err := p.math1()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		op := ""
		switch {
		case t.kind == 'o' && (t.text == "==" || t.text == "!=" || t.text == "<" || t.text == ">" || t.text == "<=" || t.text == ">="):
			op = t.text
			p.pos++
		case t.kind == 'n' && t.text == "in":
			op = "in"
			p.pos++
		case t.kind == 'n' && t.text == "not" && p.toks[p.pos+1].kind == 'n' && p.toks[p.pos+1].text == "in":
			op = "notin"
			p.pos += 2
		default:
			return l, nil
		}
		r, err := p.math1()
		if err != nil {
			return nil, err
		}
		l = binary{op, l, r}
	}
}

func (p *parser) math1() (expr, error) {
	l, err := p.concat()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.kind != 'o' || t.text != "+" && t.text != "-" {
			return l, nil
		}
		p.pos++
		r, err := p.concat()
		if err != nil {
			return nil, err
		}
		l = binary{t.text, l, r}
	}
}

func (p *parser) concat() (expr, error) {
	l, err := p.math2()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == 'o' && p.peek().text == "~" {
		p.pos++
		r, err := p.math2()
		if err != nil {
			return nil, err
		}
		l = binary{"~", l, r}
	}
	return l, nil
}

func (p *parser) math2() (expr, error) {
	l, err := p.pow()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.kind != 'o' || t.text != "*" && t.text != "/" && t.text != "//" && t.text != "%" {
			return l, nil
		}
		p.pos++
		r, err := p.pow()
		if err != nil {
			return nil, err
		}
		l = binary{t.text, l, r}
	}
}

func (p *parser) pow() (expr, error) {
	l, err := p.unaryExpr(true)
	if err != nil {
		return nil, err
	}
	for p.peek().kind == 'o' && p.peek().text == "**" {
		p.pos++
		r, err := p.unaryExpr(true)
		if err != nil {
			return nil, err
		}
		l = binary{"**", l, r}
	}
	return l, nil
}

func (p *parser) unaryExpr(withFilter bool) (expr, error) {
	var e expr
	var err error
	if t := p.peek(); t.kind == 'o' && (t.text == "-" || t.text == "+") {
		p.pos++
		shallower, err := p.deeper()
		if err != nil {
			return nil, err
		}
		defer shallower()
		x, err := p.unaryExpr(false)
		if err != nil {
			return nil, err
		}
		e = unary{t.text, x}
	} else {
		if e, err = p.primary(); err != nil {
			return nil, err
		}
	}
	if e, err = p.postfix(e); err != nil {
		return nil, err
	}
	if withFilter {
		return p.filters(e)
	}
	return e, nil
}

// postfix parses attribute, subscript, and call suffixes on e.
func (p *parser) postfix(e expr) (expr, error) {
	for {
		t := p.peek()
		if t.kind != 'o' {
			return e, nil
		}
		switch t.text {
		case ".":
			p.pos++
			n := p.next()
			if n.kind != 'n' && n.kind != 'i' {
				return nil, p.fail("expected attribute name after '.'")
			}
			if n.kind == 'i' {
				e = index{e, literal{n.num}}
			} else {
				e = attr{e, n.text}
			}
		case "[":
			p.pos++
			s, err := p.subscript(e)
			if err != nil {
				return nil, err
			}
			e = s
		case "(":
			p.pos++
			c, err := p.arguments(e)
			if err != nil {
				return nil, err
			}
			e = c
		default:
			return e, nil
		}
	}
}

func (p *parser) subscript(obj expr) (expr, error) {
	var parts [3]expr
	slot, sliced := 0, false
	for {
		t := p.peek()
		if t.kind == 'o' && t.text == "]" {
			p.pos++
			break
		}
		if t.kind == 'o' && t.text == ":" {
			p.pos++
			slot++
			sliced = true
			if slot > 2 {
				return nil, p.fail("slice supports at most three components")
			}
			continue
		}
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		parts[slot] = e
	}
	if !sliced {
		return index{obj, parts[0]}, nil
	}
	return slice{obj, parts[0], parts[1], parts[2]}, nil
}

func (p *parser) arguments(fn expr) (callExpr, error) {
	c := callExpr{fn: fn}
	for !p.accept(")") {
		if p.peek().kind == 'o' && p.peek().text == "*" {
			p.pos++
			e, err := p.expr()
			if err != nil {
				return c, err
			}
			c.args = append(c.args, unary{"*", e})
		} else if p.peek().kind == 'n' && p.toks[p.pos+1].kind == 'o' && p.toks[p.pos+1].text == "=" {
			n := p.next().text
			p.pos++
			e, err := p.expr()
			if err != nil {
				return c, err
			}
			c.kwargs = append(c.kwargs, keyword{n, e})
		} else {
			e, err := p.expr()
			if err != nil {
				return c, err
			}
			c.args = append(c.args, e)
		}
		if !p.accept(",") {
			if err := p.expect(")"); err != nil {
				return c, err
			}
			break
		}
	}
	return c, nil
}

// filters parses chained filter pipes ('|') and 'is' test expressions.
func (p *parser) filters(e expr) (expr, error) {
	for {
		switch {
		case p.accept("|"):
			f, err := p.filterCall(e)
			if err != nil {
				return nil, err
			}
			e = f
		case p.peek().kind == 'n' && p.peek().text == "is":
			p.pos++
			t := testExpr{obj: e}
			t.negated = p.accept("not")
			n := p.next()
			if n.kind != 'n' {
				return nil, p.fail("expected test name after 'is'")
			}
			t.name = n.text
			if p.accept("(") {
				c, err := p.arguments(nil)
				if err != nil {
					return nil, err
				}
				t.args = c.args
			} else if next := p.peek(); next.kind == 's' || next.kind == 'i' || next.kind == 'f' ||
				next.kind == 'n' && next.text != "and" && next.text != "or" && next.text != "else" && next.text != "if" && next.text != "in" &&
					next.text != "is" && next.text != "not" {
				arg, err := p.primary()
				if err != nil {
					return nil, err
				}
				if arg, err = p.postfix(arg); err != nil {
					return nil, err
				}
				t.args = []expr{arg}
			}
			e = t
		default:
			return e, nil
		}
	}
}

func (p *parser) filterCall(obj expr) (filterExpr, error) {
	n, err := p.ident()
	if err != nil {
		return filterExpr{}, err
	}
	for p.accept(".") {
		more, err := p.ident()
		if err != nil {
			return filterExpr{}, err
		}
		n += "." + more
	}
	f := filterExpr{obj: obj, name: n}
	if p.accept("(") {
		c, err := p.arguments(nil)
		if err != nil {
			return f, err
		}
		f.args, f.kwargs = c.args, c.kwargs
	}
	return f, nil
}

func (p *parser) primary() (expr, error) {
	t := p.next()
	switch t.kind {
	case 'i':
		return literal{t.num}, nil
	case 'f':
		return literal{t.flt}, nil
	case 's':
		if p.peek().kind != 's' {
			return literal{t.str}, nil
		}
		var s strings.Builder
		s.WriteString(t.str)
		for p.peek().kind == 's' {
			s.WriteString(p.next().str)
		}
		return literal{s.String()}, nil
	case 'n':
		switch t.text {
		case "true", "True":
			return literal{true}, nil
		case "false", "False":
			return literal{false}, nil
		case "none", "None":
			return literal{nil}, nil
		}
		return name{t.text}, nil
	case 'o':
		switch t.text {
		case "(":
			if p.accept(")") {
				return listLit{tuple: true}, nil
			}
			e, err := p.expr()
			if err != nil {
				return nil, err
			}
			if p.accept(")") {
				return e, nil
			}
			items := []expr{e}
			for p.accept(",") {
				if p.peek().text == ")" {
					break
				}
				e, err := p.expr()
				if err != nil {
					return nil, err
				}
				items = append(items, e)
			}
			if err := p.expect(")"); err != nil {
				return nil, err
			}
			return listLit{items: items, tuple: true}, nil
		case "[":
			l := listLit{}
			for !p.accept("]") {
				e, err := p.expr()
				if err != nil {
					return nil, err
				}
				l.items = append(l.items, e)
				if !p.accept(",") {
					if err := p.expect("]"); err != nil {
						return nil, err
					}
					break
				}
			}
			return l, nil
		case "{":
			d := dictLit{}
			for !p.accept("}") {
				k, err := p.expr()
				if err != nil {
					return nil, err
				}
				if err := p.expect(":"); err != nil {
					return nil, err
				}
				v, err := p.expr()
				if err != nil {
					return nil, err
				}
				d.keys, d.values = append(d.keys, k), append(d.values, v)
				if !p.accept(",") {
					if err := p.expect("}"); err != nil {
						return nil, err
					}
					break
				}
			}
			return d, nil
		}
	}
	return nil, p.fail("unexpected token %q at start of expression", t.text)
}
