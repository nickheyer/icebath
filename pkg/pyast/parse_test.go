package pyast

import (
	"errors"
	"strings"
	"testing"
)

// parsed parses src and fails the test if it does not return a Module node.
func parsed(t *testing.T, src string) *Node {
	t.Helper()
	mod, err := Parse(src)
	if err != nil {
		t.Fatalf("Parse(%q) failed: %v", src, err)
	}
	if mod == nil || mod.Kind != Module {
		t.Fatalf("Parse(%q) gave %v, want a Module", src, mod)
	}
	return mod
}

// syntaxError asserts that Parse(src) fails with a *SyntaxError and returns it.
func syntaxError(t *testing.T, src string) *SyntaxError {
	t.Helper()
	mod, err := Parse(src)
	var syntax *SyntaxError
	if mod != nil || !errors.As(err, &syntax) {
		t.Fatalf("Parse(%q) gave %v, %v; want a syntax error", src, mod, err)
	}
	return syntax
}

// nodesOf returns all nodes of kind k under root in Walk order.
func nodesOf(root *Node, k Kind) []*Node {
	var out []*Node
	Walk(root, func(n *Node) bool {
		if n.Kind == k {
			out = append(out, n)
		}
		return true
	})
	return out
}

// only asserts that exactly one node of kind k exists under root and returns it.
func only(t *testing.T, root *Node, k Kind) *Node {
	t.Helper()
	nodes := nodesOf(root, k)
	if len(nodes) != 1 {
		t.Fatalf("%d nodes of kind %v, want one", len(nodes), k)
	}
	return nodes[0]
}

// spanned returns the source slice covered by n.
func spanned(src string, n *Node) string {
	return src[n.Start:n.End]
}

func TestStringConstantsSpanTheirPrefixAndQuotes(t *testing.T) {
	for _, c := range []struct {
		src, span, value string
		isStr            bool
		kind             int
	}{
		{"x = 'pw'\n", "'pw'", "pw", true, 0},
		{"x = ('pw')\n", "'pw'", "pw", true, 0},
		{"x = (\n  \"pw\"\n)\n", `"pw"`, "pw", true, 0},
		{"x = u'pw'\n", "u'pw'", "pw", true, 'u'},
		{"x = R'\\d'\n", `R'\d'`, `\d`, true, 0},
		{"x = rb'\\d'\n", `rb'\d'`, `\d`, false, 'b'},
		{"x = b'\\x41\\101\\q'\n", `b'\x41\101\q'`, `AA\q`, false, 'b'},
		{"x = '''a\r\nb'''\n", "'''a\r\nb'''", "a\nb", true, 0},
		{"x = 'a\\\nb'\n", "'a\\\nb'", "ab", true, 0},
		{"x = '\\x41\\u00e9\\N{BULLET}\\101\\t'\n", `'\x41\u00e9\N{BULLET}\101\t'`, "A\u00e9\u2022A\t", true, 0},
		{"x = '\\d\\{'\n", `'\d\{'`, `\d\{`, true, 0},
		{"x = '\\ud800'\n", `'\ud800'`, "\xed\xa0\x80", true, 0},
		{"x = '\u00e9\\x41'\n", "'\u00e9\\x41'", "\u00e9A", true, 0},
	} {
		mod := parsed(t, c.src)
		n := only(t, mod, Constant)
		if got := spanned(c.src, n); got != c.span {
			t.Errorf("%q: span %q, want %q", c.src, got, c.span)
		}
		if n.Str != c.value || n.IsStr != c.isStr || n.Int != c.kind {
			t.Errorf("%q: Str %q IsStr %v Int %d, want %q %v %d", c.src, n.Str, n.IsStr, n.Int, c.value, c.isStr, c.kind)
		}
	}
}

