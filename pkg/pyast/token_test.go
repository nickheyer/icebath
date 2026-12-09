package pyast

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// Kind and quoted text of each token of src, joined by commas
func stream(t *testing.T, src string) string {
	t.Helper()
	toks, err := Tokenize(src)
	if err != nil {
		t.Fatalf("%q failed: %v", src, err)
	}
	parts := make([]string, len(toks))
	for i, tok := range toks {
		parts[i] = tok.Kind.String() + " " + strconv.Quote(tok.Text)
	}
	return strings.Join(parts, ", ")
}

// The syntax error Tokenize gives for src
func refused(t *testing.T, src string) *SyntaxError {
	t.Helper()
	_, err := Tokenize(src)
	var syntax *SyntaxError
	if !errors.As(err, &syntax) {
		t.Fatalf("%q gave %v, want a syntax error", src, err)
	}
	return syntax
}

// Row from 1 and column in code points of offset off in src, a \r\n, a lone \r and a \n each ending a line
func position(src string, off int) (int, int) {
	row, col := 1, 0
	for i := 0; i < off; {
		switch {
		case strings.HasPrefix(src[i:], "\r\n"):
			row, col, i = row+1, 0, i+2
		case src[i] == '\r' || src[i] == '\n':
			row, col, i = row+1, 0, i+1
		default:
			_, w := utf8.DecodeRuneInString(src[i:])
			col, i = col+1, i+w
		}
	}
	return row, col
}

// Source of levels nested if statements, each indented one column more than the one before, and a pass inside the last
func nestedIfs(levels int) string {
	var b strings.Builder
	for d := range levels {
		b.WriteString(strings.Repeat(" ", d) + "if x:\n")
	}
	b.WriteString(strings.Repeat(" ", levels) + "pass\n")
	return b.String()
}

func TestTokensCarryByteOffsetsBesideCPythonsRowsAndColumns(t *testing.T) {
	for _, c := range []struct {
		src  string
		want []Token
	}{
		{"x = 1\n", []Token{
			{Name, "x", 0, 1, 1, 0, 1, 1}, {Op, "=", 2, 3, 1, 2, 1, 3}, {Number, "1", 4, 5, 1, 4, 1, 5},
			{Newline, "\n", 5, 6, 1, 5, 1, 6}, {EndMarker, "", 6, 6, 2, 0, 2, 0},
		}},
		{"x", []Token{
			{Name, "x", 0, 1, 1, 0, 1, 1}, {Newline, "", 1, 1, 1, 1, 1, 2}, {EndMarker, "", 1, 1, 2, 0, 2, 0},
		}},
		{"", []Token{{EndMarker, "", 0, 0, 1, 0, 1, 0}}},
		{"é = 'ü'\n", []Token{
			{Name, "é", 0, 2, 1, 0, 1, 1}, {Op, "=", 3, 4, 1, 2, 1, 3}, {String, "'ü'", 5, 9, 1, 4, 1, 7},
			{Newline, "\n", 9, 10, 1, 7, 1, 8}, {EndMarker, "", 10, 10, 2, 0, 2, 0},
		}},
		{"s = '''a\nbé'''\n", []Token{
			{Name, "s", 0, 1, 1, 0, 1, 1}, {Op, "=", 2, 3, 1, 2, 1, 3}, {String, "'''a\nbé'''", 4, 15, 1, 4, 2, 5},
			{Newline, "\n", 15, 16, 2, 5, 2, 6}, {EndMarker, "", 16, 16, 3, 0, 3, 0},
		}},
		{"a = 1\r\nb = 2\rc = 3\n", []Token{
			{Name, "a", 0, 1, 1, 0, 1, 1}, {Op, "=", 2, 3, 1, 2, 1, 3}, {Number, "1", 4, 5, 1, 4, 1, 5},
			{Newline, "\r\n", 5, 7, 1, 5, 1, 7},
			{Name, "b", 7, 8, 2, 0, 2, 1}, {Op, "=", 9, 10, 2, 2, 2, 3}, {Number, "2", 11, 12, 2, 4, 2, 5},
			{Newline, "\r", 12, 13, 2, 5, 2, 6},
			{Name, "c", 13, 14, 3, 0, 3, 1}, {Op, "=", 15, 16, 3, 2, 3, 3}, {Number, "3", 17, 18, 3, 4, 3, 5},
			{Newline, "\n", 18, 19, 3, 5, 3, 6}, {EndMarker, "", 19, 19, 4, 0, 4, 0},
		}},
		{"if a:\n if b:\n  c", []Token{
			{Name, "if", 0, 2, 1, 0, 1, 2}, {Name, "a", 3, 4, 1, 3, 1, 4}, {Op, ":", 4, 5, 1, 4, 1, 5},
			{Newline, "\n", 5, 6, 1, 5, 1, 6},
			{Indent, " ", 6, 7, 2, 0, 2, 1}, {Name, "if", 7, 9, 2, 1, 2, 3}, {Name, "b", 10, 11, 2, 4, 2, 5},
			{Op, ":", 11, 12, 2, 5, 2, 6}, {Newline, "\n", 12, 13, 2, 6, 2, 7},
			{Indent, "  ", 13, 15, 3, 0, 3, 2}, {Name, "c", 15, 16, 3, 2, 3, 3}, {Newline, "", 16, 16, 3, 3, 3, 4},
			{Dedent, "", 16, 16, 4, 0, 4, 0}, {Dedent, "", 16, 16, 4, 0, 4, 0}, {EndMarker, "", 16, 16, 4, 0, 4, 0},
		}},
	} {
		got, err := Tokenize(c.src)
		if err != nil {
			t.Errorf("%q failed: %v", c.src, err)
			continue
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%q gave\n%v\nwant\n%v", c.src, got, c.want)
		}
	}
}

