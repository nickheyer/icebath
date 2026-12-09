package skills

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/pyast"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One place in a skill's Python that loads code or reaches attributes by a name computed at run time, for a person to look at
type deepFinding struct {
	File        string
	Line        int
	PatternID   string
	Description string
}

// Folders of Python the deep scan leaves out
var deepSkipped = map[string]bool{"__pycache__": true, ".venv": true, "venv": true, "node_modules": true}

// Python keywords, which are never the name a call or a subscript follows
var pyKeywords = map[string]bool{
	"False": true, "None": true, "True": true, "and": true, "as": true, "assert": true, "async": true, "await": true, "break": true, "class": true,
	"continue": true, "def": true, "del": true, "elif": true, "else": true, "except": true, "finally": true, "for": true, "from": true,
	"global": true, "if": true, "import": true, "in": true, "is": true, "lambda": true, "nonlocal": true, "not": true, "or": true, "pass": true,
	"raise": true, "return": true, "try": true, "while": true, "with": true, "yield": true,
}

// Calls of builtins that load code or reach attributes by name, whose positional argument at the index is checked
var dynamicCalls = map[string]struct {
	arg             int
	id, description string
}{
	"__import__": {0, "dynamic_import_computed", "__import__ with non-literal module name"},
	"getattr":    {1, "dynamic_getattr", "getattr with non-literal attribute name"},
}

func importlib(name string) bool {
	return name == "importlib" || strings.HasPrefix(name, "importlib.")
}

// The tokens of a file the deep scan reads: no comments, line joins or indentation, every token of an f-string's or t-string's
// fields among them, with the bracket or string each one opens and closes matched
type deepCode struct {
	tokens []pyast.Token
	// Whether each token sits in the pattern of a case clause, where a name before parentheses is a class pattern, not a call
	pattern []bool
	// Index of the token closing each bracket or string the index opens, and opening each one the index closes
	match map[int]int
}

func newDeepCode(tokens []pyast.Token) deepCode {
	patterns := casePatterns(tokens)
	c := deepCode{match: map[int]int{}}
	for i, t := range tokens {
		switch t.Kind {
		case pyast.Comment, pyast.NL, pyast.Indent, pyast.Dedent:
			continue
		}
		c.tokens = append(c.tokens, t)
		c.pattern = append(c.pattern, patterns[i])
	}
	var brackets, quotes []int
	pair := func(stack *[]int, i int) {
		if n := len(*stack); n > 0 {
			open := (*stack)[n-1]
			*stack = (*stack)[:n-1]
			c.match[open], c.match[i] = i, open
		}
	}
	for i, t := range c.tokens {
		switch {
		case c.op(i, "("), c.op(i, "["), c.op(i, "{"):
			brackets = append(brackets, i)
		case c.op(i, ")"), c.op(i, "]"), c.op(i, "}"):
			pair(&brackets, i)
		case t.Kind == pyast.FStringStart, t.Kind == pyast.TStringStart:
			quotes = append(quotes, i)
		case t.Kind == pyast.FStringEnd, t.Kind == pyast.TStringEnd:
			pair(&quotes, i)
		}
	}
	return c
}

// Which tokens sit in the pattern of a case clause: after case, up to its guard or its colon, on a logical line that opens a
// statement of the body of a match statement. A match statement is a logical line starting with match and ending with a colon
func casePatterns(tokens []pyast.Token) []bool {
	in := make([]bool, len(tokens))
	// Open blocks, true for the body of a match statement
	var blocks []bool
	header, start := false, true
	for i, t := range tokens {
		switch t.Kind {
		case pyast.Indent:
			blocks = append(blocks, header)
			header = false
			continue
		case pyast.Dedent:
			if len(blocks) > 0 {
				blocks = blocks[:len(blocks)-1]
			}
			continue
		case pyast.NL, pyast.Comment, pyast.EndMarker:
			continue
		case pyast.Newline:
			start = true
			continue
		}
		if !start {
			continue
		}
		start = false
		end := i
		for end < len(tokens) && tokens[end].Kind != pyast.Newline && tokens[end].Kind != pyast.EndMarker {
			end++
		}
		last := end - 1
		for last > i && (tokens[last].Kind == pyast.NL || tokens[last].Kind == pyast.Comment) {
			last--
		}
		header = t.Kind == pyast.Name && t.Text == "match" && last > i && tokens[last].Kind == pyast.Op && tokens[last].Text == ":"
		if t.Kind != pyast.Name || t.Text != "case" || len(blocks) == 0 || !blocks[len(blocks)-1] {
			continue
		}
		depth := 0
	pattern:
		for k := i + 1; k < end; k++ {
			switch tk := tokens[k]; {
			case depth == 0 && (tk.Kind == pyast.Op && tk.Text == ":" || tk.Kind == pyast.Name && tk.Text == "if"):
				break pattern
			case tk.Kind == pyast.Op && (tk.Text == "(" || tk.Text == "[" || tk.Text == "{"):
				depth++
			case tk.Kind == pyast.Op && (tk.Text == ")" || tk.Text == "]" || tk.Text == "}"):
				depth--
			}
			in[k] = true
		}
	}
	return in
}

