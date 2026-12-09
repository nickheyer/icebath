package pyast

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestUnicodeData(t *testing.T) {
	u := tables()
	if u.version != "16.0.0" {
		t.Fatalf("unicode version = %q, want 16.0.0", u.version)
	}
	if len(u.start) == 0 || len(u.cont) == 0 || len(u.printable) == 0 || len(u.derived) == 0 || len(u.names) == 0 {
		t.Fatalf("empty unicode tables: start=%d cont=%d printable=%d derived=%d names=%d",
			len(u.start), len(u.cont), len(u.printable), len(u.derived), len(u.names))
	}
	for _, tc := range []struct {
		name string
		want rune
		ok   bool
	}{
		{"LINE FEED", '\n', true},
		{"latin small letter a", 'a', true},
		{"BOM", '\ufeff', true},
		{"HANGUL SYLLABLE GA", '\uac00', true},
		{"CJK UNIFIED IDEOGRAPH-4E00", '\u4e00', true},
		{"NOT A UNICODE NAME", 0, false},
	} {
		got, ok := lookupName(tc.name)
		if ok != tc.ok || got != tc.want {
			t.Errorf("lookupName(%q) = (%U, %v), want (%U, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
	if !xidStart('_') || !xidStart('\u03b1') || xidStart('1') {
		t.Errorf("unexpected xidStart results")
	}
	if !xidContinue('1') || xidContinue('-') {
		t.Errorf("unexpected xidContinue results")
	}
	if !printable(' ') || printable('\n') {
		t.Errorf("unexpected printable results")
	}
}

type corpusField struct {
	name string
	code string
}

type corpusClass struct {
	name       string
	positioned bool
	fields     []corpusField
}

type corpusHeader struct {
	Python  string  `json:"python"`
	Unicode string  `json:"unicode"`
	Classes [][]any `json:"classes"`
}

type corpusCase struct {
	Origin string `json:"o"`
	Source string `json:"s"`
	Hex    string `json:"x"`
	Tree   []any  `json:"t"`
	Error  []any  `json:"e"`
}

func TestCPython314(t *testing.T) {
	compressed, err := os.ReadFile("testdata/cpython314.jsonl.zst")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	raw, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected header + cases, got %d lines", len(lines))
	}

	var hdr corpusHeader
	if err := json.Unmarshal([]byte(lines[0]), &hdr); err != nil {
		t.Fatalf("header unmarshal: %v", err)
	}
	classes := make([]corpusClass, len(hdr.Classes))
	for i, entry := range hdr.Classes {
		name, _ := entry[0].(string)
		positioned, _ := entry[1].(bool)
		rawFields, _ := entry[2].([]any)
		fields := make([]corpusField, len(rawFields))
		for j, rf := range rawFields {
			pair := rf.([]any)
			fields[j] = corpusField{name: pair[0].(string), code: pair[1].(string)}
		}
		classes[i] = corpusClass{name: name, positioned: positioned, fields: fields}
	}

	for idx, line := range lines[1:] {
		if line == "" {
			continue
		}
		var c corpusCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("line %d unmarshal: %v", idx+2, err)
		}
		src := c.Source
		if c.Hex != "" {
			b, err := hex.DecodeString(c.Hex)
			if err != nil {
				t.Fatalf("line %d (%s): bad hex: %v", idx+2, c.Origin, err)
			}
			src = string(b)
		}

		mod, parseErr := Parse(src)
		if len(c.Error) > 0 {
			checkCorpusError(t, idx+2, c.Origin, c.Error, mod, parseErr)
			continue
		}
		if parseErr != nil || mod == nil {
			t.Errorf("line %d (%s): Parse failed: mod=%v err=%v", idx+2, c.Origin, mod, parseErr)
			continue
		}
		if err := compareCorpusTree(src, mod, classes, c.Tree); err != nil {
			t.Errorf("line %d (%s): %v", idx+2, c.Origin, err)
		}
	}
}

func checkCorpusError(t *testing.T, lineNum int, origin string, want []any, mod *Node, err error) {
	t.Helper()
	if mod != nil || err == nil {
		t.Errorf("line %d (%s): Parse returned (%v, %v), want error %v", lineNum, origin, mod, err, want)
		return
	}
	cls, _ := want[0].(string)
	switch cls {
	case "MemoryError":
		if !errors.Is(err, ErrTooComplex) {
			t.Errorf("line %d (%s): got %T (%v), want ErrTooComplex", lineNum, origin, err, err)
		}
	case "ValueError":
		var ve *ValueError
		wantMsg, _ := want[1].(string)
		if !errors.As(err, &ve) || ve.Msg != wantMsg {
			t.Errorf("line %d (%s): got %T (%v), want ValueError %q", lineNum, origin, err, err, wantMsg)
		}
	case "SyntaxError", "IndentationError", "TabError":
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("line %d (%s): got %T (%v), want *SyntaxError(%s)", lineNum, origin, err, err, cls)
			return
		}
		wantMsg, _ := want[1].(string)
		wantLine := optInt(want[2])
		wantCol := optInt(want[3])
		wantEndLine := optInt(want[4])
		wantEndCol := optInt(want[5])
		if se.Class != cls || se.Msg != wantMsg || se.Line != wantLine || se.Col != wantCol || se.EndLine != wantEndLine || se.EndCol != wantEndCol {
			t.Errorf("line %d (%s): got %s %q (%d,%d,%d,%d), want %s %q (%d,%d,%d,%d)",
				lineNum, origin, se.Class, se.Msg, se.Line, se.Col, se.EndLine, se.EndCol,
				cls, wantMsg, wantLine, wantCol, wantEndLine, wantEndCol)
		}
	default:
		t.Errorf("line %d (%s): unknown corpus exception class %q", lineNum, origin, cls)
	}
}