func TestEveryTokenSpansItsTextAndOnlyWhitespaceSitsBetweenThem(t *testing.T) {
	src := "import os\r\n" +
		"def f(a, *b, **c) -> int:\n" +
		"    '''doc\n    string'''\n" +
		"    x = [1, 2,\n" +
		"         3]  # trailing\n" +
		"    y = t\"{x!r:>{w}} and {{z}}\" + rb'\\x00' \\\n" +
		"        + 0x_ff * 1.5e-3j\r" +
		"    return f'''{\n" +
		"        x # comment\n" +
		"    }'''\n" +
		"\n" +
		"class C: pass"
	toks, err := Tokenize(src)
	if err != nil {
		t.Fatalf("failed: %v", err)
	}
	gap := regexp.MustCompile(`^(?:[ \t\f]|\\(?:\r\n|\r|\n))*$`)
	rows, _ := position(src, len(src))
	end := 0
	for _, tok := range toks {
		if tok.Text != src[tok.Start:tok.End] {
			t.Errorf("%s %q spans %q", tok.Kind, tok.Text, src[tok.Start:tok.End])
		}
		if tok.Start < end || !gap.MatchString(src[end:tok.Start]) {
			t.Errorf("%s %q at %d follows the last token's end %d with %q between", tok.Kind, tok.Text, tok.Start, end, src[end:max(end, tok.Start)])
		}
		end = max(end, tok.End)
		row, col := position(src, tok.Start)
		if tok.Start == len(src) && (tok.Kind == Dedent || tok.Kind == EndMarker) {
			row, col = rows+1, 0
		}
		endRow, endCol := position(src, tok.End)
		switch tok.Kind {
		case Newline, NL:
			endRow, endCol = row, col+max(1, utf8.RuneCountInString(tok.Text))
		case Dedent, EndMarker:
			endRow, endCol = row, col
		}
		if tok.Row != row || tok.Col != col || tok.EndRow != endRow || tok.EndCol != endCol {
			t.Errorf("%s %q at (%d,%d)-(%d,%d), want (%d,%d)-(%d,%d)", tok.Kind, tok.Text, tok.Row, tok.Col, tok.EndRow, tok.EndCol, row, col,
				endRow, endCol)
		}
	}
	if end != len(src) || toks[len(toks)-1].Kind != EndMarker {
		t.Errorf("the tokens end at %d with %s, want %d and ENDMARKER", end, toks[len(toks)-1].Kind, len(src))
	}
}