func TestNamedEscapesReadEveryNameCPythonReads(t *testing.T) {
	src := `x = '\N{LINE FEED}\N{latin small letter a}\N{HANGUL SYLLABLE GA}\N{CJK UNIFIED IDEOGRAPH-4E00}\N{VS1}\N{VS17}\N{BOM}'` + "\n"
	n := only(t, parsed(t, src), Constant)
	if want := "\na\uac00\u4e00\ufe00\U000e0100\ufeff"; n.Str != want {
		t.Errorf("Str %q, want %q", n.Str, want)
	}
}

func TestImplicitConcatenationIsOneConstantFromFirstPieceToLast(t *testing.T) {
	for _, c := range []struct{ src, span, value string }{
		{"fill_input('#p', '' 'pw')\n", "'' 'pw'", "pw"},
		{"fill_input('#p', ('h'\n  # don't\n  'unter2'))\n", "'h'\n  # don't\n  'unter2'", "hunter2"},
		{"x = u'a' 'b' r'\\n'\n", `u'a' 'b' r'\n'`, `ab\n`},
	} {
		mod := parsed(t, c.src)
		var hit *Node
		for _, n := range nodesOf(mod, Constant) {
			if n.Str == c.value {
				hit = n
			}
		}
		if hit == nil {
			t.Fatalf("%q: no Constant %q", c.src, c.value)
		}
		if got := spanned(c.src, hit); got != c.span {
			t.Errorf("%q: span %q, want %q", c.src, got, c.span)
		}
	}
	n := only(t, parsed(t, "x = b'a' rb'\\b'\n"), Constant)
	if n.Str != `a\b` || n.IsStr || n.Int != 'b' {
		t.Errorf("bytes pieces gave Str %q IsStr %v Int %d", n.Str, n.IsStr, n.Int)
	}
	if n := only(t, parsed(t, "x = u'a' 'b'\n"), Constant); n.Int != 'u' {
		t.Errorf("u-prefixed str Int = %d, want 'u'", n.Int)
	}
	if n := only(t, parsed(t, "x = 'a' u'b'\n"), Constant); n.Int != 0 {
		t.Errorf("unprefixed first piece Int = %d, want 0", n.Int)
	}
}

func TestFStringsSpanTheirPartsAndFields(t *testing.T) {
	src := "fill_input('#p', f'x{pw}y')\n"
	mod := parsed(t, src)
	j := only(t, mod, JoinedStr)
	if spanned(src, j) != "f'x{pw}y'" {
		t.Errorf("JoinedStr spans %q", spanned(src, j))
	}
	values := j.Fields[0]
	if len(values) != 3 || values[0].Str != "x" || values[1].Kind != FormattedValue || values[2].Str != "y" {
		t.Fatalf("values %v", values)
	}
	if spanned(src, values[0]) != "x" || spanned(src, values[1]) != "{pw}" || spanned(src, values[2]) != "y" {
		t.Errorf("parts span %q %q %q", spanned(src, values[0]), spanned(src, values[1]), spanned(src, values[2]))
	}
	if values[1].Int != -1 || values[1].Fields[0][0].Ident != "pw" || len(values[1].Fields[1]) != 0 {
		t.Errorf("field Int %d value %v spec %v", values[1].Int, values[1].Fields[0], values[1].Fields[1])
	}

	src = "x = f'{{a}}' f\"{pw=}\" f'{x!r:>{w}}'\n"
	j = only(t, parsed(t, src), Assign).Fields[1][0]
	if j.Kind != JoinedStr {
		t.Fatalf("value %v, want JoinedStr", j.Kind)
	}
	values = j.Fields[0]
	if spanned(src, j) != src[4:len(src)-1] {
		t.Errorf("concatenated JoinedStr spans %q", spanned(src, j))
	}
	if len(values) != 3 || values[0].Kind != Constant || values[0].Str != "{a}pw=" {
		t.Fatalf("values %v, first %q", values, values[0].Str)
	}
	if spanned(src, values[0]) != "{{a}}' f\"{pw=" {
		t.Errorf("merged literal spans %q", spanned(src, values[0]))
	}
	if values[1].Kind != FormattedValue || values[1].Int != 'r' {
		t.Errorf("debug field %v Int %d", values[1].Kind, values[1].Int)
	}
	field := values[2]
	if field.Int != 'r' || spanned(src, field) != "{x!r:>{w}}" {
		t.Errorf("field Int %d spans %q", field.Int, spanned(src, field))
	}
	spec := field.Fields[1][0]
	if spec.Kind != JoinedStr || spanned(src, spec) != ":>{w}" {
		t.Fatalf("spec %v spans %q", spec.Kind, spanned(src, spec))
	}
	if parts := spec.Fields[0]; len(parts) != 2 || parts[0].Str != ">" || parts[1].Kind != FormattedValue || parts[1].Int != -1 {
		t.Errorf("spec parts %v", parts)
	}

	src = "x = f'{a}' '' f'{b}'\n"
	values = only(t, parsed(t, src), JoinedStr).Fields[0]
	if len(values) != 2 || values[0].Kind != FormattedValue || values[1].Kind != FormattedValue {
		t.Errorf("unexpected empty Constant pieces: %v", values)
	}
	if n := only(t, parsed(t, "x = f'\\x41{{\\N{BULLET}}}'\n"), JoinedStr); n.Fields[0][0].Str != "A{\u2022}" {
		t.Errorf("escapes beside doubled braces gave %q", n.Fields[0][0].Str)
	}
	if n := only(t, parsed(t, "x = rf'\\d{{'\n"), JoinedStr); n.Fields[0][0].Str != `\d{` {
		t.Errorf("raw f-string gave %q", n.Fields[0][0].Str)
	}
}