func (c deepCode) op(i int, text string) bool {
	return i >= 0 && i < len(c.tokens) && c.tokens[i].Kind == pyast.Op && c.tokens[i].Text == text
}

func (c deepCode) name(i int, text string) bool {
	return i >= 0 && i < len(c.tokens) && c.tokens[i].Kind == pyast.Name && c.tokens[i].Text == text
}

// Whether the token at the index ends a primary expression, so a ( or [ after it calls or subscripts what it ends
func (c deepCode) primaryEnd(i int) bool {
	if i < 0 || i >= len(c.tokens) {
		return false
	}
	switch t := c.tokens[i]; t.Kind {
	case pyast.Name:
		return !pyKeywords[t.Text] || t.Text == "None" || t.Text == "True" || t.Text == "False"
	case pyast.String, pyast.Number, pyast.FStringEnd, pyast.TStringEnd:
		return true
	case pyast.Op:
		return t.Text == ")" || t.Text == "]" || t.Text == "}" || t.Text == "..."
	}
	return false
}

// Whether the token at the index is the name a def or a class statement defines, whose parentheses hold parameters or bases
func (c deepCode) defined(i int) bool {
	return i >= 0 && c.tokens[i].Kind == pyast.Name && (c.name(i-1, "def") || c.name(i-1, "class"))
}

// Whether the bracket at the index calls or subscripts the expression before it
func (c deepCode) trailer(i int) bool {
	return c.primaryEnd(i-1) && !c.defined(i-1) && !c.pattern[i]
}

// Whether the token at the index ends a string literal, which a string right after it joins
func (c deepCode) stringEnd(i int) bool {
	if i < 0 {
		return false
	}
	switch c.tokens[i].Kind {
	case pyast.String, pyast.FStringEnd, pyast.TStringEnd:
		return true
	}
	return false
}

// Index of the first token of the primary expression whose last token is at the index, walking back over its attributes, calls,
// subscripts and joined strings: where Python's syntax tree starts the expression
func (c deepCode) primaryStart(j int) int {
	for {
		t := c.tokens[j]
		switch {
		case c.op(j, ")"), c.op(j, "]"), c.op(j, "}"):
			open, ok := c.match[j]
			if !ok {
				return j
			}
			if !c.op(open, "{") && c.trailer(open) {
				j = open - 1
				continue
			}
			return open
		case t.Kind == pyast.FStringEnd, t.Kind == pyast.TStringEnd, t.Kind == pyast.String:
			if open, ok := c.match[j]; ok && t.Kind != pyast.String {
				j = open
			}
			if c.stringEnd(j - 1) {
				j--
				continue
			}
			return j
		case t.Kind == pyast.Name && j >= 2 && c.op(j-1, "."):
			j -= 2
			continue
		}
		return j
	}
}

// Whether the tokens from one index up to another make one primary expression: names, attributes, calls, subscripts, literals and
// groups, with no operator or keyword between them
func (c deepCode) single(from, to int) bool {
	if from >= to {
		return false
	}
	for i := from; i < to; i++ {
		t := c.tokens[i]
		switch {
		case t.Kind == pyast.Name:
			if pyKeywords[t.Text] && t.Text != "None" && t.Text != "True" && t.Text != "False" {
				return false
			}
		case t.Kind == pyast.String, t.Kind == pyast.Number, c.op(i, "."), c.op(i, "..."):
		case t.Kind == pyast.FStringStart, t.Kind == pyast.TStringStart, c.op(i, "("), c.op(i, "["), c.op(i, "{"):
			end, ok := c.match[i]
			if !ok || end <= i || end >= to {
				return false
			}
			i = end
		default:
			return false
		}
	}
	return true
}