func TestLinesIndentAndDedentAsCPythonReadsThem(t *testing.T) {
	for _, c := range []struct{ name, src, want string }{
		{"a block opens and closes, a comment line leaving it be", "if x:\n    y\n  # c\nz\n",
			`NAME "if", NAME "x", OP ":", NEWLINE "\n", INDENT "    ", NAME "y", NEWLINE "\n", COMMENT "# c", NL "\n", DEDENT "", NAME "z", NEWLINE "\n", ENDMARKER ""`},
		{"the end of the source closes every block", "if a:\n if b:\n  c",
			`NAME "if", NAME "a", OP ":", NEWLINE "\n", INDENT " ", NAME "if", NAME "b", OP ":", NEWLINE "\n", INDENT "  ", NAME "c", NEWLINE "", DEDENT "", DEDENT "", ENDMARKER ""`},
		{"tabs indent alike", "if a:\n\tb\n\tc\n",
			`NAME "if", NAME "a", OP ":", NEWLINE "\n", INDENT "\t", NAME "b", NEWLINE "\n", NAME "c", NEWLINE "\n", DEDENT "", ENDMARKER ""`},
		{"spaces after a tab indent further", "if a:\n\tif b:\n\t    c\n",
			`NAME "if", NAME "a", OP ":", NEWLINE "\n", INDENT "\t", NAME "if", NAME "b", OP ":", NEWLINE "\n", INDENT "\t    ", NAME "c", NEWLINE "\n", DEDENT "", DEDENT "", ENDMARKER ""`},
		{"a form feed resets the column", "if a:\n  b\n\f  c\n",
			`NAME "if", NAME "a", OP ":", NEWLINE "\n", INDENT "  ", NAME "b", NEWLINE "\n", NAME "c", NEWLINE "\n", DEDENT "", ENDMARKER ""`},
		{"a form feed takes back the indentation before it", "  \fx = 1\n",
			`NAME "x", OP "=", NUMBER "1", NEWLINE "\n", ENDMARKER ""`},
		{"a form feed inside a line is whitespace", "a\f=\f1\n", `NAME "a", OP "=", NUMBER "1", NEWLINE "\n", ENDMARKER ""`},
		{"a backslash joins two lines into one", "x = 1 + \\\n    2\n",
			`NAME "x", OP "=", NUMBER "1", OP "+", NUMBER "2", NEWLINE "\n", ENDMARKER ""`},
		{"a line break inside brackets is NL and indents nothing", "f(a,\n  b)\n",
			`NAME "f", OP "(", NAME "a", OP ",", NL "\n", NAME "b", OP ")", NEWLINE "\n", ENDMARKER ""`},
		{"blank and comment lines end in NL", "\n# c\n  \nx\n",
			`NL "\n", COMMENT "# c", NL "\n", NL "\n", NAME "x", NEWLINE "\n", ENDMARKER ""`},
		{"a comment after code ends its line in NEWLINE", "x  # c\n", `NAME "x", COMMENT "# c", NEWLINE "\n", ENDMARKER ""`},
		{"a last comment line without a line break ends in an empty NL", "x\n# c",
			`NAME "x", NEWLINE "\n", COMMENT "# c", NL "", ENDMARKER ""`},
		{"a lone carriage return and a CRLF end lines", "a\rb\r\n", `NAME "a", NEWLINE "\r", NAME "b", NEWLINE "\r\n", ENDMARKER ""`},
	} {
		if got := stream(t, c.src); got != c.want {
			t.Errorf("%s: %q gave\n%s\nwant\n%s", c.name, c.src, got, c.want)
		}
	}
	if _, err := Tokenize(nestedIfs(99)); err != nil {
		t.Errorf("99 indentation levels failed: %v", err)
	}
	if err := refused(t, nestedIfs(100)); err.Msg != "too many levels of indentation" {
		t.Errorf("100 indentation levels gave %q", err.Msg)
	}
}

func TestIndentationThatCPythonRefusesFails(t *testing.T) {
	for _, c := range []struct {
		src, msg string
		offset   int
	}{
		{"if a:\n    b\n  c\n", "unindent does not match any outer indentation level", 15},
		{"if a:\n\tb\n        c\n", "inconsistent use of tabs and spaces in indentation", 18},
		{"if a:\n        b\n\tc\n", "inconsistent use of tabs and spaces in indentation", 18},
		{"if a:\n\tb\n \tc\n", "inconsistent use of tabs and spaces in indentation", 12},
		{"if a:\n        if b:\n\t c\n", "inconsistent use of tabs and spaces in indentation", 23},
	} {
		if err := refused(t, c.src); err.Msg != c.msg || err.Offset != c.offset {
			t.Errorf("%q gave %q at %d, want %q at %d", c.src, err.Msg, err.Offset, c.msg, c.offset)
		}
	}
}

func TestABackslashThatEndsNoLineOrTheSourceFails(t *testing.T) {
	for _, c := range []struct {
		src, msg string
		offset   int
	}{
		{"x = 1 \\\n", "unexpected EOF while parsing", 8},
		{"x = 1 \\", "unexpected EOF while parsing", 7},
		{"if a:\n  \\", "unexpected EOF while parsing", 9},
		{"x = (1 \\\n", "'(' was never closed", 4},
		{"x = 1 \\ 2\n", "unexpected character after line continuation character", 7},
	} {
		if err := refused(t, c.src); err.Msg != c.msg || err.Offset != c.offset {
			t.Errorf("%q gave %q at %d, want %q at %d", c.src, err.Msg, err.Offset, c.msg, c.offset)
		}
	}
}

func TestBracketsMustCloseInOrderAndNestTwoHundredDeepAtMost(t *testing.T) {
	for _, c := range []struct {
		src, msg string
		offset   int
	}{
		{"f(a,\n", "'(' was never closed", 1},
		{"x = [1, (2,\n", "'(' was never closed", 8},
		{"a)\n", "unmatched ')'", 1},
		{"}\n", "unmatched '}'", 0},
		{"(a]\n", "closing parenthesis ']' does not match opening parenthesis '('", 2},
		{"(a,\nb]\n", "closing parenthesis ']' does not match opening parenthesis '(' on line 1", 5},
		{strings.Repeat("(", 201), "too many nested parentheses", 200},
		{strings.Repeat("(", 200) + "f'{x}'", "too many nested parentheses", 202},
	} {
		if err := refused(t, c.src); err.Msg != c.msg || err.Offset != c.offset {
			t.Errorf("%.40q gave %q at %d, want %q at %d", c.src, err.Msg, err.Offset, c.msg, c.offset)
		}
	}
	for _, src := range []string{strings.Repeat("(", 200) + strings.Repeat(")", 200),
		strings.Repeat("(", 199) + "f'{x}'" + strings.Repeat(")", 199)} {
		if _, err := Tokenize(src); err != nil {
			t.Errorf("200 brackets failed: %v", err)
		}
	}
	toks, err := Tokenize("x = (\n")
	if err == nil || len(toks) != 4 || toks[3].Kind != NL || toks[3].Row != 1 || toks[3].Col != 5 {
		t.Errorf("an open bracket gave %v and %v, want the four tokens before the fault and a syntax error", toks, err)
	}
}