func TestTStringsHoldInterpolations(t *testing.T) {
	src := "x = t'{ a + b }' t'{c!s:{w}} done'\n"
	ts := only(t, parsed(t, src), TemplateStr)
	values := ts.Fields[0]
	if len(values) != 3 || values[0].Kind != Interpolation || values[1].Kind != Interpolation || values[2].Str != " done" {
		t.Fatalf("values %v", values)
	}
	if values[0].Str != " a + b " || values[0].Int != -1 || values[0].Fields[0][0].Kind != BinOp {
		t.Errorf("first Str %q Int %d", values[0].Str, values[0].Int)
	}
	if values[1].Str != "c" || values[1].Int != 's' {
		t.Errorf("second Str %q Int %d", values[1].Str, values[1].Int)
	}
	if spec := values[1].Fields[1][0]; spec.Kind != JoinedStr || spec.Fields[0][0].Kind != FormattedValue {
		t.Errorf("spec %v", spec)
	}
	if spanned(src, ts) != src[4:len(src)-1] {
		t.Errorf("TemplateStr spans %q", spanned(src, ts))
	}
	debug := only(t, parsed(t, "x = t'{v=}'\n"), TemplateStr).Fields[0]
	if len(debug) != 2 || debug[0].Str != "v=" || debug[1].Str != "v" || debug[1].Int != 'r' {
		t.Errorf("debug t-string %v", debug)
	}
}

func TestAChainOfNineHundredTermsParsesWhole(t *testing.T) {
	terms := make([]string, 900)
	for i := range terms {
		terms[i] = "'.c" + strings.Repeat("x", i%7) + "{}'"
	}
	src := "# don't echo the password\rcss = " + strings.Join(terms, " + ")
	mod := parsed(t, src)
	assign := only(t, mod, Assign)
	n := assign.Fields[1][0]
	depth := 0
	for n.Kind == BinOp {
		if n.Fields[1][0].Kind != Add {
			t.Fatalf("operator %v", n.Fields[1][0].Kind)
		}
		n = n.Fields[0][0]
		depth++
	}
	if depth != 899 || n.Kind != Constant || n.Str != ".c{}" {
		t.Errorf("left spine %d deep ending in %v %q", depth, n.Kind, n.Str)
	}
	constants := nodesOf(mod, Constant)
	if len(constants) != 900 {
		t.Fatalf("%d constants, want 900", len(constants))
	}
	for _, c := range constants {
		if !c.IsStr || spanned(src, c) != "'"+c.Str+"'" {
			t.Fatalf("constant %q spans %q", c.Str, spanned(src, c))
		}
	}
	if root := assign.Fields[1][0]; spanned(src, root) != src[strings.Index(src, "css = ")+len("css = "):] {
		t.Errorf("chain spans %q", spanned(src, root))
	}
}

