package pyast

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Digits of the longest decimal integer literal CPython converts (sys.int_info.default_max_str_digits)
const maxIntDigits = 4300

// Arguments of a call: the positional ones, starred ones included, and the keywords
type callArgs struct {
	args, keywords []*Node
}

// expressions: expression (',' expression)* [','], a Tuple when a comma is read
func (p *parser) expressions() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.tupleOf(p.expression)
}

// star_expressions: star_expression (',' star_expression)* [','], a Tuple when a comma is read
func (p *parser) starExpressions() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.tupleOf(p.starExpression)
}

// elem, or the Tuple of elem (',' elem)+ [','] | elem ','. CPython reads the elements after the first in a loop of a group, two rule
// levels below the first
func (p *parser) tupleOf(elem func() *Node) *Node {
	start := p.pos
	a := elem()
	if a == nil {
		return nil
	}
	if !p.is(",") {
		return a
	}
	elts := []*Node{a}
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	for p.op(",") != nil {
		after := p.pos
		if !p.enter(1) {
			return nil
		}
		b := elem()
		p.leave(1)
		if b == nil {
			p.pos = after
			break
		}
		elts = append(elts, b)
	}
	return p.withCtx(Tuple, start, Load, elts)
}

// expression (memo): invalid_expression | invalid_legacy_expression | disjunction 'if' disjunction 'else' expression | disjunction |
// lambdef
func (p *parser) expression() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleExpression, func() *Node {
		start := p.pos
		if p.invalid {
			p.invalidExpression()
			p.pos = start
			p.invalidLegacyExpression()
			p.pos = start
			if p.err != nil {
				return nil
			}
		}
		return p.expressionAlternatives()
	})
}

// expression_without_invalid: the alternatives of expression with no invalid_* rule tried under them
func (p *parser) expressionWithoutInvalid() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	saved := p.invalid
	p.invalid = false
	defer func() { p.invalid = saved }()
	return p.expressionAlternatives()
}

// disjunction 'if' disjunction 'else' expression | disjunction | lambdef
func (p *parser) expressionAlternatives() *Node {
	start := p.pos
	if a := p.disjunction(); a != nil {
		mark := p.pos
		if p.word("if") != nil {
			if b := p.disjunction(); b != nil && p.word("else") != nil {
				if c := p.expression(); c != nil {
					return p.make(IfExp, start, one(b), one(a), one(c))
				}
			}
		}
		p.pos = mark
		return a
	}
	p.pos = start
	return p.lambdef()
}

// yield_expr: 'yield' 'from' expression | 'yield' [star_expressions]
func (p *parser) yieldExpr() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("yield") == nil {
		return nil
	}
	mark := p.pos
	if p.word("from") != nil {
		if a := p.expression(); a != nil {
			return p.make(YieldFrom, start, one(a))
		}
	}
	p.pos = mark
	value := p.starExpressions()
	return p.make(Yield, start, one(value))
}

// star_expression (memo): '*' bitwise_or | expression
func (p *parser) starExpression() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleStarExpression, func() *Node {
		return p.starred(p.expression)
	})
}

// '*' bitwise_or as a Starred, else other
func (p *parser) starred(other func() *Node) *Node {
	start := p.pos
	if p.op("*") != nil {
		if a := p.bitwiseOr(); a != nil {
			return p.withCtx(Starred, start, Load, one(a))
		}
		p.pos = start
		return nil
	}
	return other()
}

// star_named_expressions: ','.star_named_expression+ [',']
func (p *parser) starNamedExpressions() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	es := p.gather(",", p.starNamedExpression)
	if es != nil {
		p.op(",")
	}
	return es
}

// star_named_expression: '*' bitwise_or | named_expression
func (p *parser) starNamedExpression() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.starred(p.namedExpression)
}

// assignment_expression: NAME ':=' ~ expression
func (p *parser) assignmentExpression() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	t := p.name()
	if t == nil || p.op(":=") == nil {
		p.pos = start
		return nil
	}
	value := p.expression()
	if value == nil {
		p.pos = start
		return nil
	}
	return p.make(NamedExpr, start, one(p.nameExpr(t, Store)), one(value))
}

// named_expression: assignment_expression | invalid_named_expression | expression !':='
func (p *parser) namedExpression() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if n := p.assignmentExpression(); n != nil {
		return n
	}
	if p.invalid {
		p.invalidNamedExpression()
		p.pos = start
		if p.err != nil {
			return nil
		}
	}
	if e := p.expression(); e != nil && !p.is(":=") {
		return e
	}
	p.pos = start
	return nil
}

// ( assignment_expression | expression !':=' ), the element of a generator expression and a positional argument
func (p *parser) assignmentOrExpression() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if n := p.assignmentExpression(); n != nil {
		return n
	}
	if e := p.expression(); e != nil && !p.is(":=") {
		return e
	}
	p.pos = start
	return nil
}

// disjunction (memo): conjunction ('or' conjunction)+ | conjunction
func (p *parser) disjunction() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleDisjunction, func() *Node {
		return p.boolOp("or", Or, p.conjunction)
	})
}

// conjunction (memo): inversion ('and' inversion)+ | inversion
func (p *parser) conjunction() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleConjunction, func() *Node {
		return p.boolOp("and", And, p.inversion)
	})
}

// operand (word operand)+ as a BoolOp of op, or the one operand. CPython reads the operands after the first in a loop of a group, two
// rule levels below the first
func (p *parser) boolOp(word string, op Kind, operand func() *Node) *Node {
	start := p.pos
	a := operand()
	if a == nil {
		return nil
	}
	values := []*Node{a}
	var first *Token
	if p.enter(1) {
		for p.enter(1) {
			mark := p.pos
			t := p.word(word)
			var b *Node
			if t != nil {
				b = operand()
			}
			p.leave(1)
			if b == nil {
				p.pos = mark
				break
			}
			if first == nil {
				first = t
			}
			values = append(values, b)
		}
		p.leave(1)
	}
	if first == nil {
		return a
	}
	return p.make(BoolOp, start, opNode(op, first, first), values)
}

// inversion (memo): 'not' inversion | comparison
func (p *parser) inversion() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleInversion, func() *Node {
		start := p.pos
		if t := p.word("not"); t != nil {
			if a := p.inversion(); a != nil {
				return p.make(UnaryOp, start, opNode(Not, t, t), one(a))
			}
			p.pos = start
			return nil
		}
		return p.comparison()
	})
}

// comparison: bitwise_or compare_op_bitwise_or_pair+ | bitwise_or
func (p *parser) comparison() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	a := p.bitwiseOr()
	if a == nil {
		return nil
	}
	var ops, comparators []*Node
	if p.enter(1) {
		for {
			op, b := p.compareOpPair()
			if op == nil {
				break
			}
			ops, comparators = append(ops, op), append(comparators, b)
		}
		p.leave(1)
	}
	if ops == nil {
		return a
	}
	return p.make(Compare, start, one(a), ops, comparators)
}

// compare_op_bitwise_or_pair: the comparison operator and the bitwise_or it compares with, nil when none reads; '<>' fails unless
// barry_as_FLUFL is imported, where '!=' raises, and in the second pass raises as invalid_noteq. Each operator is a rule of its own
// under the pair's (eq_bitwise_or, noteq_bitwise_or, ...), and '!=' a group inside noteq_bitwise_or
func (p *parser) compareOpPair() (*Node, *Node) {
	if !p.enter(2) {
		return nil, nil
	}
	defer p.leave(2)
	start := p.pos
	t := p.tok()
	if t.Kind != Op && t.Kind != Name {
		return nil, nil
	}
	last := t
	var k Kind
	switch t.Text {
	case "==":
		k = Eq
	case "!=", "<>":
		if p.flufl && t.Text == "!=" {
			p.raiseLast(classSyntax, "with Barry as BDFL, use '<>' instead of '!='")
			return nil, nil
		}
		if !p.flufl && t.Text == "<>" {
			if p.invalid {
				p.raise(p.tokSpan(t), "invalid syntax.  Maybe you meant '!=' instead of '<>'?")
			}
			return nil, nil
		}
		k = NotEq
	case "<=":
		k = LtE
	case "<":
		k = Lt
	case ">=":
		k = GtE
	case ">":
		k = Gt
	case "in":
		k = In
	case "not":
		next := p.at(p.pos + 1)
		if next.Kind != Name || next.Text != "in" {
			return nil, nil
		}
		k, last = NotIn, next
		p.pos++
	case "is":
		k = Is
		if next := p.at(p.pos + 1); next.Kind == Name && next.Text == "not" {
			k, last = IsNot, next
			p.pos++
		}
	default:
		return nil, nil
	}
	p.pos++
	b := p.bitwiseOr()
	if b == nil && k == IsNot {
		// isnot_bitwise_or failed: is_bitwise_or reads 'is' alone
		p.pos = start + 1
		k, last = Is, t
		b = p.bitwiseOr()
	}
	if b == nil {
		p.pos = start
		return nil, nil
	}
	return opNode(k, t, last)[0], b
}