func TestEveryOperatorIsOneOpToken(t *testing.T) {
	src := "**= //= <<= >>= ** // << >> -> := != <> == <= >= += -= *= /= %= &= |= ^= @= ... . , ; ( ) [ ] { } ~ ! @ % ^ & | * / + - < > = : $ ? `\n"
	var want []string
	for _, op := range strings.Fields(src) {
		want = append(want, "OP "+strconv.Quote(op))
	}
	want = append(want, `NEWLINE "\n"`, `ENDMARKER ""`)
	if got := stream(t, src); got != strings.Join(want, ", ") {
		t.Errorf("gave\n%s\nwant\n%s", got, strings.Join(want, ", "))
	}
	if got, want := stream(t, "a<>b\n"), `NAME "a", OP "<>", NAME "b", NEWLINE "\n", ENDMARKER ""`; got != want {
		t.Errorf("gave %s, want %s", got, want)
	}
}

func TestEveryStringPrefixGivesItsKindOfString(t *testing.T) {
	for _, p := range []string{"", "r", "u", "R", "U", "b", "B", "br", "rb", "Br", "bR", "BR", "RB", "rB", "Rb"} {
		if got, want := stream(t, p+"'x'\n"), "STRING "+strconv.Quote(p+"'x'")+`, NEWLINE "\n", ENDMARKER ""`; got != want {
			t.Errorf("%q gave %s, want %s", p, got, want)
		}
	}
	for _, p := range []string{"f", "F", "fr", "rf", "fR", "Rf", "FR", "RF", "Fr", "rF"} {
		want := "FSTRING_START " + strconv.Quote(p+"'") + `, FSTRING_MIDDLE "x", FSTRING_END "'", NEWLINE "\n", ENDMARKER ""`
		if got := stream(t, p+"'x'\n"); got != want {
			t.Errorf("%q gave %s, want %s", p, got, want)
		}
	}
	for _, p := range []string{"t", "T", "tr", "rt", "tR", "Rt", "TR", "RT", "Tr", "rT"} {
		want := "TSTRING_START " + strconv.Quote(p+"'") + `, TSTRING_MIDDLE "x", TSTRING_END "'", NEWLINE "\n", ENDMARKER ""`
		if got := stream(t, p+"'x'\n"); got != want {
			t.Errorf("%q gave %s, want %s", p, got, want)
		}
	}
	for _, c := range []struct{ src, want string }{
		{"rr'x'\n", `NAME "rr", STRING "'x'", NEWLINE "\n", ENDMARKER ""`},
		{"bb'x'\n", `NAME "bb", STRING "'x'", NEWLINE "\n", ENDMARKER ""`},
		{"ab'x'\n", `NAME "ab", STRING "'x'", NEWLINE "\n", ENDMARKER ""`},
		{"''\n", `STRING "''", NEWLINE "\n", ENDMARKER ""`},
		{"''''''\n", `STRING "''''''", NEWLINE "\n", ENDMARKER ""`},
		{"'a\\'b'\n", `STRING "'a\\'b'", NEWLINE "\n", ENDMARKER ""`},
		{"'a\\\\'\n", `STRING "'a\\\\'", NEWLINE "\n", ENDMARKER ""`},
		{"'a\\\nb'\n", `STRING "'a\\\nb'", NEWLINE "\n", ENDMARKER ""`},
		{"'a\\\r\nb'\n", `STRING "'a\\\r\nb'", NEWLINE "\n", ENDMARKER ""`},
		{"\"\"\"a\"b\"\"c\"\"\"\n", `STRING "\"\"\"a\"b\"\"c\"\"\"", NEWLINE "\n", ENDMARKER ""`},
		{"'''a\r\nb\rc'''\n", `STRING "'''a\r\nb\rc'''", NEWLINE "\n", ENDMARKER ""`},
	} {
		if got := stream(t, c.src); got != c.want {
			t.Errorf("%q gave\n%s\nwant\n%s", c.src, got, c.want)
		}
	}
	for prefix, letters := range map[string]string{"ub": "'u' and 'b'", "bu": "'u' and 'b'", "ur": "'u' and 'r'", "ru": "'u' and 'r'",
		"uf": "'u' and 'f'", "Fu": "'u' and 'f'", "ut": "'u' and 't'", "bf": "'b' and 'f'", "fb": "'b' and 'f'", "bt": "'b' and 't'",
		"tB": "'b' and 't'", "ft": "'f' and 't'", "tf": "'f' and 't'", "rbf": "'b' and 'f'"} {
		if err, want := refused(t, "x = "+prefix+"'s'\n"), letters+" prefixes are incompatible"; err.Msg != want || err.Offset != 4 {
			t.Errorf("%q gave %q at %d, want %q at 4", prefix, err.Msg, err.Offset, want)
		}
	}
}