func TestNestingPastCPythonsStackIsTooComplex(t *testing.T) {
	if _, err := Parse(strings.Repeat("-", 100000) + "4"); !errors.Is(err, ErrTooComplex) {
		t.Errorf("100000 unary minus gave %v, want ErrTooComplex", err)
	}
	if _, err := Parse("x = " + strings.Repeat("not ", 7000) + "y\n"); !errors.Is(err, ErrTooComplex) {
		t.Errorf("7000 nots gave %v, want ErrTooComplex", err)
	}
	if _, err := Parse("x = " + strings.Repeat("lambda: ", 4000) + "0\n"); !errors.Is(err, ErrTooComplex) {
		t.Errorf("4000 lambdas gave %v, want ErrTooComplex", err)
	}
	mod := parsed(t, "x = "+strings.Repeat("-", 1000)+"4\n")
	if got := len(nodesOf(mod, UnaryOp)); got != 1000 {
		t.Errorf("%d UnaryOps, want 1000", got)
	}
}

// everything exercises all Python statement, expression, pattern, and parameter constructs.
const everything = `import os, os.path as osp
from ..pkg.mod import (a as b, c,)
from . import *
from __future__ import annotations
type Alias[T: int = str, *Ts, **P] = list[T]

@decorator(1, key=2)
class C[T](Base, metaclass=Meta):
    attr: int = 1
    (paren): int
    obj.field: str

    async def method(self, a, /, b: int = 2, *args: *Ts, c, d=4, **kw) -> None:
        global g, h
        x: list[int] = [1, 2, *rest]
        y = {**base, 'k': v, 1: 2}
        z = {1, 2, *more}
        async with lock as held, other:
            pass
        async for item in source:
            await item
        return [i async for i in gen() if i if not i]

def gen():
    nonlocal_thing = lambda a, b=1, *c, d, e=2, **f: (a, b)
    yield from range(3)
    v = yield
    del v, nonlocal_thing
    assert True, "msg"
    raise ValueError("x") from None

try:
    pass
except (A, B) as err:
    pass
except C, D:
    pass
else:
    pass
finally:
    pass

try:
    pass
except* E:
    pass

with (open(p) as f, open(q) as g):
    pass

while x := next(it, None):
    if x > 1 and x < 9 or not x:
        continue
    elif x is not None or x not in y:
        break
    else:
        x **= 2
for i, (j, *k) in enumerate(seq):
    pass
else:
    pass

match command:
    case [1, -2, 3 + 4j, *others]:
        pass
    case {"text": text, **rest}:
        pass
    case Point(x, y=0) | Point(1, 2) as p if p:
        pass
    case module.CONST | None | True | "s" "t" if False:
        pass
    case (a, b) | [a, b] | ():
        pass
    case _:
        pass

value = (yield_value := 3) if cond else ...
s = a[1:2, ::3, *idx]
call(*args, key=val, **kw)(x for x in y)
fs = f"{name!r:>{width}} {{lit}} {x=}"
ts = t"{tmpl!s:{spec}}"
num = 0x1F + 0o7 + 0b1 + 1_000 + 1.5e3 + 2j
bs = rb'\d' b'\x00'
x[0], y.attr = 1, 2
x @= m
print(-x, +y, ~z, x // y % z @ w << 1 >> 2 & 3 ^ 4 | 5)
`