// Operators of the binary operations, by the rule whose loop reads them
var (
	orOps    = map[string]Kind{"|": BitOr}
	xorOps   = map[string]Kind{"^": BitXor}
	andOps   = map[string]Kind{"&": BitAnd}
	shiftOps = map[string]Kind{"<<": LShift, ">>": RShift}
	sumOps   = map[string]Kind{"+": Add, "-": Sub}
	termOps  = map[string]Kind{"*": Mult, "/": Div, "//": FloorDiv, "%": Mod, "@": MatMult}
)

// left (op operand)*, each operator of ops read into a BinOp from token start on, left to right
func (p *parser) binary(start int, left *Node, ops map[string]Kind, operand func() *Node) *Node {
	for {
		t := p.tok()
		k, ok := ops[t.Text]
		if !ok || t.Kind != Op {
			return left
		}
		mark := p.pos
		p.pos++
		right := operand()
		if right == nil {
			p.pos = mark
			return left
		}
		left = p.make(BinOp, start, one(left), opNode(k, t, t), one(right))
	}
}

// bitwise_or: bitwise_or '|' bitwise_xor | bitwise_xor
func (p *parser) bitwiseOr() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	start := p.pos
	if a := p.bitwiseXor(); a != nil {
		return p.binary(start, a, orOps, p.bitwiseXor)
	}
	return nil
}

// bitwise_xor: bitwise_xor '^' bitwise_and | bitwise_and
func (p *parser) bitwiseXor() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	start := p.pos
	if a := p.bitwiseAnd(); a != nil {
		return p.binary(start, a, xorOps, p.bitwiseAnd)
	}
	return nil
}

// bitwise_and: bitwise_and '&' shift_expr | shift_expr
func (p *parser) bitwiseAnd() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	start := p.pos
	if a := p.shiftExpr(); a != nil {
		return p.binary(start, a, andOps, p.shiftExpr)
	}
	return nil
}

// shift_expr: shift_expr ('<<' | '>>') sum | invalid_arithmetic | sum
func (p *parser) shiftExpr() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	start := p.pos
	if p.invalid {
		// invalid_arithmetic: sum ('+'|'-'|'*'|'/'|'%'|'//'|'@') 'not' inversion
		if p.sum() != nil {
			t := p.tok()
			_, add := sumOps[t.Text]
			_, mult := termOps[t.Text]
			if t.Kind == Op && (add || mult) {
				p.pos++
				if a := p.word("not"); a != nil {
					if b := p.inversion(); b != nil {
						p.raise(to(p.tokSpan(a), p.nodeSpan(b)), "'not' after an operator must be parenthesized")
					}
				}
			}
		}
		p.pos = start
		if p.err != nil {
			return nil
		}
	}
	if a := p.sum(); a != nil {
		return p.binary(start, a, shiftOps, p.sum)
	}
	return nil
}

// sum: sum ('+' | '-') term | term
func (p *parser) sum() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	start := p.pos
	if a := p.term(); a != nil {
		return p.binary(start, a, sumOps, p.term)
	}
	return nil
}

// term: term ('*' | '/' | '//' | '%' | '@') factor | invalid_factor | factor
func (p *parser) term() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	start := p.pos
	if p.invalid {
		// invalid_factor: ('+' | '-' | '~') 'not' factor
		if t := p.tok(); t.Kind == Op && (t.Text == "+" || t.Text == "-" || t.Text == "~") {
			p.pos++
			if a := p.word("not"); a != nil {
				if b := p.factor(); b != nil {
					p.raise(to(p.tokSpan(a), p.nodeSpan(b)), "'not' after an operator must be parenthesized")
				}
			}
		}
		p.pos = start
		if p.err != nil {
			return nil
		}
	}
	if a := p.factor(); a != nil {
		return p.binary(start, a, termOps, p.factor)
	}
	return nil
}

// factor (memo): '+' factor | '-' factor | '~' factor | power
func (p *parser) factor() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleFactor, func() *Node {
		start := p.pos
		t := p.tok()
		var k Kind
		switch {
		case t.Kind == Op && t.Text == "+":
			k = UAdd
		case t.Kind == Op && t.Text == "-":
			k = USub
		case t.Kind == Op && t.Text == "~":
			k = Invert
		default:
			return p.power()
		}
		p.pos++
		if a := p.factor(); a != nil {
			return p.make(UnaryOp, start, opNode(k, t, t), one(a))
		}
		p.pos = start
		return nil
	})
}

// power: await_primary '**' factor | await_primary
func (p *parser) power() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	a := p.awaitPrimary()
	if a == nil {
		return nil
	}
	mark := p.pos
	if t := p.op("**"); t != nil {
		if b := p.factor(); b != nil {
			return p.make(BinOp, start, one(a), opNode(Pow, t, t), one(b))
		}
	}
	p.pos = mark
	return a
}

// await_primary (memo): 'await' primary | primary
func (p *parser) awaitPrimary() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleAwaitPrimary, func() *Node {
		start := p.pos
		if p.word("await") != nil {
			if a := p.primary(); a != nil {
				return p.make(Await, start, one(a))
			}
			p.pos = start
			return nil
		}
		return p.primary()
	})
}

// primary: primary '.' NAME | primary genexp | primary '(' [arguments] ')' | primary '[' slices ']' | atom
func (p *parser) primary() *Node {
	if !p.enter(2) {
		return nil
	}
	defer p.leave(2)
	start := p.pos
	a := p.atom()
	if a == nil {
		return nil
	}
	for {
		mark := p.pos
		n := p.primarySuffix(a, start, false)
		if n == nil {
			p.pos = mark
			return a
		}
		a = n
	}
}

// One step of primary after a, read from token start on: '.' NAME, genexp, '(' [arguments] ')' or '[' slices ']'. For t_primary
// (target) the step counts only when '(', '[' or '.' follows it
func (p *parser) primarySuffix(a *Node, start int, target bool) *Node {
	mark := p.pos
	ends := func(n *Node) *Node {
		if !target || p.tLookahead() {
			return n
		}
		p.pos = mark
		return nil
	}
	if p.op(".") != nil {
		if t := p.name(); t != nil {
			n := p.withCtx(Attribute, start, Load, one(a))
			n.Ident = p.ident(t)
			if n = ends(n); n != nil {
				return n
			}
		}
		p.pos = mark
		return nil
	}
	if p.is("(") {
		if g := p.genexp(); g != nil {
			if n := ends(p.make(Call, start, one(a), []*Node{g}, nil)); n != nil {
				return n
			}
		}
		p.pos = mark
		if p.op("(") != nil {
			args, _ := p.arguments()
			if p.op(")") != nil {
				if n := ends(p.make(Call, start, one(a), args.args, args.keywords)); n != nil {
					return n
				}
			}
		}
		p.pos = mark
		return nil
	}
	if p.op("[") != nil {
		if s := p.slices(); s != nil && p.op("]") != nil {
			if n := ends(p.withCtx(Subscript, start, Load, one(a), one(s))); n != nil {
				return n
			}
		}
	}
	p.pos = mark
	return nil
}

// slices: slice !',' | ','.(slice | starred_expression)+ [',']
func (p *parser) slices() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if s := p.slice(); s != nil && !p.is(",") {
		return s
	}
	p.pos = start
	elts := p.gather(",", func() *Node {
		if !p.enter(1) {
			return nil
		}
		defer p.leave(1)
		if s := p.slice(); s != nil {
			return s
		}
		return p.starredExpression()
	})
	if elts == nil {
		return nil
	}
	p.op(",")
	return p.withCtx(Tuple, start, Load, elts)
}

// slice: [expression] ':' [expression] [':' [expression]] | named_expression
func (p *parser) slice() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	lower := p.expression()
	if p.op(":") != nil {
		upper := p.expression()
		// [':' [expression]], a group CPython reads with a rule of its own
		var step *Node
		if !p.enter(1) {
			return nil
		}
		if p.op(":") != nil {
			step = p.expression()
		}
		p.leave(1)
		return p.make(Slice, start, one(lower), one(upper), one(step))
	}
	p.pos = start
	return p.namedExpression()
}

// atom: NAME | 'True' | 'False' | 'None' | &(STRING|FSTRING_START|TSTRING_START) strings | NUMBER | &'(' (tuple | group | genexp) |
// &'[' (list | listcomp) | &'{' (dict | set | dictcomp | setcomp) | '...'
func (p *parser) atom() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	t := p.tok()
	if t.Kind == Name {
		switch t.Text {
		case "True", "False", "None":
			p.pos++
			return p.make(Constant, start)
		}
		if n := p.name(); n != nil {
			return p.nameExpr(n, Load)
		}
	}
	// The lookahead &(STRING|FSTRING_START|TSTRING_START) is a group CPython reads with a rule of its own, one level up for an instant
	if !p.enter(1) {
		return nil
	}
	p.leave(1)
	switch t.Kind {
	case String, FStringStart, TStringStart:
		return p.strings()
	case Number:
		p.pos++
		n := p.number(t)
		if n == nil {
			p.pos = start
		}
		return n
	case Op:
		switch t.Text {
		case "(":
			return p.alternatives(p.tuple, p.group, p.genexp)
		case "[":
			return p.alternatives(p.list, p.listcomp)
		case "{":
			return p.alternatives(p.dict, p.set, p.dictcomp, p.setcomp)
		case "...":
			p.pos++
			return p.make(Constant, start)
		}
	}
	return nil
}