func optInt(v any) int {
	if v == nil {
		return 0
	}
	f, _ := v.(float64)
	return int(f)
}

func corpusLineStarts(src string) []int {
	starts := []int{0}
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '\r':
			if i+1 < len(src) && src[i+1] == '\n' {
				i++
			}
			starts = append(starts, i+1)
		case '\n':
			starts = append(starts, i+1)
		}
	}
	return starts
}

func posAt(starts []int, off int) (line, col int) {
	line = sort.SearchInts(starts, off+1)
	if line < 1 {
		return 1, off
	}
	return line, off - starts[line-1]
}

type checkKind uint8

const (
	checkNode checkKind = iota
	checkNodeList
	checkIdentList
	checkScalar
)

type treeCheckFrame struct {
	kind  checkKind
	node  *Node
	opt   bool
	field corpusField
	path  string
}

func compareCorpusTree(src string, root *Node, classes []corpusClass, flat []any) error {
	starts := corpusLineStarts(src)
	pos := 0
	stack := []treeCheckFrame{{kind: checkNode, node: root, path: "Module"}}

	for len(stack) > 0 {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if pos >= len(flat) {
			return fmt.Errorf("%s: truncated flat tree at %d", f.path, pos)
		}
		switch f.kind {
		case checkNodeList:
			wantLen := optInt(flat[pos])
			pos++
			gotList := f.node.Field(f.field.name)
			if len(gotList) != wantLen {
				return fmt.Errorf("%s.%s: len %d, want %d", f.path, f.field.name, len(gotList), wantLen)
			}
			for i := wantLen - 1; i >= 0; i-- {
				stack = append(stack, treeCheckFrame{
					kind: checkNode,
					node: gotList[i],
					opt:  true,
					path: fmt.Sprintf("%s.%s[%d]", f.path, f.field.name, i),
				})
			}
			continue

		case checkIdentList:
			wantLen := optInt(flat[pos])
			pos++
			if pos+wantLen > len(flat) {
				return fmt.Errorf("%s.%s: truncated id list", f.path, f.field.name)
			}
			wantNames := make([]string, wantLen)
			for i := range wantLen {
				wantNames[i], _ = flat[pos+i].(string)
			}
			pos += wantLen
			if !slices.Equal(f.node.Names, wantNames) {
				return fmt.Errorf("%s.%s: names %q, want %q", f.path, f.field.name, f.node.Names, wantNames)
			}
			continue

		case checkScalar:
			switch f.field.code {
			case "i", "j":
				wantIdent, _ := flat[pos].(string)
				pos++
				gotIdent := f.node.Ident
				if f.node.Kind == Alias && f.field.name == "asname" {
					gotIdent = f.node.Str
				}
				if gotIdent != wantIdent {
					return fmt.Errorf("%s.%s: ident %q, want %q", f.path, f.field.name, gotIdent, wantIdent)
				}
			case "d":
				wantInt := optInt(flat[pos])
				if (f.node.Kind == FormattedValue || f.node.Kind == Interpolation) && f.field.name == "conversion" && flat[pos] == nil {
					wantInt = -1
				}
				pos++
				if f.node.Int != wantInt {
					return fmt.Errorf("%s.%s: int %d, want %d", f.path, f.field.name, f.node.Int, wantInt)
				}
			case "s":
				wantStr, _ := flat[pos].(string)
				pos++
				if f.node.Str != wantStr {
					return fmt.Errorf("%s.%s: str %q, want %q", f.path, f.field.name, f.node.Str, wantStr)
				}
			case "k":
				wantKind, _ := flat[pos].(string)
				pos++
				gotKind := ""
				if f.node.Int == 'u' {
					gotKind = "u"
				}
				if gotKind != wantKind {
					return fmt.Errorf("%s.%s: kind %q, want %q", f.path, f.field.name, gotKind, wantKind)
				}
			case "T":
				if flat[pos] != nil {
					return fmt.Errorf("%s.%s: non-nil type_comment %v", f.path, f.field.name, flat[pos])
				}
				pos++
			case "c":
				encoded, _ := flat[pos].(string)
				pos++
				if err := checkConstant(src, f.path, f.node, encoded); err != nil {
					return err
				}
			default:
				return fmt.Errorf("%s.%s: unknown field code %q", f.path, f.field.name, f.field.code)
			}
			continue
		}

		if f.opt && flat[pos] == nil {
			pos++
			if f.node != nil {
				return fmt.Errorf("%s: got %v, want nil", f.path, f.node.Kind)
			}
			continue
		}
		if f.node == nil {
			return fmt.Errorf("%s: got nil, want class index %v", f.path, flat[pos])
		}
		idxFloat, ok := flat[pos].(float64)
		if !ok {
			return fmt.Errorf("%s: expected class index at %d, got %T (%v)", f.path, pos, flat[pos], flat[pos])
		}
		pos++
		cls := classes[int(idxFloat)]
		if f.node.Kind.String() != cls.name {
			return fmt.Errorf("%s: kind %q, want %q", f.path, f.node.Kind.String(), cls.name)
		}
		if cls.positioned {
			if pos+4 > len(flat) {
				return fmt.Errorf("%s: truncated position at %d", f.path, pos)
			}
			wl, wc := optInt(flat[pos]), optInt(flat[pos+1])
			wel, wec := optInt(flat[pos+2]), optInt(flat[pos+3])
			pos += 4
			gl, gc := posAt(starts, f.node.Start)
			gel, gec := posAt(starts, f.node.End)
			if gl != wl || gc != wc || gel != wel || gec != wec {
				return fmt.Errorf("%s: span (%d,%d,%d,%d) [bytes %d:%d], want (%d,%d,%d,%d)",
					f.path, gl, gc, gel, gec, f.node.Start, f.node.End, wl, wc, wel, wec)
			}
		}

		for i := len(cls.fields) - 1; i >= 0; i-- {
			field := cls.fields[i]
			switch field.code {
			case "n":
				stack = append(stack, treeCheckFrame{kind: checkNode, node: f.node.Child(field.name), path: f.path + "." + field.name})
			case "o":
				stack = append(stack, treeCheckFrame{kind: checkNode, node: f.node.Child(field.name), opt: true, path: f.path + "." + field.name})
			case "N":
				stack = append(stack, treeCheckFrame{kind: checkNodeList, node: f.node, field: field, path: f.path})
			case "I":
				stack = append(stack, treeCheckFrame{kind: checkIdentList, node: f.node, field: field, path: f.path})
			default:
				stack = append(stack, treeCheckFrame{kind: checkScalar, node: f.node, field: field, path: f.path})
			}
		}
	}
	if pos != len(flat) {
		return fmt.Errorf("trailing elements in flat tree: pos=%d len=%d", pos, len(flat))
	}
	return nil
}