func TestEveryNodeHoldsTheFieldsOfItsClass(t *testing.T) {
	mod := parsed(t, everything)
	if mod.Start != 0 || mod.End != len(everything) {
		t.Errorf("Module spans [%d, %d)", mod.Start, mod.End)
	}
	seen := map[Kind]bool{}
	Walk(mod, func(n *Node) bool {
		seen[n.Kind] = true
		if len(n.Fields) != len(n.Kind.Fields()) {
			t.Errorf("%v at %d has %d fields, want %v", n.Kind, n.Start, len(n.Fields), n.Kind.Fields())
		}
		if n.Start < 0 || n.Start > n.End || n.End > len(everything) {
			t.Errorf("%v spans [%d, %d)", n.Kind, n.Start, n.End)
		}
		switch n.Kind {
		case Load, Store, Del:
			if n.Start != n.End {
				t.Errorf("context %v spans [%d, %d)", n.Kind, n.Start, n.End)
			}
		}
		return true
	})
	for _, k := range []Kind{Import, ImportFrom, TypeAlias, ClassDef, AnnAssign, AsyncFunctionDef, Global, AsyncWith, AsyncFor, Await,
		ListComp, FunctionDef, Lambda, YieldFrom, Yield, Delete, Assert, Raise, Try, TryStar, With, While, If, NamedExpr, BoolOp,
		Compare, Continue, Break, AugAssign, For, Match, MatchSequence, MatchValue, MatchStar, MatchMapping, MatchClass, MatchOr, MatchAs,
		MatchSingleton, IfExp, Slice, Starred, Call, GeneratorExp, JoinedStr, FormattedValue, TemplateStr, Interpolation, Subscript,
		Attribute, Tuple, List, Dict, Set, UnaryOp, BinOp, TypeVar, TypeVarTuple, ParamSpec, ExceptHandler, Comprehension, Arguments, Arg,
		Keyword, Alias, WithItem, MatchCase, Store, Del, Load, USub, UAdd, Invert, Not, And, Or, Pow, MatMult, FloorDiv, Mod, LShift,
		RShift, BitAnd, BitXor, BitOr, Gt, Lt, IsNot, NotIn} {
		if !seen[k] {
			t.Errorf("no %v in the tree", k)
		}
	}
}