// The first of alts that reads, as one parenthesized group of alternatives
func (p *parser) alternatives(alts ...func() *Node) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	for _, alt := range alts {
		if n := alt(); n != nil {
			return n
		}
		p.pos = start
	}
	return nil
}

// Constant of the NUMBER token t; a decimal integer of more digits than CPython converts raises its error, on the number's lines with
// no column (an offset of 0) as CPython leaves it. A decimal integer that starts with 0 is all zeros, which CPython converts whatever
// their number
func (p *parser) number(t *Token) *Node {
	text := t.Text
	decimal := text[0] != '0'
	digits := 0
	for i := 0; i < len(text) && decimal; i++ {
		switch c := text[i]; {
		case c >= '0' && c <= '9':
			digits++
		case c != '_':
			decimal = false
		}
	}
	if decimal && digits > maxIntDigits {
		line, endLine := p.lineAt(t.Start), p.lineAt(t.End)
		p.raise(span{line, 0, endLine, 0, p.starts[line-1]}, "Exceeds the limit (%d digits) for integer string conversion: value has %d digits; use "+
			"sys.set_int_max_str_digits() to increase the limit - Consider hexadecimal for huge integer literals to avoid decimal "+
			"conversion limits.", maxIntDigits, digits)
		return nil
	}
	return &Node{Kind: Constant, Start: t.Start, End: t.End}
}

// group: '(' (yield_expr | named_expression) ')' | invalid_group
func (p *parser) group() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	savedF := p.inField
	p.inField = 0
	defer func() { p.inField = savedF }()
	start := p.pos
	if p.op("(") != nil {
		var a *Node
		if p.enter(1) {
			if a = p.yieldExpr(); a == nil {
				a = p.namedExpression()
			}
			p.leave(1)
		}
		if a != nil && p.op(")") != nil {
			return a
		}
	}
	p.pos = start
	if p.invalid {
		// invalid_group: '(' starred_expression ')' | '(' '**' expression ')'
		if p.op("(") != nil {
			after := p.pos
			if a := p.starredExpression(); a != nil && p.op(")") != nil {
				p.raise(p.nodeSpan(a), "cannot use starred expression here")
				return nil
			}
			p.pos = after
			if a := p.op("**"); a != nil && p.expression() != nil && p.op(")") != nil {
				p.raise(p.tokSpan(a), "cannot use double starred expression here")
				return nil
			}
		}
		p.pos = start
	}
	return nil
}

// tuple: '(' [star_named_expression ',' [star_named_expressions]] ')'
func (p *parser) tuple() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op("(") == nil {
		return nil
	}
	var elts []*Node
	mark := p.pos
	if p.enter(1) {
		if y := p.starNamedExpression(); y != nil && p.op(",") != nil {
			elts = append([]*Node{y}, p.starNamedExpressions()...)
		} else {
			p.pos = mark
		}
		p.leave(1)
	}
	if p.op(")") == nil {
		p.pos = start
		return nil
	}
	return p.withCtx(Tuple, start, Load, elts)
}

// list: '[' [star_named_expressions] ']'
func (p *parser) list() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	savedF := p.inField
	p.inField = 0
	defer func() { p.inField = savedF }()
	start := p.pos
	if p.op("[") == nil {
		return nil
	}
	elts := p.starNamedExpressions()
	if p.op("]") == nil {
		p.pos = start
		return nil
	}
	return p.withCtx(List, start, Load, elts)
}

// set: '{' star_named_expressions '}'
func (p *parser) set() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	savedF := p.inField
	p.inField = 0
	defer func() { p.inField = savedF }()
	start := p.pos
	if p.op("{") != nil {
		if elts := p.starNamedExpressions(); elts != nil && p.op("}") != nil {
			return p.make(Set, start, elts)
		}
	}
	p.pos = start
	return nil
}

// dict: '{' [double_starred_kvpairs] '}' | '{' invalid_double_starred_kvpairs '}'
func (p *parser) dict() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	savedF := p.inField
	p.inField = 0
	defer func() { p.inField = savedF }()
	start := p.pos
	if p.op("{") == nil {
		return nil
	}
	keys, values := p.kvpairs()
	if values != nil {
		p.op(",")
	}
	if p.op("}") != nil {
		return p.make(Dict, start, keys, values)
	}
	p.pos = start
	if p.invalid {
		p.pos++
		p.invalidDoubleStarredKvpairs()
		p.pos = start
	}
	return nil
}

// ','.double_starred_kvpair+, double_starred_kvpair: '**' bitwise_or | kvpair; the keys, nil for each '**', and the values. The
// levels it opens are those of CPython's rule, its gather and the loop that reads the pairs after the first
func (p *parser) kvpairs() ([]*Node, []*Node) {
	if !p.enter(2) {
		return nil, nil
	}
	defer p.leave(2)
	var keys, values []*Node
	for {
		mark := p.pos
		if values != nil && p.op(",") == nil {
			break
		}
		key, value := p.doubleStarredKvpair()
		if value == nil {
			p.pos = mark
			break
		}
		if values == nil {
			if !p.enter(1) {
				return nil, nil
			}
			defer p.leave(1)
		}
		keys, values = append(keys, key), append(values, value)
	}
	return keys, values
}

// double_starred_kvpair: '**' bitwise_or | kvpair; the key, nil for '**', and the value, nil when none reads
func (p *parser) doubleStarredKvpair() (*Node, *Node) {
	if !p.enter(1) {
		return nil, nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op("**") != nil {
		if value := p.bitwiseOr(); value != nil {
			return nil, value
		}
		p.pos = start
		return nil, nil
	}
	return p.kvpair()
}

// kvpair: expression ':' expression
func (p *parser) kvpair() (*Node, *Node) {
	if !p.enter(1) {
		return nil, nil
	}
	defer p.leave(1)
	start := p.pos
	if k := p.expression(); k != nil && p.op(":") != nil {
		if v := p.expression(); v != nil {
			return k, v
		}
	}
	p.pos = start
	return nil, nil
}

// listcomp: '[' named_expression for_if_clauses ']' | invalid_comprehension
func (p *parser) listcomp() *Node {
	return p.comprehension(ListComp, "[", "]", p.namedExpression)
}

// setcomp: '{' named_expression for_if_clauses '}' | invalid_comprehension
func (p *parser) setcomp() *Node {
	return p.comprehension(SetComp, "{", "}", p.namedExpression)
}

// genexp: '(' (assignment_expression | expression !':=') for_if_clauses ')' | invalid_comprehension
func (p *parser) genexp() *Node {
	return p.comprehension(GeneratorExp, "(", ")", p.assignmentOrExpression)
}

// open elt for_if_clauses close as a comprehension of kind k, else invalid_comprehension
func (p *parser) comprehension(k Kind, open, close string, elt func() *Node) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op(open) != nil {
		if e := elt(); e != nil {
			if gens := p.forIfClauses(); gens != nil && p.op(close) != nil {
				return p.make(k, start, one(e), gens)
			}
		}
	}
	p.pos = start
	if p.invalid {
		p.invalidComprehension()
		p.pos = start
	}
	return nil
}

// dictcomp: '{' kvpair for_if_clauses '}' | invalid_dict_comprehension
func (p *parser) dictcomp() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.op("{") != nil {
		if k, v := p.kvpair(); k != nil {
			if gens := p.forIfClauses(); gens != nil && p.op("}") != nil {
				return p.make(DictComp, start, one(k), one(v), gens)
			}
		}
	}
	p.pos = start
	if p.invalid {
		// invalid_dict_comprehension: '{' '**' bitwise_or for_if_clauses '}'
		if p.op("{") != nil {
			if a := p.op("**"); a != nil && p.bitwiseOr() != nil && p.forIfClauses() != nil && p.op("}") != nil {
				p.raise(p.tokSpan(a), "dict unpacking cannot be used in dict comprehension")
			}
		}
		p.pos = start
	}
	return nil
}

// for_if_clauses: for_if_clause+
func (p *parser) forIfClauses() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.many(p.forIfClause)
}

// for_if_clause: ['async'] 'for' star_targets 'in' ~ disjunction ('if' disjunction)* | invalid_for_if_clause | invalid_for_target
func (p *parser) forIfClause() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	async := 0
	if p.word("async") != nil {
		async = 1
	}
	if p.word("for") != nil {
		if t := p.starTargets(); t != nil && p.word("in") != nil {
			iter := p.disjunction()
			if iter == nil {
				p.pos = start
				return nil
			}
			// ('if' disjunction)*, a loop of a group: each condition two rule levels below the clause
			var ifs []*Node
			if !p.enter(1) {
				return nil
			}
			defer p.leave(1)
			for p.enter(1) {
				mark := p.pos
				var c *Node
				if p.word("if") != nil {
					c = p.disjunction()
				}
				p.leave(1)
				if c == nil {
					p.pos = mark
					break
				}
				ifs = append(ifs, c)
			}
			n := p.make(Comprehension, start, one(t), one(iter), ifs)
			n.Int = async
			return n
		}
	}
	p.pos = start
	if p.invalid {
		p.invalidForIfClause()
		p.pos = start
		p.invalidForTarget()
		p.pos = start
	}
	return nil
}