// What the call or subscript whose bracket opens at the index applies to, as Python's syntax tree holds it: an attribute's name,
// or a bare name, both empty for any other expression. Parentheses around it are only grouping
func (c deepCode) target(k int) (attr, name string) {
	j := k - 1
	for {
		switch t := c.tokens[j]; {
		case t.Kind == pyast.Name && !pyKeywords[t.Text]:
			if c.op(j-1, ".") {
				return t.Text, ""
			}
			return "", t.Text
		case c.op(j, ")"):
			open, ok := c.match[j]
			if !ok || c.trailer(open) || !c.single(open+1, j) {
				return "", ""
			}
			j--
			continue
		}
		return "", ""
	}
}

// Whether the tokens of an argument or a subscript make one constant: strings, a number, None, True, False or ..., in parentheses
// or not
func (c deepCode) constant(from, to int) bool {
	for to-from >= 2 && c.op(from, "(") && c.op(to-1, ")") && c.match[from] == to-1 {
		from, to = from+1, to-1
	}
	if from >= to {
		return false
	}
	joined := true
	for i := from; i < to; i++ {
		if c.tokens[i].Kind != pyast.String {
			joined = false
			break
		}
	}
	if joined {
		return true
	}
	if to-from != 1 {
		return false
	}
	t := c.tokens[from]
	return t.Kind == pyast.Number || t.Kind == pyast.Name && (t.Text == "None" || t.Text == "True" || t.Text == "False") || c.op(from, "...")
}

// Positional arguments of the call whose parentheses are at open and close, each as the indexes it spans
func (c deepCode) positional(open, close int) [][2]int {
	var args [][2]int
	start := open + 1
	flush := func(end int) {
		keyword := end-start >= 2 && c.tokens[start].Kind == pyast.Name && c.op(start+1, "=")
		if end > start && !keyword && !c.op(start, "**") {
			args = append(args, [2]int{start, end})
		}
	}
	for i := open + 1; i < close; i++ {
		t := c.tokens[i]
		if other, ok := c.match[i]; ok && other > i && (c.op(i, "(") || c.op(i, "[") || c.op(i, "{") || t.Kind == pyast.FStringStart ||
			t.Kind == pyast.TStringStart) {
			i = other
			continue
		}
		if c.op(i, ",") {
			flush(i)
			start = i + 1
		}
	}
	flush(close)
	return args
}

// Dotted name of an import starting at the index, and the index after it
func (c deepCode) dotted(i int) (string, int) {
	var parts []string
	for i < len(c.tokens) && c.tokens[i].Kind == pyast.Name && !pyKeywords[c.tokens[i].Text] {
		parts = append(parts, c.tokens[i].Text)
		if !c.op(i+1, ".") {
			i++
			break
		}
		i += 2
	}
	return strings.Join(parts, "."), i
}

// Index of the token ending the simple statement the index sits in: the end of its logical line or a semicolon outside brackets
func (c deepCode) statementEnd(i int) int {
	for i < len(c.tokens) && c.tokens[i].Kind != pyast.Newline && c.tokens[i].Kind != pyast.EndMarker && !c.op(i, ";") {
		if end, ok := c.match[i]; ok && end > i {
			i = end
		}
		i++
	}
	return i
}