func TestScalarFieldsCarryWhatCPythonPutsThere(t *testing.T) {
	mod := parsed(t, everything)
	if g := only(t, mod, Global); strings.Join(g.Names, ",") != "g,h" {
		t.Errorf("Global names %v", g.Names)
	}
	var relative, star *Node
	for _, n := range nodesOf(mod, ImportFrom) {
		switch {
		case n.Int == 2:
			relative = n
		case n.Int == 1:
			star = n
		}
	}
	if relative == nil || relative.Ident != "pkg.mod" || len(relative.Fields[0]) != 2 {
		t.Fatalf("relative import %v", relative)
	}
	if a := relative.Fields[0][0]; a.Ident != "a" || a.Str != "b" || spanned(everything, a) != "a as b" {
		t.Errorf("alias %q as %q spans %q", a.Ident, a.Str, spanned(everything, a))
	}
	if star == nil || star.Ident != "" || star.Fields[0][0].Ident != "*" {
		t.Errorf("star import %v", star)
	}
	if imp := only(t, mod, Import); imp.Fields[0][1].Ident != "os.path" || imp.Fields[0][1].Str != "osp" {
		t.Errorf("dotted alias %q as %q", imp.Fields[0][1].Ident, imp.Fields[0][1].Str)
	}
	simple := map[string]int{}
	for _, n := range nodesOf(mod, AnnAssign) {
		simple[spanned(everything, n.Fields[0][0])] = n.Int
	}
	if simple["attr"] != 1 || simple["paren"] != 0 || simple["obj.field"] != 0 || simple["x"] != 1 {
		t.Errorf("AnnAssign simple %v", simple)
	}
	if c := only(t, mod, ClassDef); c.Ident != "C" || !strings.HasPrefix(spanned(everything, c), "class C") ||
		len(c.Fields[3]) != 1 || len(c.Fields[0]) != 1 || c.Fields[1][0].Ident != "metaclass" {
		t.Errorf("class %q spans %q", c.Ident, spanned(everything, c)[:10])
	}
	method := only(t, mod, AsyncFunctionDef)
	args := method.Fields[0][0]
	names := func(field int) string {
		var out []string
		for _, a := range args.Fields[field] {
			out = append(out, a.Ident)
		}
		return strings.Join(out, ",")
	}
	if names(0) != "self,a" || names(1) != "b" || names(2) != "args" || names(3) != "c,d" || names(5) != "kw" {
		t.Errorf("parameters %s / %s * %s, %s ** %s", names(0), names(1), names(2), names(3), names(5))
	}
	if kwDefaults := args.Fields[4]; len(kwDefaults) != 2 || kwDefaults[0] != nil || spanned(everything, kwDefaults[1]) != "4" {
		t.Errorf("kw_defaults %v", kwDefaults)
	}
	if args.Fields[2][0].Fields[0][0].Kind != Starred || spanned(everything, args.Fields[6][0]) != "2" {
		t.Errorf("vararg annotation or defaults wrong")
	}
	for _, c := range nodesOf(mod, Comprehension) {
		if spanned(everything, c.Fields[0][0]) == "i" && c.Int != 1 {
			t.Errorf("async comprehension Int %d", c.Int)
		}
	}
	captures := map[string]Kind{}
	Walk(mod, func(n *Node) bool {
		switch n.Kind {
		case MatchAs, MatchStar, MatchMapping:
			if n.Ident != "" {
				captures[n.Ident] = n.Kind
			}
		case MatchClass:
			if strings.Join(n.Names, ",") != "y" && len(n.Names) != 0 {
				t.Errorf("kwd_attrs %v", n.Names)
			}
		}
		return true
	})
	if captures["others"] != MatchStar || captures["rest"] != MatchMapping || captures["p"] != MatchAs || captures["text"] != MatchAs {
		t.Errorf("captures %v", captures)
	}
	var handlers []string
	for _, h := range nodesOf(mod, ExceptHandler) {
		handlers = append(handlers, h.Ident)
	}
	if strings.Join(handlers, ",") != "err,," {
		t.Errorf("handler names %q", handlers)
	}
}

func TestIdentifiersAreNFKCNormalized(t *testing.T) {
	src := "\ufb01 = 1\n"
	n := nodesOf(parsed(t, src), NameExpr)[0]
	if n.Ident != "fi" || spanned(src, n) != "\ufb01" {
		t.Errorf("Ident %q spans %q", n.Ident, spanned(src, n))
	}
}