func checkConstant(src, path string, n *Node, encoded string) error {
	if encoded == "" {
		return fmt.Errorf("%s: empty encoded constant", path)
	}
	switch encoded[0] {
	case 's':
		if !n.IsStr || n.Str != encoded[1:] {
			return fmt.Errorf("%s: constant str=(%v, %d, %q), want (true, _, %q)", path, n.IsStr, n.Int, n.Str, encoded[1:])
		}
	case 'w':
		b, err := hex.DecodeString(encoded[1:])
		if err != nil {
			return fmt.Errorf("%s: bad w hex: %v", path, err)
		}
		if !n.IsStr || n.Str != string(b) {
			return fmt.Errorf("%s: constant raw str=%x, want %x", path, n.Str, b)
		}
	case 'b':
		b, err := hex.DecodeString(encoded[1:])
		if err != nil {
			return fmt.Errorf("%s: bad b hex: %v", path, err)
		}
		if n.IsStr || n.Int != 'b' || n.Str != string(b) {
			return fmt.Errorf("%s: constant bytes=(%v, %d, %x), want (false, 'b', %x)", path, n.IsStr, n.Int, n.Str, b)
		}
	case 'N':
		if n.IsStr || n.Int != 0 || src[n.Start:n.End] != "None" {
			return fmt.Errorf("%s: constant %q, want None", path, src[n.Start:n.End])
		}
	case 'T':
		if n.IsStr || n.Int != 0 || src[n.Start:n.End] != "True" {
			return fmt.Errorf("%s: constant %q, want True", path, src[n.Start:n.End])
		}
	case 'F':
		if n.IsStr || n.Int != 0 || src[n.Start:n.End] != "False" {
			return fmt.Errorf("%s: constant %q, want False", path, src[n.Start:n.End])
		}
	case '.':
		if n.IsStr || n.Int != 0 || src[n.Start:n.End] != "..." {
			return fmt.Errorf("%s: constant %q, want ...", path, src[n.Start:n.End])
		}
	case 'i', 'f', 'c':
		if n.IsStr || n.Int != 0 || n.Str != "" || n.Start >= n.End {
			return fmt.Errorf("%s: numeric constant (%v, %d, %q) [%d:%d], want (%c)", path, n.IsStr, n.Int, n.Str, n.Start, n.End, encoded[0])
		}
	default:
		return fmt.Errorf("%s: unknown constant encoding %q", path, encoded)
	}
	return nil
}