// Findings of the tokens of one file, as Python's syntax tree gives them: importlib imported, import_module called, __import__ or
// getattr called with a computed name, and __dict__ subscripted with a computed key, each at the line its statement or expression
// starts
func deepTokens(tokens []pyast.Token, rel string) []deepFinding {
	c := newDeepCode(tokens)
	var out []deepFinding
	add := func(i int, id, description string) {
		out = append(out, deepFinding{rel, c.tokens[i].Row, id, description})
	}
	for i := 0; i < len(c.tokens); i++ {
		switch {
		case c.name(i, "from"):
			j := i + 1
			for c.op(j, ".") || c.op(j, "...") {
				j++
			}
			module, next := c.dotted(j)
			if !c.name(next, "import") {
				continue
			}
			if importlib(module) {
				add(i, "importlib_import", "from "+module+" import ..., which enables dynamic module loading")
			}
			i = c.statementEnd(next)
		case c.name(i, "import"):
			end := c.statementEnd(i)
			for j := i + 1; j < end; {
				name, next := c.dotted(j)
				if name != "" && importlib(name) {
					add(i, "importlib_import", "import "+name+", which enables dynamic module loading")
				}
				if c.name(next, "as") {
					next += 2
				}
				if c.op(next, ",") {
					next++
				}
				j = max(next, j+1)
			}
			i = end
		case c.op(i, "(") && c.trailer(i):
			close, ok := c.match[i]
			if !ok {
				continue
			}
			attr, name := c.target(i)
			if attr == "import_module" {
				add(c.primaryStart(i-1), "dynamic_import", "importlib.import_module(), which loads arbitrary modules at runtime")
			} else if call, known := dynamicCalls[name]; known {
				if args := c.positional(i, close); len(args) > call.arg && !c.constant(args[call.arg][0], args[call.arg][1]) {
					add(c.primaryStart(i-1), call.id, call.description)
				}
			}
		case c.op(i, "[") && c.trailer(i):
			close, ok := c.match[i]
			if !ok {
				continue
			}
			if attr, _ := c.target(i); attr == "__dict__" && !c.constant(i+1, close) {
				add(c.primaryStart(i-1), "dict_access", "__dict__[<computed>], a dynamic attribute access")
			}
		}
	}
	return out
}

// Findings of one Python file, read as UTF-8 with what is not replaced and with its line ends made LF, as Python reads text.
// None for a file Python cannot parse
func deepFile(path, rel string) []deepFinding {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text, _ := decodeUTF8(bytes.TrimPrefix(data, utf8BOM))
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	tokens, err := pyast.Tokenize(text)
	if err != nil {
		return nil
	}
	if _, err := pyast.Parse(text); err != nil {
		return nil
	}
	return deepTokens(tokens, rel)
}

// Findings of a Python file, or of every Python file in a folder outside the folders left out
func deepScan(path string) []deepFinding {
	if !fsx.IsDir(path) {
		if strings.ToLower(filepath.Ext(path)) == ".py" && fsx.Exists(path) {
			return deepFile(path, filepath.Base(path))
		}
		return nil
	}
	var files []string
	for _, rel := range walkFiles(path) {
		parts := strings.Split(rel, "/")
		if strings.HasSuffix(rel, ".py") && !slices.ContainsFunc(parts[:len(parts)-1], func(p string) bool { return deepSkipped[p] }) {
			files = append(files, rel)
		}
	}
	slices.SortFunc(files, func(a, b string) int { return slices.Compare(strings.Split(a, "/"), strings.Split(b, "/")) })
	var out []deepFinding
	for _, rel := range files {
		out = append(out, deepFile(filepath.Join(path, filepath.FromSlash(rel)), rel)...)
	}
	return out
}

// The deep scan as the user reads it, grouped by file
func deepReport(findings []deepFinding, name string) string {
	header := "Deep scan of the Python code"
	if name != "" {
		header += " of " + name
	}
	if len(findings) == 0 {
		return header + "\n  It found no code that loads modules or reads names in hidden ways."
	}
	sorted := slices.Clone(findings)
	slices.SortFunc(sorted, func(a, b deepFinding) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), cmp.Compare(a.PatternID, b.PatternID), cmp.Compare(a.Description, b.Description))
	})
	lines := []string{header, "  It found " + strs.Count(len(findings), "thing") + ":"}
	current := "\x00"
	for _, f := range sorted {
		if f.File != current {
			current = f.File
			lines = append(lines, "  "+f.File)
		}
		lines = append(lines, fmt.Sprintf("    Line %s, %s: %s", strs.Number(float64(f.Line)), f.PatternID, f.Description))
	}
	return strings.Join(append(lines, "", "  These are hints for you to check, not verdicts on safety."), "\n")
}