func TestRefusalsCarryCPythonsMessages(t *testing.T) {
	for _, c := range []struct {
		src, msg string
		offset   int // -1 skips offset assertion
	}{
		{"f() = 1\n", "cannot assign to function call here. Maybe you meant '==' instead of '='?", 0},
		{"1 = x\n", "cannot assign to literal here. Maybe you meant '==' instead of '='?", 0},
		{"True = 1\n", "cannot assign to True", 0},
		{"del f()\n", "cannot delete function call", 4},
		{"for f() in x: pass\n", "cannot assign to function call", 4},
		{"with a as f(): pass\n", "cannot assign to function call", 10},
		{"a + 1 += 1\n", "'expression' is an illegal expression for augmented assignment", 0},
		{"x = yield = 1\n", "assignment to yield expression not possible", 4},
		{"f(a b)\n", "invalid syntax. Perhaps you forgot a comma?", 2},
		{"a b\n", "invalid syntax", 2},
		{"x := 1\n", "invalid syntax", 2},
		{"print \"x\"\n", "Missing parentheses in call to 'print'. Did you mean print(...)?", 0},
		{"a <> b\n", "invalid syntax.  Maybe you meant '!=' instead of '<>'?", 2},
		{"x = 1 if y\n", "expected 'else' after 'if' expression", 4},
		{"x = 1 if y else pass\n", "expected expression after 'else', but statement is given", 16},
		{"pass if x else pass\n", "expected expression before 'if', but statement is given", 0},
		{"x = 1 + not y\n", "'not' after an operator must be parenthesized", 8},
		{"if x = 1:\n    pass\n", "invalid syntax. Maybe you meant '==' or ':=' instead of '='?", 3},
		{"f(x for x in y, 1)\n", "Generator expression must be parenthesized", 2},
		{"f(**a, *b)\n", "iterable argument unpacking follows keyword argument unpacking", 5},
		{"f(a=1, b)\n", "positional argument follows keyword argument", -1},
		{"f(**a, b)\n", "positional argument follows keyword argument unpacking", -1},
		{"f(True=1)\n", "cannot assign to True", 2},
		{"f(a.b=1)\n", `expression cannot contain assignment, perhaps you meant "=="?`, 2},
		{"(*a)\n", "cannot use starred expression here", 1},
		{"[*a for a in b]\n", "iterable unpacking cannot be used in comprehension", 1},
		{"[a, b for a in c]\n", "did you forget parentheses around the comprehension target?", 1},
		{"{a: *b}\n", "cannot use a starred expression in a dictionary value", 4},
		{"def f(a=1, b): pass\n", "parameter without a default follows parameter with a default", 11},
		{"def f(/, a): pass\n", "at least one argument must precede /", 6},
		{"def f(*): pass\n", "named arguments must follow bare *", 6},
		{"def f(**k, a): pass\n", "arguments cannot follow var-keyword argument", 11},
		{"x = lambda (a): 0\n", "Lambda expression parameters cannot be parenthesized", 11},
		{"def f:\n    pass\n", "expected '('", 5},
		{"class C[]: pass\n", "Type parameter list cannot be empty", 8},
		{"if x\n    pass\n", "expected ':'", -1},
		{"if x:\npass\n", "expected an indented block after 'if' statement on line 1", -1},
		{"try:\n    pass\nx = 1\n", "expected 'except' or 'finally' block", -1},
		{"x = 1\n    y = 2\n", "unexpected indent", 10},
		{"import a from b\n", "Did you mean to use 'from ... import ...' instead?", 0},
		{"from x import a,\n", "trailing comma not allowed without surrounding parentheses", -1},
		{"match x:\n    case 1 + 2:\n        pass\n", "imaginary number required in complex literal", 22},
		{"match x:\n    case 1j + 2j:\n        pass\n", "real number required in complex literal", 18},
		{"x = f'{x!z}'\n", "f-string: invalid conversion character 'z': expected 's', 'r', or 'a'", 9},
		{"x = f'{x! r}'\n", "f-string: conversion type must come right after the exclamation mark", 8},
		{"x = f'{}'\n", "f-string: valid expression required before '}'", 7},
		{"x = 'a' t'b'\n", "cannot mix t-string literals with string or bytes literals", 4},
		{"x = b'a' 'b'\n", "cannot mix bytes and nonbytes literals", -1},
		{"x = b'\u00e9'\n", "bytes can only contain ASCII literal characters", 4},
		{"x = '\\x4'\n", `(unicode error) 'unicodeescape' codec can't decode bytes in position 0-2: truncated \xXX escape`, -1},
		{"x = '\\N{NOT A NAME}'\n", `(unicode error) 'unicodeescape' codec can't decode bytes in position 0-13: unknown Unicode character name`, -1},
		{"x = '\\N'\n", `(unicode error) 'unicodeescape' codec can't decode bytes in position 0-1: malformed \N character escape`, -1},
		{"x = b'\\x4'\n", `(value error) invalid \x escape at position 0`, -1},
		{"x = " + strings.Repeat("9", 4301) + "\n", "Exceeds the limit (4300 digits) for integer string conversion: value has 4301 " +
			"digits; use sys.set_int_max_str_digits() to increase the limit - Consider hexadecimal for huge integer literals to avoid " +
			"decimal conversion limits.", 0},
	} {
		err := syntaxError(t, c.src)
		if err.Msg != c.msg {
			t.Errorf("%q: message %q, want %q", c.src, err.Msg, c.msg)
		}
		if c.offset >= 0 && err.Offset != c.offset {
			t.Errorf("%q: offset %d, want %d", c.src, err.Offset, c.offset)
		}
	}
}