// lambdef: 'lambda' [lambda_params] ':' expression
func (p *parser) lambdef() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.word("lambda") == nil {
		return nil
	}
	params := p.params(true)
	if params == nil {
		params = p.emptyArguments()
	}
	if p.op(":") == nil {
		p.pos = start
		return nil
	}
	body := p.expression()
	if body == nil {
		p.pos = start
		return nil
	}
	return p.make(Lambda, start, one(params), one(body))
}

// arguments (memo): args [','] &')' | invalid_arguments
func (p *parser) arguments() (callArgs, bool) {
	if !p.enter(1) {
		return callArgs{}, false
	}
	defer p.leave(1)
	start := p.pos
	if v, ok := p.memo[memoKey{start, ruleArguments}]; ok {
		p.pos = v.end
		return callArgs{v.nodes, v.more}, v.ok
	}
	a, ok := p.args()
	if ok {
		p.op(",")
		ok = p.is(")")
	}
	if !ok {
		p.pos = start
		a = callArgs{}
		if p.invalid {
			p.invalidArguments()
			p.pos = start
		}
	}
	p.memo[memoKey{start, ruleArguments}] = memoVal{end: p.pos, nodes: a.args, more: a.keywords, ok: ok}
	return a, ok
}

// args: ','.(starred_expression | (assignment_expression | expression !':=') !'=')+ [',' kwargs] | kwargs; a starred argument among the
// keyword arguments is a positional one
func (p *parser) args() (callArgs, bool) {
	if !p.enter(1) {
		return callArgs{}, false
	}
	defer p.leave(1)
	start := p.pos
	if positional := p.gather(",", p.positionalArg); positional != nil {
		// [',' kwargs], a group CPython reads with a rule of its own
		mark := p.pos
		var kw []*Node
		if !p.enter(1) {
			return callArgs{}, false
		}
		if p.op(",") != nil {
			kw = p.kwargs()
		}
		p.leave(1)
		if kw == nil {
			p.pos = mark
		}
		return collectArgs(positional, kw), true
	}
	p.pos = start
	if kw := p.kwargs(); kw != nil {
		return collectArgs(nil, kw), true
	}
	return callArgs{}, false
}

// The positional arguments followed by the starred ones of kw, and the keywords of kw
func collectArgs(positional, kw []*Node) callArgs {
	out := callArgs{args: positional}
	for _, n := range kw {
		if n.Kind == Starred {
			out.args = append(out.args, n)
		} else {
			out.keywords = append(out.keywords, n)
		}
	}
	return out
}

// starred_expression | (assignment_expression | expression !':=') !'='
func (p *parser) positionalArg() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if s := p.starredExpression(); s != nil {
		return s
	}
	p.pos = start
	if e := p.assignmentOrExpression(); e != nil && !p.is("=") {
		return e
	}
	p.pos = start
	return nil
}

// kwargs: ','.kwarg_or_starred+ ',' ','.kwarg_or_double_starred+ | ','.kwarg_or_starred+ | ','.kwarg_or_double_starred+
func (p *parser) kwargs() []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if a := p.gather(",", p.kwargOrStarred); a != nil {
		mark := p.pos
		if p.op(",") != nil {
			if b := p.gather(",", p.kwargOrDoubleStarred); b != nil {
				return append(a, b...)
			}
		}
		p.pos = mark
		return a
	}
	p.pos = start
	return p.gather(",", p.kwargOrDoubleStarred)
}

// starred_expression: invalid_starred_expression_unpacking | '*' expression | invalid_starred_expression
func (p *parser) starredExpression() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	if p.invalid && p.enter(1) {
		// invalid_starred_expression_unpacking: '*' expression '=' expression
		if a := p.op("*"); a != nil && p.expression() != nil && p.op("=") != nil {
			if b := p.expression(); b != nil {
				p.raise(to(p.tokSpan(a), p.nodeSpan(b)), "cannot assign to iterable argument unpacking")
			}
		}
		p.leave(1)
		p.pos = start
		if p.err != nil {
			return nil
		}
	}
	if p.op("*") != nil {
		if e := p.expression(); e != nil {
			return p.withCtx(Starred, start, Load, one(e))
		}
	}
	p.pos = start
	if p.invalid && p.op("*") != nil {
		// invalid_starred_expression: '*'
		p.raiseLast(classSyntax, "Invalid star expression")
		return nil
	}
	p.pos = start
	return nil
}

// kwarg_or_starred: invalid_kwarg | NAME '=' expression | starred_expression
func (p *parser) kwargOrStarred() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	if p.invalid {
		p.invalidKwarg()
		if p.err != nil {
			return nil
		}
	}
	if k := p.keywordArg(); k != nil {
		return k
	}
	return p.starredExpression()
}

// kwarg_or_double_starred: invalid_kwarg | NAME '=' expression | '**' expression
func (p *parser) kwargOrDoubleStarred() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	if p.invalid {
		p.invalidKwarg()
		if p.err != nil {
			return nil
		}
	}
	if k := p.keywordArg(); k != nil {
		return k
	}
	start := p.pos
	if p.op("**") != nil {
		if v := p.expression(); v != nil {
			return p.make(Keyword, start, one(v))
		}
	}
	p.pos = start
	return nil
}

// NAME '=' expression, a keyword
func (p *parser) keywordArg() *Node {
	start := p.pos
	if t := p.name(); t != nil && p.op("=") != nil {
		if v := p.expression(); v != nil {
			k := p.make(Keyword, start, one(v))
			k.Ident = p.ident(t)
			return k
		}
	}
	p.pos = start
	return nil
}

// strings (memo): invalid_string_tstring_concat | (fstring | string)+ | tstring+, the pieces joined into one Constant, JoinedStr or
// TemplateStr spanning them all
func (p *parser) strings() *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	return p.memoNode(ruleStrings, func() *Node {
		start := p.pos
		if p.invalid {
			p.invalidStringTStringConcat()
			p.pos = start
			if p.err != nil {
				return nil
			}
		}
		if pieces := p.stringPieces(false); pieces != nil {
			return p.concat(start, pieces, false)
		}
		if p.err != nil {
			return nil
		}
		p.pos = start
		if pieces := p.stringPieces(true); pieces != nil {
			return p.concat(start, pieces, true)
		}
		return nil
	})
}

// (fstring | string)+, or tstring+ when template: each piece read, nil when none is. CPython reads the pieces in a loop, the str and
// f-string pieces through a group: an f-string or string one rule level below the loop's piece, a t-string level with it
func (p *parser) stringPieces(template bool) []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	var pieces []*Node
	for p.err == nil {
		var piece *Node
		t := p.tok()
		switch {
		case template && t.Kind == TStringStart:
			piece = p.fstring(true)
		case template:
			// tstring, a rule CPython calls to find no TSTRING_START
			if p.enter(1) {
				p.leave(1)
			}
		case p.enter(1):
			switch t.Kind {
			case FStringStart:
				piece = p.fstring(false)
			case String:
				if p.enter(1) {
					p.pos++
					if piece = p.stringConstant(t); piece == nil {
						p.pos--
					}
					p.leave(1)
				}
			default:
				// fstring and string, rules CPython calls to find neither token
				if p.enter(1) {
					p.leave(1)
				}
			}
			p.leave(1)
		}
		if piece == nil {
			if p.err != nil {
				return nil
			}
			return pieces
		}
		pieces = append(pieces, piece)
	}
	return nil
}

// invalid_string_tstring_concat: (fstring|string)+ tstring | tstring+ (fstring|string), raised from the last piece before the other
// kind to the first piece of it
func (p *parser) invalidStringTStringConcat() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	for _, template := range []bool{false, true} {
		start := p.pos
		if pieces := p.stringPieces(template); pieces != nil {
			if other := p.stringPieces(!template); other != nil {
				p.raise(to(p.nodeSpan(pieces[len(pieces)-1]), p.nodeSpan(other[0])),
					"cannot mix t-string literals with string or bytes literals")
				return
			}
		}
		p.pos = start
	}
}

// The pieces of a strings rule joined: bytes or str pieces alone into one Constant, else the literal parts and fields of every piece in
// one JoinedStr (TemplateStr for t-strings), adjacent literal parts merged and empty ones dropped
func (p *parser) concat(start int, pieces []*Node, template bool) *Node {
	bytes, text, fstr := false, false, false
	for _, c := range pieces {
		switch {
		case c.Kind == JoinedStr || c.Kind == TemplateStr:
			fstr = true
		case c.Int == 'b':
			bytes = true
		default:
			text = true
		}
	}
	if bytes && (text || fstr) {
		p.raiseLast(classSyntax, "cannot mix bytes and nonbytes literals")
		return nil
	}
	if !fstr {
		var b strings.Builder
		for _, c := range pieces {
			b.WriteString(c.Str)
		}
		return &Node{Kind: Constant, Start: p.toks[start].Start, End: p.endAt(), Str: b.String(), IsStr: !bytes, Int: pieces[0].Int}
	}
	var flat []*Node
	for _, c := range pieces {
		if c.Kind == Constant {
			flat = append(flat, c)
		} else {
			flat = append(flat, c.Fields[0]...)
		}
	}
	kind := JoinedStr
	if template {
		kind = TemplateStr
	}
	return &Node{Kind: kind, Start: p.toks[start].Start, End: p.endAt(), Fields: [][]*Node{mergeConstants(flat)}}
}