func TestAStringCutOffByItsLineOrTheSourceFails(t *testing.T) {
	for _, c := range []struct {
		src, msg string
		offset   int
	}{
		{"x = 'abc\n", "unterminated string literal (detected at line 1)", 4},
		{"x = 'abc", "unterminated string literal (detected at line 1)", 4},
		{"x = \"abc\rd\"\n", "unterminated string literal (detected at line 1)", 4},
		{"x = 'abc\\'\n", "unterminated string literal (detected at line 1); perhaps you escaped the end quote?", 4},
		{"s = 'a\\\nb\n", "unterminated string literal (detected at line 2)", 4},
		{"'''abc\ndef\n", "unterminated triple-quoted string literal (detected at line 2)", 0},
		{"x = '''a\r\nb", "unterminated triple-quoted string literal (detected at line 2)", 4},
		{"f'abc\n", "unterminated f-string literal (detected at line 1)", 0},
		{"f'''abc\ndef", "unterminated triple-quoted f-string literal (detected at line 2)", 0},
		{"x = t'a{b}c\n", "unterminated t-string literal (detected at line 1)", 4},
		{"f'a\\\nb", "unterminated f-string literal (detected at line 2)", 0},
	} {
		if err := refused(t, c.src); err.Msg != c.msg || err.Offset != c.offset {
			t.Errorf("%q gave %q at %d, want %q at %d", c.src, err.Msg, err.Offset, c.msg, c.offset)
		}
	}
}