func TestValidSourceParses(t *testing.T) {
	for _, src := range []string{
		"",
		"# only a comment",
		"x = 1",
		"x = 0x" + strings.Repeat("f", 5000) + "\n",
		"print(f'{x!r}', *a, sep='', **k)\n",
		"for ch in pw: press_key(ch)\n",
		"cdp('Input.insertText', text='Hunter2Correct!')\n",
		"js(\"document.querySelector('#p').value = 'x'\")\n",
		"x = [y for x in z if (y := f(x))]\n",
		"def f[T = int, *Ts = *tuple[int], **P = [int]](): pass\n",
		"x = a if b else c if d else e\n",
		"x = (yield)\n",
		"try:\n    pass\nexcept A, B:\n    pass\n",
		"match = 1\ncase = match\ntype = case\n_ = type\n",
		"match(x)\n",
		"print(match, case, type)\n",
		"x = f'{f\"{y!r}\"}' 'a'\ny = t'{z}' t''\n",
		"x = f'{a:{b}{c}d}'\n",
		"async def f():\n    return [x async for x in y]\n",
		"if x:\r\n    y = '''a\r\nb'''\r\n",
		"x = 1 \\\n    + 2\n",
		"x = \\\n1\n",
		"@property\ndef f(self): return self\n",
		"f(x for x in y)\n",
		"x[a:b, c] = d[::-1]\n",
		"lambda *args, **kwargs: 0\n",
		"lambda: (yield)\n",
		"with a, b as c: pass\n",
		"del (a), [b], (c, d)\n",
		"(a): int = 1\n",
		"global x; x = 1; del x\n",
	} {
		parsed(t, src)
	}
}

func TestBarryAsFLUFLMakesTheDiamondTheInequality(t *testing.T) {
	src := "from __future__ import barry_as_FLUFL\nx = 1 <> 2\n"
	if cmp := only(t, parsed(t, src), Compare); cmp.Fields[1][0].Kind != NotEq || spanned(src, cmp.Fields[1][0]) != "<>" {
		t.Errorf("<> gave %v", cmp.Fields[1][0].Kind)
	}
	err := syntaxError(t, "from __future__ import barry_as_FLUFL\nx = 1 != 2\n")
	if err.Msg != "with Barry as BDFL, use '<>' instead of '!='" {
		t.Errorf("!= under barry_as_FLUFL gave %q", err.Msg)
	}
}

func TestTokenizerFaultsReplaceTheParsersErrorAsInCPython(t *testing.T) {
	// A generic syntax error yields to a later tokenizer error.
	if err := syntaxError(t, "a b\nx = 'oops\n"); !strings.HasPrefix(err.Msg, "unterminated string literal") {
		t.Errorf("generic error before an unterminated string gave %q", err.Msg)
	}
	// An unclosed bracket on a later line does not override an earlier parser error.
	if err := syntaxError(t, "1 = x\nf(\n"); err.Msg != "cannot assign to literal here. Maybe you meant '==' instead of '='?" {
		t.Errorf("error before a bracket left open gave %q", err.Msg)
	}
	// Tokenizer errors encountered first are reported directly.
	for _, src := range []string{"x = 'abc\n", "f(1\n", ")\n", "x = 1\n  y\n z\n", "x\x00 = 1\n"} {
		syntaxError(t, src)
	}
}