// The parts with each run of adjacent str Constants merged into one, spanning the run and of the first one's kind, and the empty ones
// dropped
func mergeConstants(parts []*Node) []*Node {
	var out []*Node
	for i := 0; i < len(parts); i++ {
		c := parts[i]
		if c.Kind == Constant {
			j := i + 1
			if j < len(parts) && parts[j].Kind == Constant {
				var b strings.Builder
				b.WriteString(c.Str)
				last := c
				for ; j < len(parts) && parts[j].Kind == Constant; j++ {
					b.WriteString(parts[j].Str)
					last = parts[j]
				}
				c = &Node{Kind: Constant, Start: c.Start, End: last.End, Str: b.String(), IsStr: true, Int: c.Int}
				i = j - 1
			}
			if c.Str == "" {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// Constant of the STRING token t, its value decoded, a bytes value for a b prefix; nil after raising CPython's error for a value that
// does not decode
func (p *parser) stringConstant(t *Token) *Node {
	text := t.Text
	i := strings.IndexAny(text, `'"`)
	if i < 0 {
		return nil
	}
	prefix := strings.ToLower(text[:i])
	quote := 1
	if strings.HasPrefix(text[i:], `'''`) || strings.HasPrefix(text[i:], `"""`) {
		quote = 3
	}
	if len(text) < i+2*quote {
		return nil
	}
	body := newlines(text[i+quote : len(text)-quote])
	raw := strings.Contains(prefix, "r")
	n := &Node{Kind: Constant, Start: t.Start, End: t.End}
	if strings.Contains(prefix, "b") {
		for j := 0; j < len(body); j++ {
			if body[j] >= utf8.RuneSelf {
				p.raise(p.tokSpan(t), "bytes can only contain ASCII literal characters")
				return nil
			}
		}
		n.Int = 'b'
		n.Str = body
		if !raw {
			value, fault := unescapeBytes(body)
			if fault != "" {
				p.raise(p.tokSpan(t), "(value error) %s", fault)
				return nil
			}
			n.Str = value
		}
		return n
	}
	n.IsStr = true
	if strings.Contains(text[:i], "u") {
		n.Int = 'u'
	}
	n.Str = body
	if !raw {
		value, fault := unescape(body)
		if fault != "" {
			p.raise(p.tokSpan(t), "(unicode error) %s", fault)
			return nil
		}
		n.Str = value
	}
	return n
}

// fstring: FSTRING_START fstring_middle* FSTRING_END, or tstring (template): TSTRING_START tstring_middle* TSTRING_END; a JoinedStr or
// TemplateStr of the literal parts, decoded with the empty ones dropped, and the replacement fields
func (p *parser) fstring(template bool) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	startKind, middleKind, endKind, kind := FStringStart, FStringMiddle, FStringEnd, JoinedStr
	if template {
		startKind, middleKind, endKind, kind = TStringStart, TStringMiddle, TStringEnd, TemplateStr
	}
	start := p.pos
	open := p.kind(startKind)
	if open == nil {
		return nil
	}
	raw := strings.ContainsAny(open.Text, "rR")
	parts, middles := p.stringParts(middleKind, template, raw, template)
	end := p.kind(endKind)
	if end == nil || p.err != nil {
		p.pos = start
		return nil
	}
	if !p.decodeParts(middles, raw) {
		return nil
	}
	values := parts[:0:0]
	for _, part := range parts {
		if part.Kind != Constant || part.Str != "" {
			values = append(values, part)
		}
	}
	return &Node{Kind: kind, Start: open.Start, End: end.End, Fields: [][]*Node{values}}
}

// The literal text tokens of kind middle and the replacement fields that follow, in order, and the Constants of the literal text,
// whose values are still as written; fields are Interpolations when interpolation, else FormattedValues
func (p *parser) stringParts(middle TokenKind, template, raw, interpolation bool) (parts, middles []*Node) {
	// CPython reads the parts in a loop of fstring_middle (fstring_format_spec in a format spec), each a rule of its own
	if !p.enter(1) {
		return nil, nil
	}
	defer p.leave(1)
	for p.enter(1) {
		if m := p.kind(middle); m != nil {
			p.leave(1)
			c := &Node{Kind: Constant, Start: m.Start, End: m.End, IsStr: true, Str: m.Text}
			parts, middles = append(parts, c), append(middles, c)
			continue
		}
		f := p.replacementField(template, raw, interpolation)
		p.leave(1)
		if f == nil {
			break
		}
		parts = append(parts, f...)
	}
	return parts, middles
}

// Decodes the literal text of each Constant: doubled braces halved and, unless raw, backslash escapes read; false after raising the
// error of one that does not decode, placed at its text
func (p *parser) decodeParts(middles []*Node, raw bool) bool {
	for _, c := range middles {
		value := halveBraces(newlines(c.Str), raw)
		if !raw {
			decoded, fault := unescape(value)
			if fault != "" {
				p.raise(p.nodeSpan(c), "(unicode error) %s", fault)
				return false
			}
			value = decoded
		}
		c.Str = value
	}
	return true
}

// fstring_replacement_field, or tstring_replacement_field (template): '{' annotated_rhs '='? [fstring_conversion] [':'
// format_spec*] '}' | invalid_*_replacement_field. A FormattedValue, or an Interpolation when interpolation, after the Constant of
// the field's text when it has the debug '='
func (p *parser) replacementField(template, raw, interpolation bool) []*Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	start := p.pos
	letter := 'f'
	if template {
		letter = 't'
	}
	if lbrace := p.op("{"); lbrace != nil {
		savedF := p.inField
		p.inField = letter
		value := p.annotatedRHS()
		p.inField = savedF
		if value != nil {
			exprEnd := p.tok().Start
			debugAt := p.pos
			debug := p.op("=")
			conv := p.conversion(letter)
			if p.err != nil {
				return nil
			}
			spec := p.formatSpec(template, raw)
			if p.err != nil {
				return nil
			}
			if p.op("}") != nil {
				kind := FormattedValue
				if interpolation {
					kind = Interpolation
				}
				n := p.make(kind, start, one(value), one(spec))
				n.Int = -1
				if conv != nil {
					n.Int = int(p.ident(conv)[0])
				} else if debug != nil && spec == nil {
					n.Int = 'r'
				}
				if interpolation {
					n.Str = newlines(p.src[lbrace.End:exprEnd])
				}
				if debug == nil {
					return []*Node{n}
				}
				after := p.toks[debugAt+1].Start
				text := &Node{Kind: Constant, Start: lbrace.End, End: after, IsStr: true, Str: p.debugText(lbrace.End, after)}
				return []*Node{text, n}
			}
		}
	}
	p.pos = start
	if p.invalid {
		p.invalidReplacementField(template, raw)
		p.pos = start
	}
	return nil
}

// debugText returns the debug snippet over p.src[start:end] with Python comments stripped and line breaks normalized.
func (p *parser) debugText(start, end int) string {
	if start >= end {
		return ""
	}
	var b strings.Builder
	cur := start
	for _, t := range p.lex.toks {
		if t.Kind != Comment || t.End <= start || t.Start >= end {
			continue
		}
		if t.Start > cur {
			b.WriteString(p.src[cur:t.Start])
		}
		cur = min(t.End, end)
	}
	if cur < end {
		b.WriteString(p.src[cur:end])
	}
	return newlines(b.String())
}

// fstring_conversion: '!' NAME, the NAME; it raises from the '!' to the NAME when space parts the two, or when the NAME is not s/r/a, the string named by letter
// (_PyPegen_check_fstring_conversion)
func (p *parser) conversion(letter rune) *Token {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	mark := p.pos
	bang := p.op("!")
	if bang == nil {
		return nil
	}
	name := p.name()
	if name == nil {
		p.pos = mark
		return nil
	}
	if bang.End != name.Start {
		p.raise(to(p.tokSpan(bang), p.tokSpan(name)), "%c-string: conversion type must come right after the exclamation mark", letter)
		return nil
	}
	id := p.ident(name)
	if utf8.RuneCountInString(id) != 1 || !strings.Contains("sra", id) {
		p.raise(p.tokSpan(name), "%c-string: invalid conversion character %s: expected 's', 'r', or 'a'", letter, pyRepr(id))
		return nil
	}
	return name
}

// fstring_full_format_spec: ':' fstring_format_spec*, a JoinedStr of the spec's literal text and replacement fields (FormattedValues in
// a t-string too); nil when no ':' follows
func (p *parser) formatSpec(template, raw bool) *Node {
	if !p.enter(1) {
		return nil
	}
	defer p.leave(1)
	colon := p.op(":")
	if colon == nil {
		return nil
	}
	middle := FStringMiddle
	if template {
		middle = TStringMiddle
	}
	parts, middles := p.stringParts(middle, template, raw, false)
	if p.err != nil || !p.decodeParts(middles, raw) {
		return nil
	}
	return &Node{Kind: JoinedStr, Start: colon.Start, End: p.endAt(), Fields: [][]*Node{mergeConstants(parts)}}
}

// invalid_fstring_replacement_field and invalid_tstring_replacement_field (template), with the conversion character rules
func (p *parser) invalidReplacementField(template, raw bool) {
	letter := 'f'
	middle := FStringMiddle
	if template {
		letter, middle = 't', TStringMiddle
	}
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	if p.op("{") == nil {
		return
	}
	for _, s := range []string{"=", "!", ":", "}"} {
		if a := p.op(s); a != nil {
			p.raise(p.tokSpan(a), "%c-string: valid expression required before '%s'", letter, s)
			return
		}
	}
	savedF := p.inField
	p.inField = letter
	rhs := p.annotatedRHS()
	p.inField = savedF
	if rhs == nil {
		p.raiseNext("%c-string: expecting a valid expression after '{'", letter)
		return
	}
	afterExpr := p.pos
	if !p.is("=") && !p.is("!") && !p.is(":") && !p.is("}") {
		p.raiseNext("%c-string: expecting '=', or '!', or ':', or '}'", letter)
		return
	}
	if p.op("=") != nil && !p.is("!") && !p.is(":") && !p.is("}") {
		p.raiseNext("%c-string: expecting '!', or ':', or '}'", letter)
		return
	}
	p.pos = afterExpr
	p.op("=")
	afterDebug := p.pos
	// invalid_fstring_conversion_character: '!' &(':' | '}') | '!' !NAME
	if p.op("!") != nil {
		if p.is(":") || p.is("}") {
			p.raiseNext("%c-string: missing conversion character", letter)
			return
		}
		if !p.atName() {
			p.raiseNext("%c-string: invalid conversion character", letter)
			return
		}
	}
	p.pos = afterDebug
	if p.conversion(letter); p.err != nil {
		return
	}
	if !p.is(":") && !p.is("}") {
		p.raiseNext("%c-string: expecting ':' or '}'", letter)
		return
	}
	afterConv := p.pos
	if p.op(":") != nil {
		p.stringParts(middle, template, raw, false)
		if p.err != nil {
			return
		}
		if !p.is("}") {
			p.raiseNext("%c-string: expecting '}', or format specs", letter)
			return
		}
	}
	p.pos = afterConv
	if !p.is("}") {
		p.raiseNext("%c-string: expecting '}'", letter)
	}
}

// Text with \r\n and a lone \r read as \n, as CPython reads source before tokenizing it
func newlines(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// Literal text of an f- or t-string with each doubled brace halved; outside raw text the braces of a \N{...} escape stay as written
func halveBraces(s string, raw bool) string {
	if !strings.Contains(s, "{{") && !strings.Contains(s, "}}") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && !raw && i+1 < len(s):
			if s[i+1] == 'N' && i+2 < len(s) && s[i+2] == '{' {
				end := strings.IndexByte(s[i:], '}')
				if end < 0 {
					end = len(s) - 1 - i
				}
				b.WriteString(s[i : i+end+1])
				i += end
				continue
			}
			if s[i+1] == '\\' {
				b.WriteString(`\\`)
				i++
				continue
			}
		case (c == '{' || c == '}') && i+1 < len(s) && s[i+1] == c:
			i++
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Value of the body of a str literal with its backslash escapes decoded, as CPython's decode_unicode_with_escapes reads it, or the
// message of the UnicodeDecodeError it raises
func unescape(body string) (string, string) {
	if !strings.Contains(body, `\`) {
		return body, ""
	}
	// CPython writes each non-ASCII character as \U%08x, and a backslash before one as \, before decoding, so positions in its
	// messages count those escapes
	var b strings.Builder
	for i := 0; i < len(body); {
		if body[i] == '\\' {
			b.WriteByte('\\')
			i++
			if i >= len(body) || body[i] >= utf8.RuneSelf {
				b.WriteString("u005c")
				if i >= len(body) {
					break
				}
			}
		}
		if body[i] >= utf8.RuneSelf {
			r, w := utf8.DecodeRuneInString(body[i:])
			fmt.Fprintf(&b, `\U%08x`, r)
			i += w
			continue
		}
		b.WriteByte(body[i])
		i++
	}
	return decodeEscapes(b.String())
}

// Reads the escapes of the ASCII text s as CPython's unicode_escape codec does
func decodeEscapes(s string) (string, string) {
	var out []byte
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			out = append(out, s[i])
			i++
			continue
		}
		start := i
		i++
		if i >= len(s) {
			return "", escapeError(s, start, i, `\ at end of string`)
		}
		c := s[i]
		i++
		switch c {
		case '\n':
		case '\\', '\'', '"':
			out = append(out, c)
		case 'a':
			out = append(out, '\a')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		case '0', '1', '2', '3', '4', '5', '6', '7':
			v := rune(c - '0')
			for k := 0; k < 2 && i < len(s) && isOctal(int(s[i])); k++ {
				v = v<<3 + rune(s[i]-'0')
				i++
			}
			out = appendRune(out, v)
		case 'x', 'u', 'U':
			count := 2
			switch c {
			case 'u':
				count = 4
			case 'U':
				count = 8
			}
			// CPython's message names the escape by its letter and one X per hex digit
			reason := `truncated \` + string(rune(c)) + strings.Repeat("X", count) + " escape"
			var v uint32
			for ; count > 0; count-- {
				if i >= len(s) || !isHex(int(s[i])) {
					return "", escapeError(s, start, i, reason)
				}
				d, _ := strconv.ParseUint(s[i:i+1], 16, 8)
				v = v<<4 | uint32(d)
				i++
			}
			if v > unicode.MaxRune {
				return "", escapeError(s, start, i, "illegal Unicode character")
			}
			out = appendRune(out, rune(v))
		case 'N':
			reason := `malformed \N character escape`
			if i >= len(s) {
				return "", escapeError(s, start, i, reason)
			}
			if s[i] == '{' {
				i++
				end := strings.IndexByte(s[i:], '}')
				if end < 0 {
					return "", escapeError(s, start, len(s), reason)
				}
				if end > 0 {
					name := s[i : i+end]
					i += end + 1
					if r, ok := lookupName(name); ok {
						out = appendRune(out, r)
						continue
					}
					return "", escapeError(s, start, i, "unknown Unicode character name")
				}
				i += end
			}
			return "", escapeError(s, start, i, reason)
		default:
			out = append(out, '\\', c)
		}
	}
	return string(out), ""
}

// Message of the UnicodeDecodeError of the unicode_escape codec about s[start:end]
func escapeError(s string, start, end int, reason string) string {
	if end == start+1 {
		return fmt.Sprintf("'unicodeescape' codec can't decode byte 0x%02x in position %d: %s", s[start], start, reason)
	}
	return fmt.Sprintf("'unicodeescape' codec can't decode bytes in position %d-%d: %s", start, end-1, reason)
}

// out with the code point r written in UTF-8, a surrogate as its three bytes (WTF-8), since a Python str can hold one alone
func appendRune(out []byte, r rune) []byte {
	if r >= 0xd800 && r <= 0xdfff {
		return append(out, byte(0xe0|r>>12), byte(0x80|(r>>6)&0x3f), byte(0x80|r&0x3f))
	}
	return utf8.AppendRune(out, r)
}

// Value of the body of a bytes literal with its backslash escapes decoded, as CPython's _PyBytes_DecodeEscape reads it, or the message
// of the ValueError it raises
func unescapeBytes(s string) (string, string) {
	if !strings.Contains(s, `\`) {
		return s, ""
	}
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			out = append(out, s[i])
			continue
		}
		start := i
		i++
		if i >= len(s) {
			return "", `Trailing \ in string`
		}
		switch c := s[i]; c {
		case '\n':
		case '\\', '\'', '"':
			out = append(out, c)
		case 'a':
			out = append(out, '\a')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		case '0', '1', '2', '3', '4', '5', '6', '7':
			v := int(c - '0')
			for k := 0; k < 2 && i+1 < len(s) && isOctal(int(s[i+1])); k++ {
				i++
				v = v<<3 + int(s[i]-'0')
			}
			out = append(out, byte(v))
		case 'x':
			if i+2 < len(s) && isHex(int(s[i+1])) && isHex(int(s[i+2])) {
				v, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
				out = append(out, byte(v))
				i += 2
				continue
			}
			return "", fmt.Sprintf(`invalid \x escape at position %d`, start)
		default:
			out = append(out, '\\')
			i--
		}
	}
	return string(out), ""
}

// Identifier of a NAME as written, NFKC-normalized when it holds a character that is not ASCII (_PyPegen_new_identifier)
func identifier(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return norm.NFKC.String(s)
		}
	}
	return s
}

// Python's repr of the str s: in single quotes, or double quotes when s holds a single quote and no double one, a backslash and the
// quote escaped, \t, \n and \r by their letters, and every other character str.isprintable refuses as \x, \u or \U and its hexadecimal
func pyRepr(s string) string {
	quote := '\''
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteRune(quote)
	for _, r := range s {
		switch {
		case r == quote || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case printable(r):
			b.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteRune(quote)
	return b.String()
}

// Copy of the expression e in context c, CPython's _PyPegen_set_expr_context: a Name, Attribute or Subscript, and a Starred, List or
// Tuple with its parts too; any other expression as it is
func setCtx(e *Node, c Kind) *Node {
	switch e.Kind {
	case NameExpr, Attribute, Subscript, Starred, List, Tuple:
	default:
		return e
	}
	n := *e
	n.Fields = slices.Clone(e.Fields)
	n.Fields[len(n.Fields)-1] = ctxOf(c, e)
	switch e.Kind {
	case Starred:
		n.Fields[0] = []*Node{setCtx(e.Fields[0][0], c)}
	case List, Tuple:
		elts := make([]*Node, len(e.Fields[0]))
		for i, elt := range e.Fields[0] {
			elts[i] = setCtx(elt, c)
		}
		n.Fields[0] = elts
	}
	return &n
}

// What CPython calls the expression e in its messages (_PyPegen_get_expr_name)
func (p *parser) exprName(e *Node) string {
	switch e.Kind {
	case Attribute:
		return "attribute"
	case Subscript:
		return "subscript"
	case Starred:
		return "starred"
	case NameExpr:
		return "name"
	case List:
		return "list"
	case Tuple:
		return "tuple"
	case Lambda:
		return "lambda"
	case Call:
		return "function call"
	case BoolOp, BinOp, UnaryOp:
		return "expression"
	case GeneratorExp:
		return "generator expression"
	case Yield, YieldFrom:
		return "yield expression"
	case Await:
		return "await expression"
	case ListComp:
		return "list comprehension"
	case SetComp:
		return "set comprehension"
	case DictComp:
		return "dict comprehension"
	case Dict:
		return "dict literal"
	case Set:
		return "set display"
	case JoinedStr, FormattedValue:
		return "f-string expression"
	case TemplateStr, Interpolation:
		return "t-string expression"
	case Constant:
		if !e.IsStr && e.Int == 0 {
			switch p.src[e.Start:e.End] {
			case "None", "True", "False":
				return p.src[e.Start:e.End]
			case "...":
				return "ellipsis"
			}
		}
		return "literal"
	case Compare:
		return "comparison"
	case IfExp:
		return "conditional expression"
	case NamedExpr:
		return "named expression"
	}
	return "expression"
}

// invalid_expression
func (p *parser) invalidExpression() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	start := p.pos
	// STRING (!STRING expression_without_invalid)+ STRING, from the first expression between the strings to the last
	if p.kind(String) != nil {
		var first, last *Node
		if p.enter(1) {
			for p.tok().Kind != String && p.enter(1) {
				e := p.expressionWithoutInvalid()
				p.leave(1)
				if e == nil {
					break
				}
				if first == nil {
					first = e
				}
				last = e
			}
			p.leave(1)
		}
		if first != nil && p.kind(String) != nil {
			p.raise(to(p.nodeSpan(first), p.nodeSpan(last)), "invalid syntax. Is this intended to be part of the string?")
			return
		}
	}
	// !(NAME STRING | SOFT_KEYWORD) disjunction expression_without_invalid
	p.pos = start
	nameString := false
	if p.enter(1) {
		nameString = p.name() != nil && p.tok().Kind == String
		p.leave(1)
	}
	p.pos = start
	if !nameString && !p.softKeyword() {
		if a := p.disjunction(); a != nil {
			if b := p.expressionWithoutInvalid(); b != nil && !legacyStatement(a) && p.levels[p.pos-1] != 0 {
				p.raise(to(p.nodeSpan(a), p.nodeSpan(b)), "invalid syntax. Perhaps you forgot a comma?")
				return
			}
		}
	}
	// disjunction 'if' disjunction !('else'|':') and disjunction 'if' disjunction 'else' !expression
	p.pos = start
	if a := p.disjunction(); a != nil && p.word("if") != nil {
		if b := p.disjunction(); b != nil {
			if !p.is("else") && !p.is(":") {
				p.raise(to(p.nodeSpan(a), p.nodeSpan(b)), "expected 'else' after 'if' expression")
				return
			}
			if p.word("else") != nil {
				mark := p.pos
				if p.expression() == nil {
					p.pos = mark
					p.raiseNext("expected expression after 'else', but statement is given")
					return
				}
				p.pos = mark
			}
		}
	}
	// (pass_stmt|break_stmt|continue_stmt) 'if' disjunction 'else' simple_stmt, at the statement
	p.pos = start
	if a := p.tok(); a.Kind == Name && (a.Text == "pass" || a.Text == "break" || a.Text == "continue") && p.enter(2) {
		p.pos++
		p.leave(2)
		if p.word("if") != nil && p.disjunction() != nil && p.word("else") != nil && p.simpleStmt() != nil {
			p.raise(p.tokSpan(a), "expected expression before 'if', but statement is given")
			return
		}
	}
	// 'lambda' [lambda_params] ':' &FSTRING_MIDDLE and &TSTRING_MIDDLE, from the lambda to its colon
	p.pos = start
	if a := p.word("lambda"); a != nil {
		p.params(true)
		if b := p.op(":"); b != nil {
			switch p.tok().Kind {
			case FStringMiddle:
				p.raise(to(p.tokSpan(a), p.tokSpan(b)), "f-string: lambda expressions are not allowed without parentheses")
				return
			case TStringMiddle:
				p.raise(to(p.tokSpan(a), p.tokSpan(b)), "t-string: lambda expressions are not allowed without parentheses")
				return
			case Op:
				if p.tok().Text == "}" && p.inField != 0 {
					p.raise(to(p.tokSpan(a), p.tokSpan(b)), "%c-string: lambda expressions are not allowed without parentheses", p.inField)
					return
				}
			}
		}
	}
	p.pos = start
}

// Whether e is the name of a Python 2 statement, print or exec (_PyPegen_check_legacy_stmt)
func legacyStatement(e *Node) bool {
	return e.Kind == NameExpr && (e.Ident == "print" || e.Ident == "exec")
}

// invalid_legacy_expression: NAME !'(' star_expressions
func (p *parser) invalidLegacyExpression() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	start := p.pos
	if a := p.name(); a != nil && !p.is("(") {
		if b := p.starExpressions(); b != nil {
			if id := p.ident(a); id == "print" || id == "exec" {
				p.raise(to(p.tokSpan(a), p.nodeSpan(b)), "Missing parentheses in call to '%s'. Did you mean %s(...)?", id, id)
				return
			}
		}
	}
	p.pos = start
}

// invalid_named_expression (memo)
func (p *parser) invalidNamedExpression() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	p.memoNode(ruleInvalidNamedExpression, func() *Node {
		start := p.pos
		// expression ':=' expression
		if a := p.expression(); a != nil && p.op(":=") != nil && p.expression() != nil {
			p.raise(p.nodeSpan(a), "cannot use assignment expressions with %s", p.exprName(a))
			return nil
		}
		// NAME '=' bitwise_or !('='|':='), from the name to the value
		p.pos = start
		if a := p.name(); a != nil && p.op("=") != nil {
			if b := p.bitwiseOr(); b != nil && !p.is("=") && !p.is(":=") {
				p.raise(to(p.tokSpan(a), p.nodeSpan(b)), "invalid syntax. Maybe you meant '==' or ':=' instead of '='?")
				return nil
			}
		}
		// !(list|tuple|genexp|'True'|'None'|'False') bitwise_or '=' bitwise_or !('='|':='), the lookahead a group CPython reads with a
		// rule of its own
		p.pos = start
		excluded := false
		if p.enter(1) {
			excluded = p.list() != nil || p.tuple() != nil || p.genexp() != nil || p.is("True") || p.is("None") || p.is("False")
			p.leave(1)
		}
		p.pos = start
		if !excluded && p.err == nil {
			if a := p.bitwiseOr(); a != nil && p.op("=") != nil && p.bitwiseOr() != nil && !p.is("=") && !p.is(":=") {
				p.raise(p.nodeSpan(a), "cannot assign to %s here. Maybe you meant '==' instead of '='?", p.exprName(a))
				return nil
			}
		}
		p.pos = start
		return nil
	})
}

// invalid_arguments
func (p *parser) invalidArguments() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	start := p.pos
	// ((','.(starred_expression | (assignment_expression | expression !':=') !'=')+ ',' kwargs) | kwargs) ','
	// ','.(starred_expression !'=')+
	read := p.gather(",", p.positionalArg) != nil && p.op(",") != nil && p.kwargs() != nil
	if !read {
		p.pos = start
		read = p.kwargs() != nil
	}
	if a := p.op(","); read && a != nil {
		unpacked := p.gather(",", func() *Node {
			mark := p.pos
			if s := p.starredExpression(); s != nil && !p.is("=") {
				return s
			}
			p.pos = mark
			return nil
		})
		if unpacked != nil {
			p.raise(p.toCursor(p.tokSpan(a)), "iterable argument unpacking follows keyword argument unpacking")
			return
		}
	}
	// expression for_if_clauses ',' [args | expression for_if_clauses], from the expression to the last item of its comprehension
	p.pos = start
	if a := p.expression(); a != nil {
		if gens := p.forIfClauses(); gens != nil && p.op(",") != nil {
			mark := p.pos
			if _, ok := p.args(); !ok {
				p.pos = mark
				if p.expression() == nil || p.forIfClauses() == nil {
					p.pos = mark
				}
			}
			p.raise(to(p.nodeSpan(a), p.nodeSpan(lastComprehensionItem(gens))), "Generator expression must be parenthesized")
			return
		}
	}
	// NAME '=' expression for_if_clauses, from the name to the '='
	p.pos = start
	if a := p.name(); a != nil {
		if b := p.op("="); b != nil && p.expression() != nil && p.forIfClauses() != nil {
			p.raise(to(p.tokSpan(a), p.tokSpan(b)), "invalid syntax. Maybe you meant '==' or ':=' instead of '='?")
			return
		}
	}
	// (args ',')? NAME '=' &(',' | ')'), from the name to the '='
	p.pos = start
	if _, ok := p.args(); !ok || p.op(",") == nil {
		p.pos = start
	}
	if a := p.name(); a != nil {
		if b := p.op("="); b != nil && (p.is(",") || p.is(")")) {
			p.raise(to(p.tokSpan(a), p.tokSpan(b)), "expected argument value expression")
			return
		}
	}
	// args for_if_clauses, an error only when more than one argument comes before the comprehension
	// (_PyPegen_nonparen_genexp_in_call): from the last argument to the last item of the comprehension
	p.pos = start
	if a, ok := p.args(); ok {
		if gens := p.forIfClauses(); gens != nil && len(a.args) > 1 {
			p.raise(to(p.nodeSpan(a.args[len(a.args)-1]), p.nodeSpan(lastComprehensionItem(gens))),
				"Generator expression must be parenthesized")
			return
		}
	}
	// args ',' expression for_if_clauses
	p.pos = start
	if _, ok := p.args(); ok && p.op(",") != nil {
		if a := p.expression(); a != nil {
			if gens := p.forIfClauses(); gens != nil {
				p.raise(to(p.nodeSpan(a), p.nodeSpan(lastComprehensionItem(gens))), "Generator expression must be parenthesized")
				return
			}
		}
	}
	// args ',' args (_PyPegen_arguments_parsing_error)
	p.pos = start
	if a, ok := p.args(); ok && p.op(",") != nil {
		if _, ok := p.args(); ok {
			for _, kw := range a.keywords {
				if kw.Ident == "" {
					p.raiseLast(classSyntax, "positional argument follows keyword argument unpacking")
					return
				}
			}
			p.raiseLast(classSyntax, "positional argument follows keyword argument")
			return
		}
	}
	p.pos = start
}

// The last item of the last comprehension of gens: its last condition, else its iterable (_PyPegen_get_last_comprehension_item)
func lastComprehensionItem(gens []*Node) *Node {
	last := gens[len(gens)-1]
	if ifs := last.Fields[2]; len(ifs) > 0 {
		return ifs[len(ifs)-1]
	}
	return last.Fields[1][0]
}

// invalid_kwarg
func (p *parser) invalidKwarg() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	start := p.pos
	// ('True'|'False'|'None') '=', from the keyword to the '='
	if t := p.tok(); t.Kind == Name && (t.Text == "True" || t.Text == "False" || t.Text == "None") {
		p.pos++
		if b := p.op("="); b != nil {
			p.raise(to(p.tokSpan(t), p.tokSpan(b)), "cannot assign to %s", t.Text)
			return
		}
	}
	// NAME '=' expression for_if_clauses, from the name to the '='
	p.pos = start
	if a := p.name(); a != nil {
		if b := p.op("="); b != nil && p.expression() != nil && p.forIfClauses() != nil {
			p.raise(to(p.tokSpan(a), p.tokSpan(b)), "invalid syntax. Maybe you meant '==' or ':=' instead of '='?")
			return
		}
	}
	// !(NAME '=') expression '=', from the expression to the '='; the lookahead a group CPython reads with a rule of its own
	p.pos = start
	keyword := false
	if p.enter(1) {
		keyword = p.name() != nil && p.is("=")
		p.leave(1)
	}
	p.pos = start
	if !keyword {
		if a := p.expression(); a != nil {
			if b := p.op("="); b != nil {
				p.raise(to(p.nodeSpan(a), p.tokSpan(b)), `expression cannot contain assignment, perhaps you meant "=="?`)
				return
			}
		}
	}
	// '**' expression '=' expression, from the '**' to the value
	p.pos = start
	if a := p.op("**"); a != nil && p.expression() != nil && p.op("=") != nil {
		if b := p.expression(); b != nil {
			p.raise(to(p.tokSpan(a), p.nodeSpan(b)), "cannot assign to keyword argument unpacking")
			return
		}
	}
	p.pos = start
}

// invalid_comprehension
func (p *parser) invalidComprehension() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	start := p.pos
	open := p.tok()
	if open.Kind != Op || open.Text != "[" && open.Text != "(" && open.Text != "{" {
		return
	}
	p.pos++
	after := p.pos
	// ('[' | '(' | '{') starred_expression for_if_clauses
	if a := p.starredExpression(); a != nil && p.forIfClauses() != nil {
		p.raise(p.nodeSpan(a), "iterable unpacking cannot be used in comprehension")
		return
	}
	if open.Text != "(" {
		// ('[' | '{') star_named_expression ',' star_named_expressions for_if_clauses, to the last of the expressions, and ('[' | '{')
		// star_named_expression ',' for_if_clauses, to the comma
		p.pos = after
		if a := p.starNamedExpression(); a != nil {
			if comma := p.op(","); comma != nil {
				mark := p.pos
				if b := p.starNamedExpressions(); b != nil && p.forIfClauses() != nil {
					p.raise(to(p.nodeSpan(a), p.nodeSpan(b[len(b)-1])), "did you forget parentheses around the comprehension target?")
					return
				}
				p.pos = mark
				if p.forIfClauses() != nil {
					p.raise(to(p.nodeSpan(a), p.tokSpan(comma)), "did you forget parentheses around the comprehension target?")
					return
				}
			}
		}
	}
	p.pos = start
}

// invalid_for_if_clause: 'async'? 'for' (bitwise_or (',' bitwise_or)* [',']) !'in', the group read by a rule of its own and its
// further targets by a loop of a group
func (p *parser) invalidForIfClause() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	p.word("async")
	if p.word("for") == nil || !p.enter(1) {
		return
	}
	read := p.bitwiseOr() != nil
	if read && p.enter(1) {
		for p.enter(1) {
			mark := p.pos
			next := p.op(",") != nil && p.bitwiseOr() != nil
			p.leave(1)
			if !next {
				p.pos = mark
				break
			}
		}
		p.leave(1)
		p.op(",")
	}
	p.leave(1)
	if read && !p.is("in") {
		p.raiseLast(classSyntax, "'in' expected after for-loop variables")
	}
}

// invalid_double_starred_kvpairs: ','.double_starred_kvpair+ ',' invalid_kvpair | expression ':' '*' bitwise_or | expression ':'
// &('}'|',')
func (p *parser) invalidDoubleStarredKvpairs() {
	if !p.enter(1) {
		return
	}
	defer p.leave(1)
	start := p.pos
	if _, values := p.kvpairs(); values != nil && p.op(",") != nil {
		// invalid_kvpair: expression !(':') | expression ':' '*' bitwise_or | expression ':' &('}'|','); the first placed on the key's
		// first line at the byte where the key ends, with an end of 0
		if a := p.expression(); a != nil {
			if !p.is(":") {
				s := p.nodeSpan(a)
				p.raise(span{s.line, s.endCol - 1, s.endLine, 0, a.End - 1}, "':' expected after dictionary key")
				return
			}
			if p.invalidDictValue() {
				return
			}
		}
	}
	p.pos = start
	if p.expression() != nil && p.is(":") && p.invalidDictValue() {
		return
	}
	p.pos = start
}

// The rest of the dictionary rules after a key: ':' '*' bitwise_or and ':' &('}'|','); whether it raised
func (p *parser) invalidDictValue() bool {
	colon := p.op(":")
	if colon == nil {
		return false
	}
	after := p.pos
	if a := p.op("*"); a != nil && p.bitwiseOr() != nil {
		p.raise(p.toCursor(p.tokSpan(a)), "cannot use a starred expression in a dictionary value")
		return true
	}
	p.pos = after
	if p.is("}") || p.is(",") {
		p.raise(p.tokSpan(colon), "expression expected after dictionary key and ':'")
		return true
	}
	return false
}