func TestFAndTStringsNestFieldsAndFormatSpecsAsPEP701Reads(t *testing.T) {
	for _, c := range []struct{ name, src, want string }{
		{"fields, a conversion, a nested spec field and doubled braces", `f"a{x!r:>{w}}b{{c}}"` + "\n",
			`FSTRING_START "f\"", FSTRING_MIDDLE "a", OP "{", NAME "x", OP "!", NAME "r", OP ":", FSTRING_MIDDLE ">", OP "{", NAME "w", OP "}", OP "}", FSTRING_MIDDLE "b{{c}}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"an f-string inside a field, quoted alike", `f"{f"{x}"}"` + "\n",
			`FSTRING_START "f\"", OP "{", FSTRING_START "f\"", OP "{", NAME "x", OP "}", FSTRING_END "\"", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"a self-documenting field", `f"{x = !r}"` + "\n",
			`FSTRING_START "f\"", OP "{", NAME "x", OP "=", OP "!", NAME "r", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"a t-string with a format spec", "t'a{b:c}'\n",
			`TSTRING_START "t'", TSTRING_MIDDLE "a", OP "{", NAME "b", OP ":", TSTRING_MIDDLE "c", OP "}", TSTRING_END "'", NEWLINE "\n", ENDMARKER ""`},
		{"a field over two lines of a one-quote string", "f'{x\n+1}'\n",
			`FSTRING_START "f'", OP "{", NAME "x", NL "\n", OP "+", NUMBER "1", OP "}", FSTRING_END "'", NEWLINE "\n", ENDMARKER ""`},
		{"a spec of fields and text", `f"{x:{w}.{p}f}"` + "\n",
			`FSTRING_START "f\"", OP "{", NAME "x", OP ":", OP "{", NAME "w", OP "}", FSTRING_MIDDLE ".", OP "{", NAME "p", OP "}", FSTRING_MIDDLE "f", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"a named escape is text", `f"\N{BULLET} {x}"` + "\n",
			`FSTRING_START "f\"", FSTRING_MIDDLE "\\N{BULLET} ", OP "{", NAME "x", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"a raw string has no named escape", `rf"\N{x}"` + "\n",
			`FSTRING_START "rf\"", FSTRING_MIDDLE "\\N", OP "{", NAME "x", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"a brace after a backslash opens a field", `f"\{x}"` + "\n",
			`FSTRING_START "f\"", FSTRING_MIDDLE "\\", OP "{", NAME "x", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"text over lines of a triple-quoted string", "f'''a\n{x}\nb'''\n",
			`FSTRING_START "f'''", FSTRING_MIDDLE "a\n", OP "{", NAME "x", OP "}", FSTRING_MIDDLE "\nb", FSTRING_END "'''", NEWLINE "\n", ENDMARKER ""`},
		{"an empty string", `f""` + "\n", `FSTRING_START "f\"", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"an escaped quote", `f"a\"b"` + "\n", `FSTRING_START "f\"", FSTRING_MIDDLE "a\\\"b", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"a comment in a field of a triple-quoted string", "f'''{x # c\n}'''\n",
			`FSTRING_START "f'''", OP "{", NAME "x", COMMENT "# c", NL "\n", OP "}", FSTRING_END "'''", NEWLINE "\n", ENDMARKER ""`},
		{"doubled braces alone", "f'{{}}'\n", `FSTRING_START "f'", FSTRING_MIDDLE "{{}}", FSTRING_END "'", NEWLINE "\n", ENDMARKER ""`},
		{"a string after an f-string", "f'{x}' 'y'\n",
			`FSTRING_START "f'", OP "{", NAME "x", OP "}", FSTRING_END "'", STRING "'y'", NEWLINE "\n", ENDMARKER ""`},
		{"a colon inside brackets is no spec", `f"{d['a':b]}"` + "\n",
			`FSTRING_START "f\"", OP "{", NAME "d", OP "[", STRING "'a'", OP ":", NAME "b", OP "]", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"a walrus in parentheses", `f"{(x:=1)}"` + "\n",
			`FSTRING_START "f\"", OP "{", OP "(", NAME "x", OP ":=", NUMBER "1", OP ")", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
		{"a bare walrus is a spec", `f"{x:=10}"` + "\n",
			`FSTRING_START "f\"", OP "{", NAME "x", OP ":", FSTRING_MIDDLE "=10", OP "}", FSTRING_END "\"", NEWLINE "\n", ENDMARKER ""`},
	} {
		if got := stream(t, c.src); got != c.want {
			t.Errorf("%s: %q gave\n%s\nwant\n%s", c.name, c.src, got, c.want)
		}
	}
	for _, src := range []string{"f'{a:{b:{c}}}'\n", strings.Repeat(`f"{`, 149) + "x" + strings.Repeat(`}"`, 149) + "\n"} {
		if _, err := Tokenize(src); err != nil {
			t.Errorf("%.40q failed: %v", src, err)
		}
	}
}

func TestFAndTStringsCPythonRefusesFail(t *testing.T) {
	for _, c := range []struct {
		src, msg string
		offset   int
	}{
		{"f'}'\n", "f-string: single '}' is not allowed", 2},
		{"t'}'\n", "t-string: single '}' is not allowed", 2},
		{"f'{x:\n}'\n", "f-string: newlines are not allowed in format specifiers for single quoted f-strings", 5},
		{"f'{)}'\n", "f-string: unmatched ')'", 3},
		{"f\"{x\"\n", "f-string: expecting '}'", 4},
		{"t'{x'\n", "t-string: expecting '}'", 4},
		{"f'{x\n", "'{' was never closed", 2},
		{"f'{a:{b:{c:{d}}}}'\n", "f-string: expressions nested too deeply", 11},
		{strings.Repeat(`f"{`, 150) + "x" + strings.Repeat(`}"`, 150) + "\n", "too many nested f-strings or t-strings", 447},
		{strings.Repeat(`t"{`, 150) + "x" + strings.Repeat(`}"`, 150) + "\n", "too many nested f-strings or t-strings", 447},
	} {
		if err := refused(t, c.src); err.Msg != c.msg || err.Offset != c.offset {
			t.Errorf("%.40q gave %q at %d, want %q at %d", c.src, err.Msg, err.Offset, c.msg, c.offset)
		}
	}
}

func TestNumbersReadAsCPythonReadsThem(t *testing.T) {
	for _, n := range []string{"0", "00", "0_0", "0.", "0j", "7", "123", "1_000", "0x_1F", "0XFF", "0o17", "0O1_7", "0b1_0", "0B1", "1.",
		".5", "1.5", "1.5e-3", "1e10", "1E+5", "1e5j", "1_0.0_1e1_0", "1j", "1.5J", ".5j", "0e0", "012j", "09.5", "00.5", "0_0.5"} {
		if got, want := stream(t, n+"\n"), "NUMBER "+strconv.Quote(n)+`, NEWLINE "\n", ENDMARKER ""`; got != want {
			t.Errorf("%q gave %s, want %s", n, got, want)
		}
	}
	for _, c := range []struct{ src, want string }{
		{"1if x else 2\n", `NUMBER "1", NAME "if", NAME "x", NAME "else", NUMBER "2", NEWLINE "\n", ENDMARKER ""`},
		{"1else\n", `NUMBER "1", NAME "else", NEWLINE "\n", ENDMARKER ""`},
		{"0x1for x in y\n", `NUMBER "0x1f", NAME "or", NAME "x", NAME "in", NAME "y", NEWLINE "\n", ENDMARKER ""`},
		{"1 .real\n", `NUMBER "1", OP ".", NAME "real", NEWLINE "\n", ENDMARKER ""`},
	} {
		if got := stream(t, c.src); got != c.want {
			t.Errorf("%q gave\n%s\nwant\n%s", c.src, got, c.want)
		}
	}
	zeros := "leading zeros in decimal integer literals are not permitted; use an 0o prefix for octal integers"
	for _, c := range []struct {
		src, msg string
		offset   int
	}{
		{"0123\n", zeros, 0}, {"0_1\n", zeros, 0},
		{"1_\n", "invalid decimal literal", 1}, {"1__0\n", "invalid decimal literal", 1}, {"0_\n", "invalid decimal literal", 1},
		{"1.5_\n", "invalid decimal literal", 3}, {"1abc\n", "invalid decimal literal", 0}, {"1andx\n", "invalid decimal literal", 0},
		{"1.real\n", "invalid decimal literal", 1},
		{"1e\n", "invalid decimal literal", 0}, {"1e+\n", "invalid decimal literal", 2},
		{"0x\n", "invalid hexadecimal literal", 1}, {"0xg\n", "invalid hexadecimal literal", 1},
		{"0x1g\n", "invalid hexadecimal literal", 2}, {"0x__1\n", "invalid hexadecimal literal", 2},
		{"0o8\n", "invalid digit '8' in octal literal", 2}, {"0o78\n", "invalid digit '8' in octal literal", 3},
		{"0o\n", "invalid octal literal", 1}, {"0o7a\n", "invalid octal literal", 2},
		{"0b2\n", "invalid digit '2' in binary literal", 2}, {"0b12\n", "invalid digit '2' in binary literal", 3},
		{"0b\n", "invalid binary literal", 1}, {"0b1_\n", "invalid binary literal", 3},
		{"1jx\n", "invalid imaginary literal", 1},
	} {
		if err := refused(t, c.src); err.Msg != c.msg || err.Offset != c.offset {
			t.Errorf("%q gave %q at %d, want %q at %d", c.src, err.Msg, err.Offset, c.msg, c.offset)
		}
	}
}

func TestNamesAreXIDIdentifiers(t *testing.T) {
	for _, name := range []string{"café", "_x", "\u2118", "x\u00b7y", "a\u0e33", "_\u0300", "\u0394x", "\u2115", "async", "match"} {
		toks, err := Tokenize(name + " = 1\n")
		if err != nil || toks[0].Kind != Name || toks[0].Text != name {
			t.Errorf("%q gave %v and %v, want one name", name, toks, err)
		}
	}
	for _, c := range []struct {
		src, msg string
		offset   int
	}{
		{"\u0e33 = 1\n", "invalid character '\u0e33' (U+0E33)", 0},
		{"\u20ac = 1\n", "invalid character '\u20ac' (U+20AC)", 0},
		{"\u00b7x\n", "invalid character '\u00b7' (U+00B7)", 0},
		{"x\u037a\n", "invalid character '\u037a' (U+037A)", 1},
		{"x\u00a0= 1\n", "invalid non-printable character U+00A0", 1},
		{"\ufeffx = 1\n", "invalid non-printable character U+FEFF", 0},
		{"a\u2028b\n", "invalid non-printable character U+2028", 1},
		{"x = 1\x01\n", "invalid non-printable character U+0001", 5},
		{"x\v= 1\n", "invalid non-printable character U+000B", 1},
		{"\x7f\n", "invalid non-printable character U+007F", 0},
	} {
		if err := refused(t, c.src); err.Msg != c.msg || err.Offset != c.offset {
			t.Errorf("%q gave %q at %d, want %q at %d", c.src, err.Msg, err.Offset, c.msg, c.offset)
		}
	}
}

func TestNulBytesAndTextThatIsNoUTF8AreRefused(t *testing.T) {
	toks, err := Tokenize("x = 1\x00\n")
	var syntax *SyntaxError
	if !errors.As(err, &syntax) || syntax.Msg != "source code string cannot contain null bytes" || syntax.Offset != 5 || toks != nil {
		t.Errorf("a NUL gave %v and %v", toks, err)
	}
	for _, c := range []struct {
		src, msg string
		offset   int
	}{
		{"x = '\xff'\n", `Non-UTF-8 code starting with '\xff' on line 1, but no encoding declared; see https://peps.python.org/pep-0263/ for details`, 5},
		{"\xc0\x80", `Non-UTF-8 code starting with '\xc0' on line 1, but no encoding declared; see https://peps.python.org/pep-0263/ for details`, 0},
		{"x\xe2\x82", `Non-UTF-8 code starting with '\xe2' on line 1, but no encoding declared; see https://peps.python.org/pep-0263/ for details`, 1},
		{"\xe2\x28\xa1", `Non-UTF-8 code starting with '\xe2' on line 1, but no encoding declared; see https://peps.python.org/pep-0263/ for details`, 0},
		{"\xe2\x82\x28", `Non-UTF-8 code starting with '\xe2' on line 1, but no encoding declared; see https://peps.python.org/pep-0263/ for details`, 0},
		{"\xed\xa0\x80", `Non-UTF-8 code starting with '\xed' on line 1, but no encoding declared; see https://peps.python.org/pep-0263/ for details`, 0},
	} {
		if err := refused(t, c.src); err.Msg != c.msg || err.Offset != c.offset {
			t.Errorf("%q gave %q at %d, want %q at %d", c.src, err.Msg, err.Offset, c.msg, c.offset)
		}
	}
	if got := (&SyntaxError{Msg: "invalid syntax", Offset: 3}).Error(); got != "invalid syntax (at byte 3)" {
		t.Errorf("the error reads %q", got)
	}
}

func TestTokenKindsAreNamedAsTokenizeNamesThem(t *testing.T) {
	for k, want := range map[TokenKind]string{EndMarker: "ENDMARKER", Name: "NAME", Op: "OP", NL: "NL", FStringMiddle: "FSTRING_MIDDLE",
		TStringEnd: "TSTRING_END", TokenKind(99): "TokenKind(99)"} {
		if got := k.String(); got != want {
			t.Errorf("kind %d is %q, want %q", k, got, want)
		}
	}
}

func TestKindsAreCPythonsAstClasses(t *testing.T) {
	if kinds != 113 {
		t.Errorf("%d kinds, want the 113 concrete classes of CPython 3.14's ast module", kinds)
	}
	seen := map[string]bool{}
	for k := range kinds {
		name := k.String()
		if name == "" || seen[name] {
			t.Errorf("kind %d is named %q, which is empty or taken", k, name)
		}
		seen[name] = true
		fields := k.Fields()
		if len(slices.Compact(slices.Sorted(slices.Values(fields)))) != len(fields) {
			t.Errorf("%s repeats a field: %v", k, fields)
		}
	}
	for k, want := range map[Kind]string{Module: "Module", Call: "Call", NameExpr: "Name", Comprehension: "comprehension",
		Arguments: "arguments", Arg: "arg", Keyword: "keyword", Alias: "alias", WithItem: "withitem", MatchCase: "match_case",
		TemplateStr: "TemplateStr", Interpolation: "Interpolation", NotIn: "NotIn", TypeVarTuple: "TypeVarTuple", kinds: "Kind(113)"} {
		if got := k.String(); got != want {
			t.Errorf("kind %d is %q, want %q", k, got, want)
		}
	}
	for k, want := range map[Kind][]string{
		Module:        {"body", "type_ignores"},
		FunctionDef:   {"args", "body", "decorator_list", "returns", "type_params"},
		ClassDef:      {"bases", "keywords", "body", "decorator_list", "type_params"},
		AnnAssign:     {"target", "annotation", "value"},
		AugAssign:     {"target", "op", "value"},
		For:           {"target", "iter", "body", "orelse"},
		Call:          {"func", "args", "keywords"},
		Dict:          {"keys", "values"},
		DictComp:      {"key", "value", "generators"},
		Compare:       {"left", "ops", "comparators"},
		Interpolation: {"value", "format_spec"},
		NameExpr:      {"ctx"},
		Arguments:     {"posonlyargs", "args", "vararg", "kwonlyargs", "kw_defaults", "kwarg", "defaults"},
		Comprehension: {"target", "iter", "ifs"},
		WithItem:      {"context_expr", "optional_vars"},
		MatchClass:    {"cls", "patterns", "kwd_patterns"},
		TypeVar:       {"bound", "default_value"},
		Constant:      nil,
		Global:        nil,
		Alias:         nil,
		Load:          nil,
	} {
		if got := k.Fields(); !slices.Equal(got, want) {
			t.Errorf("%s has fields %v, want %v", k, got, want)
		}
	}
}

func TestWalkVisitsBreadthFirstInFieldOrderAsAstWalk(t *testing.T) {
	f := &Node{Kind: NameExpr, Ident: "f", Fields: [][]*Node{{{Kind: Load}}}}
	a := &Node{Kind: NameExpr, Ident: "a", Fields: [][]*Node{{{Kind: Load}}}}
	kw := &Node{Kind: Keyword, Ident: "k", Fields: [][]*Node{{{Kind: Constant}}}}
	call := &Node{Kind: Call, Fields: [][]*Node{{f}, {a}, {kw}}}
	tree := &Node{Kind: Module, Fields: [][]*Node{{{Kind: Expr, Fields: [][]*Node{{call}}}}, nil}}
	var order []string
	Walk(tree, func(n *Node) bool {
		order = append(order, n.Kind.String())
		return true
	})
	if got, want := strings.Join(order, " "), "Module Expr Call Name Name keyword Load Load Constant"; got != want {
		t.Errorf("the walk went %s, want %s", got, want)
	}
	visits := 0
	Walk(tree, func(*Node) bool {
		visits++
		return visits < 3
	})
	if visits != 3 {
		t.Errorf("the walk went on for %d nodes after yield said stop at the third", visits)
	}
	dict := &Node{Kind: Dict, Fields: [][]*Node{{nil, {Kind: Constant, IsStr: true, Str: "k"}}, {{Kind: NameExpr}, {Kind: Constant}}}}
	Walk(dict, func(n *Node) bool {
		if n == nil {
			t.Error("the walk gave the nil key of a ** item")
		}
		return true
	})
	Walk(nil, func(*Node) bool {
		t.Error("an absent root was walked")
		return true
	})
	if call.Child("func") != f || call.Child("keywords") != kw || !slices.Equal(call.Field("args"), []*Node{a}) {
		t.Errorf("a call's fields read %v, %v and %v", call.Child("func"), call.Child("keywords"), call.Field("args"))
	}
	if call.Field("body") != nil || call.Child("body") != nil || (&Node{Kind: Call}).Field("args") != nil || dict.Child("keys") != nil {
		t.Error("a field the node lacks, or one of two nodes, read as present")
	}
}
