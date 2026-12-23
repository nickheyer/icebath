package tools

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/pyast"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Replacement text for masked string literals typed into a page.
const typedMaskText = "'***'"

// typingArg returns the positional text argument index of name and true when name is a Python helper that types text into a page.
func typingArg(name string) (int, bool) {
	switch name {
	case "fill_input":
		return 1, true
	case "type_text":
		return 0, true
	}
	return 0, false
}

// keyArg returns the positional key argument index of name and true when name is a Python helper that presses a single key.
func keyArg(name string) (int, bool) {
	switch name {
	case "press_key":
		return 0, true
	case "dispatch_key":
		return 1, true
	}
	return 0, false
}

// CDP method suffixes that insert text or dispatch key events.
var typingMethods = []string{"insertText", "imeSetComposition", "dispatchKeyEvent"}

// keyField reports whether name is a key event field identifying a key, preserved only for non-character key names (e.g., Enter).
func keyField(name string) bool {
	switch name {
	case "code", "keyIdentifier", "windowsVirtualKeyCode", "nativeVirtualKeyCode":
		return true
	}
	return false
}

var (
	// Matches typing/key helpers or CDP typing method names to locate unparsed fallback masking regions.
	typingCall = lazyRegexp(`(?:fill_input|type_text|press_key|dispatch_key)[` + strs.SpaceClass + `]*\(|` +
		`insertText|imeSetComposition|dispatchKeyEvent`)
	// Matches JS .value = assignments while excluding == and === comparisons via valueAssigns.
	valueAssign = lazyRegexp(`\.value[` + strs.SpaceClass + `]*=`)
)

// Opening quotes for string literals, ordered longest/escaped first so triple and escaped quotes win.
var literalQuotes = []string{"'''", `"""`, `\'`, `\"`, "\\`", "'", `"`, "`"}

// typedMask defines a source span and its replacement mask string.
type typedMask struct {
	start, end int
	with       string
}

// shownExec returns browser_exec display arguments with typed values and profile secrets masked, leaving args unmodified.
func shownExec(cfg *config.Config, args map[string]any) map[string]any {
	code, ok := args["code"].(string)
	if !ok {
		return args
	}
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	shown := maps.Clone(args)
	shown["code"] = redact.Text(profile, maskTyped(code), redact.Mode{Force: true})
	return shown
}

// Replacement text for masked CDP parameter values.
const typedValueText = "***"

// CDP parameter names that contain executable JavaScript.
var scriptParams = []string{"expression", "functionDeclaration", "source"}

// shownCDP returns browser_cdp display arguments with typed values and profile secrets masked, leaving args unmodified.
func shownCDP(cfg *config.Config, args map[string]any) map[string]any {
	params, ok := args["params"].(map[string]any)
	if !ok {
		return args
	}
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	method, _ := args["method"].(string)
	shown := maps.Clone(args)
	shown["params"] = redact.Structured(profile, typedParams(method, params))
	return shown
}

// typedParams returns a copy of params with text typed into the page masked.
func typedParams(method string, params map[string]any) map[string]any {
	out := maps.Clone(params)
	if e, ok := commandEntries(method); ok {
		key, _ := params["key"].(string)
		named := e == keyEventEntries && utf8.RuneCountInString(key) > 1
		for name := range params {
			if typedEntry(name, e) && !(named && (name == "key" || keyField(name))) {
				out[name] = typedValueText
			}
		}
	}
	for _, name := range scriptParams {
		if script, ok := params[name].(string); ok {
			out[name] = applyMasks(script, masksOf(script, scriptMasks))
		}
	}
	if script, _ := params["functionDeclaration"].(string); scriptTyping(script) {
		if values, ok := params["arguments"].([]any); ok {
			out["arguments"] = typedArguments(values)
		}
	}
	return out
}

// commandEntries classifies a CDP method suffix into its typed parameter category.
func commandEntries(method string) (entries, bool) {
	for _, typing := range typingMethods {
		if strings.HasSuffix(method, typing) {
			if typing == "dispatchKeyEvent" {
				return keyEventEntries, true
			}
			return textEntries, true
		}
	}
	return textEntries, false
}

// typedArguments masks values passed to a CDP functionDeclaration that writes into inputs.
func typedArguments(values []any) []any {
	out := make([]any, len(values))
	for i, value := range values {
		argument, ok := value.(map[string]any)
		if !ok {
			out[i] = typedValueText
			continue
		}
		masked := maps.Clone(argument)
		for _, name := range []string{"value", "unserializableValue"} {
			if _, held := argument[name]; held {
				masked[name] = typedValueText
			}
		}
		out[i] = masked
	}
	return out
}

// scriptMasks returns raw-text masks for typing calls and .value assignments in JS code.
func scriptMasks(script string) []typedMask {
	return append(unparsed(script), valueMasks(script)...)
}

// maskTyped masks values typed into a page in browser_exec Python code, falling back to all literals if analysis fails.
func maskTyped(code string) string {
	return applyMasks(code, masksOf(code, typedMasks))
}

// masksOf runs find on code and falls back to masking all string literals if find panics or returns invalid spans.
func masksOf(code string, find func(code string) []typedMask) (masks []typedMask) {
	defer func() {
		if recover() != nil {
			masks = literalRegions(code, 0, len(code))
		}
	}()
	masks = find(code)
	for _, m := range masks {
		if m.start < 0 || m.start > m.end || m.end > len(code) {
			return literalRegions(code, 0, len(code))
		}
	}
	return masks
}

// applyMasks applies non-overlapping masks sorted by start offset (longest first on ties).
func applyMasks(code string, masks []typedMask) string {
	masks = slices.Clone(masks)
	slices.SortStableFunc(masks, func(a, b typedMask) int { return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(b.end, a.end)) })
	var out strings.Builder
	pos := 0
	for _, m := range masks {
		if m.start < pos {
			continue
		}
		out.WriteString(code[pos:m.start])
		out.WriteString(m.with)
		pos = m.end
	}
	out.WriteString(code[pos:])
	return out.String()
}

// typedMasks computes masks for values typed into a page using Python AST analysis and .value assignment scanning.
func typedMasks(code string) []typedMask {
	var masks []typedMask
	tree, err := pyast.Parse(code)
	switch {
	case errors.Is(err, pyast.ErrTooComplex):
		// CPython raises MemoryError on deeply nested source; fall back to masking all string literals.
		return literalRegions(code, 0, len(code))
	case err != nil || tree == nil:
		masks = unparsed(code)
	default:
		masks = parsedMasks(tree, code)
	}
	return append(masks, valueMasks(code)...)
}

// valueMasks returns masks for string literals assigned to .value.
func valueMasks(text string) []typedMask {
	var masks []typedMask
	for _, end := range valueAssigns(text) {
		if m, ok := literalMask(text, end); ok {
			masks = append(masks, m)
		}
	}
	return masks
}

// literalEnd parses a string literal starting at start, returning its prefix, opening quote, end offset, and success flag.
func literalEnd(code string, start int) (prefix, quote string, end int, ok bool) {
	prefix = stringPrefix(code, start)
	at := start + len(prefix)
	for _, q := range literalQuotes {
		if strings.HasPrefix(code[at:], q) {
			quote = q
			break
		}
	}
	if quote == "" {
		return "", "", 0, false
	}
	i := at + len(quote)
	for i < len(code) {
		if strings.HasPrefix(code[i:], quote) {
			return prefix, quote, i + len(quote), true
		}
		if (code[i] == '\r' || code[i] == '\n') && len(quote) != 3 {
			break
		}
		if code[i] == '\\' {
			i += 2
		} else {
			i++
		}
	}
	return prefix, "", min(i, len(code)), true
}

// stringPrefix returns a 1- or 2-character Python string prefix (f, r, b, u) at start if followed by a quote.
func stringPrefix(code string, start int) string {
	letters := 0
	for letters < 2 && start+letters < len(code) && strings.IndexByte("fFrRbBuU", code[start+letters]) >= 0 {
		letters++
	}
	for ; letters > 0; letters-- {
		if start+letters < len(code) && strings.IndexByte("\"'`\\", code[start+letters]) >= 0 {
			return code[start : start+letters]
		}
	}
	return ""
}

// opensLiteral reports whether c can begin a string literal or escaped quote.
func opensLiteral(c byte) bool {
	return c == '\'' || c == '"' || c == '`' || c == '\\'
}

// skipComment advances past a # comment up to its line break.
func skipComment(code string, i int) int {
	if n := strings.IndexAny(code[i:], "\r\n"); n >= 0 {
		return i + n
	}
	return len(code)
}

// literalMask masks a single string literal starting at start while preserving its prefix and quotes.
func literalMask(code string, start int) (typedMask, bool) {
	prefix, quote, end, ok := literalEnd(code, start)
	if !ok {
		return typedMask{}, false
	}
	return typedMask{start, end, prefix + quote + "***" + quote}, true
}

// callEnd returns the index of the closing parenthesis for the call starting at i, skipping string literals and comments.
func callEnd(code string, i int) int {
	depth := 1
	for i < len(code) {
		if opensLiteral(code[i]) {
			if _, _, end, ok := literalEnd(code, i); ok {
				i = max(end, i+1)
				continue
			}
		}
		switch code[i] {
		case '#':
			i = skipComment(code, i)
			continue
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return i
}

// literalRegions masks all string literals in code[start:end], falling back to masking the remaining span on an unclosed literal.
func literalRegions(code string, start, end int) []typedMask {
	var out []typedMask
	i, commentEnd := start, start
	for i < end {
		if code[i] == '#' && i >= commentEnd {
			commentEnd = skipComment(code, i)
		}
		if !opensLiteral(code[i]) {
			i++
			continue
		}
		prefix, quote, litEnd, ok := literalEnd(code, i)
		if !ok {
			i++
			continue
		}
		if quote == "" && i >= commentEnd {
			out = append(out, typedMask{i, max(end, litEnd), prefix + "***"})
			break
		}
		out = append(out, typedMask{i, litEnd, prefix + quote + "***" + quote})
		i = max(litEnd, i+1)
	}
	return out
}

// literalSpans returns byte ranges for all string literals in code, skipping comments.
func literalSpans(code string) [][2]int {
	var spans [][2]int
	for i := 0; i < len(code); {
		if opensLiteral(code[i]) {
			if _, _, end, ok := literalEnd(code, i); ok {
				spans = append(spans, [2]int{i, end})
				i = max(end, i+1)
				continue
			}
		}
		if code[i] == '#' {
			i = skipComment(code, i)
			continue
		}
		i++
	}
	return spans
}

// holdingSpan returns the end offset of the literal span containing at, or -1 if none contains it.
func holdingSpan(spans [][2]int, at int) int {
	i, _ := slices.BinarySearchFunc(spans, at, func(span [2]int, at int) int { return cmp.Compare(span[0], at+1) })
	if i > 0 && at < spans[i-1][1] {
		return spans[i-1][1]
	}
	return -1
}

// unparsed masks literals inside typing calls in unparseable code.
func unparsed(code string) []typedMask {
	var spans [][2]int
	scanned := false
	var masks []typedMask
	for _, m := range typingMatches(code) {
		start := m[1]
		if !strings.HasSuffix(code[m[0]:m[1]], "(") {
			if !scanned {
				spans, scanned = literalSpans(code), true
			}
			start = max(start, holdingSpan(spans, m[0]))
		}
		masks = append(masks, literalRegions(code, start, callEnd(code, start))...)
	}
	return masks
}

// typingMatches finds spans of typing helper calls and CDP typing commands, enforcing a word boundary before helper names.
func typingMatches(code string) [][2]int {
	var found [][2]int
	call := typingCall()
	for i := 0; i < len(code); {
		loc := call.FindStringIndex(code[i:])
		if loc == nil {
			break
		}
		start, end := i+loc[0], i+loc[1]
		if strings.HasSuffix(code[start:end], "(") && start > 0 {
			if r, _ := utf8.DecodeLastRuneInString(code[:start]); wordRune(r) {
				i = start + 1
				continue
			}
		}
		found = append(found, [2]int{start, end})
		i = end
	}
	return found
}

// wordRune reports whether r is a Python regex word character (letter, digit, or underscore).
func wordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// valueAssigns returns the start offset after whitespace following each .value = assignment, excluding == and ===.
func valueAssigns(text string) []int {
	var ends []int
	assign := valueAssign()
	for i := 0; i < len(text); {
		loc := assign.FindStringIndex(text[i:])
		if loc == nil {
			break
		}
		start, end := i+loc[0], i+loc[1]
		if end < len(text) && text[end] == '=' {
			i = start + 1
			continue
		}
		for end < len(text) {
			r, size := utf8.DecodeRuneInString(text[end:])
			if !strs.Space(r) {
				break
			}
			end += size
		}
		ends = append(ends, end)
		i = end
	}
	return ends
}

// scriptTyping reports whether text contains insertText or a .value = assignment.
func scriptTyping(text string) bool {
	return strings.Contains(text, "insertText") || len(valueAssigns(text)) > 0
}

// typedValues collects source masks for values typed into a page from a Python AST.
type typedValues struct {
	code         string
	bindings     map[string][]*pyast.Node
	out          []typedMask
	followed     map[string]bool     // Identifiers already traversed by strings.
	dictFollowed map[dictFollow]bool // Identifiers already traversed by dictText per entry kind.
}

// dictFollow tracks a visited dict identifier and entry classification.
type dictFollow struct {
	name   string
	e      entries
	spread bool
}

// entries classifies typed parameters in a call or dict.
type entries uint8

const (
	textEntries     entries = iota // text parameter for Input.insertText and Input.imeSetComposition
	keyEventEntries                // text, unmodifiedText, key, and key code fields for Input.dispatchKeyEvent
	keyEntries                     // key parameter for press_key and dispatch_key
)

// typedEntry reports whether name carries typed input for entry category e.
func typedEntry(name string, e entries) bool {
	switch e {
	case textEntries:
		return name == "text"
	case keyEventEntries:
		return name == "text" || name == "unmodifiedText" || name == "key" || keyField(name)
	}
	return name == "key"
}

// parsedMasks walks tree to mask typed call arguments, f/t-strings, and binary string operations.
func parsedMasks(tree *pyast.Node, code string) []typedMask {
	t := &typedValues{code: code, bindings: nameBindings(tree), followed: map[string]bool{}, dictFollowed: map[dictFollow]bool{}}
	nested := map[*pyast.Node]bool{}
	walk(tree, func(n *pyast.Node) {
		switch n.Kind {
		case pyast.Call:
			t.call(n)
		case pyast.JoinedStr, pyast.TemplateStr:
			t.fields(n)
		case pyast.BinOp:
			for _, side := range []*pyast.Node{nodeAt(n, 0), lastNode(n)} {
				if side != nil && side.Kind == pyast.BinOp {
					nested[side] = true
				}
			}
			if !nested[n] {
				t.joined(n)
			}
		}
	})
	return t.out
}

// walk traverses root and all descendants in pre-order.
func walk(root *pyast.Node, visit func(n *pyast.Node)) {
	if root == nil {
		return
	}
	pyast.Walk(root, func(n *pyast.Node) bool {
		if n != nil {
			visit(n)
		}
		return true
	})
}

// mask appends a mask covering n.
func (t *typedValues) mask(n *pyast.Node) {
	t.out = append(t.out, typedMask{n.Start, n.End, typedMaskText})
}

// typable reports whether a constant node represents a typed value (excluding None, True, False, and `...`).
func (t *typedValues) typable(n *pyast.Node) bool {
	if n.IsStr || n.Start < 0 || n.Start > n.End || n.End > len(t.code) {
		return true
	}
	switch t.code[n.Start:n.End] {
	case "None", "True", "False", "...":
		return false
	}
	return true
}

// strings masks constants, f/t-strings, and bound identifier values reachable from expr.
func (t *typedValues) strings(expr *pyast.Node) {
	work := []*pyast.Node{expr}
	for len(work) > 0 {
		next := work[len(work)-1]
		work = work[:len(work)-1]
		walk(next, func(n *pyast.Node) {
			switch {
			case n.Kind == pyast.JoinedStr || n.Kind == pyast.TemplateStr:
				t.mask(n)
			case n.Kind == pyast.Constant:
				if t.typable(n) {
					t.mask(n)
				}
			case n.Ident != "" && !t.followed[n.Ident]:
				t.followed[n.Ident] = true
				work = append(work, t.bindings[n.Ident]...)
			}
		})
	}
}

// namedKey reports whether n is a multi-character key name constant such as "Enter" or "Tab".
func namedKey(n *pyast.Node) bool {
	return n != nil && n.Kind == pyast.Constant && n.IsStr && utf8.RuneCountInString(n.Str) > 1
}

// key masks a key expression unless it is a multi-character key name constant.
func (t *typedValues) key(expr *pyast.Node) {
	if !namedKey(expr) {
		t.strings(expr)
	}
}

// entry masks a single call keyword or dict entry for category e.
func (t *typedValues) entry(name string, value *pyast.Node, e entries, named bool) {
	switch {
	case !typedEntry(name, e):
	case name == "key":
		t.key(value)
	case keyField(name):
		if !named {
			t.strings(value)
		}
	default:
		t.strings(value)
	}
}

// dictText masks typed parameter entries inside dict literals, merges, dict() calls, and bound variables.
func (t *typedValues) dictText(expr *pyast.Node, e entries, spread bool) {
	if expr == nil {
		return
	}
	switch expr.Kind {
	case pyast.Dict:
		keys, values := nodesAt(expr, 0), nodesAt(expr, 1)
		named := e == keyEventEntries && namedKeyIn(keys, values)
		for i := range min(len(keys), len(values)) {
			switch key := keys[i]; {
			case key == nil:
				t.dictText(values[i], e, true)
			case key.Kind == pyast.Constant && key.IsStr:
				t.entry(key.Str, values[i], e, named)
			}
		}
	case pyast.BinOp:
		t.dictText(nodeAt(expr, 0), e, spread)
		t.dictText(lastNode(expr), e, spread)
	case pyast.Constant:
	case pyast.Call:
		if fn := nodeAt(expr, 0); fn == nil || fn.Ident != "dict" {
			t.dictText(fn, e, spread)
			return
		}
		for _, arg := range nodesAt(expr, 1) {
			t.dictText(arg, e, spread)
		}
		keywords := nodesAt(expr, 2)
		named := e == keyEventEntries && namedKeyword(keywords)
		for _, kw := range keywords {
			if kw == nil {
				continue
			}
			if kw.Ident == "" {
				t.dictText(lastNode(kw), e, true)
			} else {
				t.entry(kw.Ident, lastNode(kw), e, named)
			}
		}
	default:
		if expr.Ident == "" {
			if spread {
				t.strings(expr)
			}
			return
		}
		follow := dictFollow{expr.Ident, e, spread}
		if t.dictFollowed[follow] {
			return
		}
		t.dictFollowed[follow] = true
		for _, bound := range t.bindings[expr.Ident] {
			t.dictText(bound, e, spread)
		}
	}
}

// namedKeyIn reports whether the last "key" entry in keys/values is a named key constant.
func namedKeyIn(keys, values []*pyast.Node) bool {
	named := false
	for i := range min(len(keys), len(values)) {
		if key := keys[i]; key != nil && key.Kind == pyast.Constant && key.IsStr && key.Str == "key" {
			named = namedKey(values[i])
		}
	}
	return named
}

// namedKeyword reports whether the last "key" keyword argument is a named key constant.
func namedKeyword(keywords []*pyast.Node) bool {
	named := false
	for _, kw := range keywords {
		if kw != nil && kw.Ident == "key" {
			named = namedKey(lastNode(kw))
		}
	}
	return named
}

// typingMethod returns the CDP typing method suffix referenced in args or keywords, or "".
func typingMethod(args, keywords []*pyast.Node) string {
	values := slices.Clone(args)
	for _, kw := range keywords {
		if kw != nil {
			values = append(values, lastNode(kw))
		}
	}
	for _, v := range values {
		if v == nil || v.Kind != pyast.Constant || !v.IsStr {
			continue
		}
		for _, method := range typingMethods {
			if strings.HasSuffix(v.Str, method) {
				return method
			}
		}
	}
	return ""
}

// call masks typed arguments in typing helpers, key helpers, CDP typing commands, and scripted .format() calls.
func (t *typedValues) call(n *pyast.Node) {
	fn, args, keywords := nodeAt(n, 0), nodesAt(n, 1), nodesAt(n, 2)
	name := ""
	if fn != nil {
		name = fn.Ident
	}
	if fn != nil && fn.Kind == pyast.Attribute && name == "format" && scripted(nodeAt(fn, 0)) {
		for _, arg := range args {
			t.strings(arg)
		}
		for _, kw := range keywords {
			if kw != nil {
				t.strings(lastNode(kw))
			}
		}
	}
	if pos, ok := typingArg(name); ok {
		for i, arg := range args {
			if i == pos || arg != nil && arg.Kind == pyast.Starred {
				t.strings(arg)
			}
		}
		t.keywords(keywords, textEntries, false)
		return
	}
	if pos, ok := keyArg(name); ok {
		for i, arg := range args {
			switch {
			case arg != nil && arg.Kind == pyast.Starred:
				t.strings(arg)
			case i == pos:
				t.key(arg)
			}
		}
		t.keywords(keywords, keyEntries, false)
	}
	e := textEntries
	switch typingMethod(args, keywords) {
	case "":
		return
	case "dispatchKeyEvent":
		e = keyEventEntries
	}
	t.keywords(keywords, e, true)
	for _, arg := range args {
		t.dictText(arg, e, false)
	}
}

// keywords masks typed keyword arguments and **kwargs dicts for a typing call.
func (t *typedValues) keywords(keywords []*pyast.Node, e entries, command bool) {
	named := e == keyEventEntries && namedKeyword(keywords)
	for _, kw := range keywords {
		if kw == nil {
			continue
		}
		switch value := lastNode(kw); {
		case kw.Ident == "":
			t.dictText(value, e, true)
		case typedEntry(kw.Ident, e):
			t.entry(kw.Ident, value, e, named)
		case command:
			t.dictText(value, e, false)
		}
	}
}

// scripted reports whether n is a string or f/t-string containing .value = or insertText.
func scripted(n *pyast.Node) bool {
	if n == nil {
		return false
	}
	switch n.Kind {
	case pyast.Constant:
		return n.IsStr && scriptTyping(n.Str)
	case pyast.JoinedStr, pyast.TemplateStr:
		for _, part := range nodesAt(n, 0) {
			if part != nil && part.Kind == pyast.Constant && part.IsStr && scriptTyping(part.Str) {
				return true
			}
		}
	}
	return false
}

// fields masks interpolation expressions in f-strings and t-strings that follow a script typing prefix.
func (t *typedValues) fields(n *pyast.Node) {
	typing := false
	for _, part := range nodesAt(n, 0) {
		switch {
		case part == nil:
		case part.Kind == pyast.Constant:
			typing = typing || part.IsStr && scriptTyping(part.Str)
		case typing && (part.Kind == pyast.FormattedValue || part.Kind == pyast.Interpolation):
			t.strings(nodeAt(part, 0))
		}
	}
}

// joined masks operands following a script typing operand in a binary operation chain.
func (t *typedValues) joined(n *pyast.Node) {
	typing := false
	for _, operand := range chainOperands(n) {
		if typing {
			t.strings(operand)
		} else {
			typing = scripted(operand)
		}
	}
}

// chainOperands flattens nested binary operations into left-to-right operands.
func chainOperands(n *pyast.Node) []*pyast.Node {
	var out []*pyast.Node
	stack := []*pyast.Node{n}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch {
		case top == nil:
		case top.Kind == pyast.BinOp:
			stack = append(stack, lastNode(top), nodeAt(top, 0))
		default:
			out = append(out, top)
		}
	}
	return out
}

// nameBindings collects value expressions bound to identifiers across assignments, loops, comprehensions, match captures, and functions.
func nameBindings(tree *pyast.Node) map[string][]*pyast.Node {
	out := map[string][]*pyast.Node{}
	defs := map[string][]*pyast.Node{}
	walk(tree, func(n *pyast.Node) {
		switch n.Kind {
		case pyast.Assign:
			for _, target := range nodesAt(n, 0) {
				bindTarget(out, target, nodeAt(n, 1))
			}
		case pyast.AnnAssign:
			bindTarget(out, nodeAt(n, 0), nodeAt(n, 2))
		case pyast.AugAssign, pyast.NamedExpr:
			bindTarget(out, nodeAt(n, 0), lastNode(n))
		case pyast.For, pyast.AsyncFor:
			bindTarget(out, nodeAt(n, 0), nodeAt(n, 1))
		case pyast.ListComp, pyast.SetComp, pyast.GeneratorExp, pyast.DictComp:
			for _, generator := range nodesAt(n, len(n.Fields)-1) {
				if generator != nil {
					bindTarget(out, nodeAt(generator, 0), nodeAt(generator, 1))
				}
			}
		case pyast.With, pyast.AsyncWith:
			for _, item := range nodesAt(n, 0) {
				if item != nil {
					bindTarget(out, nodeAt(item, 1), nodeAt(item, 0))
				}
			}
		case pyast.Match:
			bindCaptures(out, n)
		case pyast.FunctionDef, pyast.AsyncFunctionDef:
			defs[n.Ident] = append(defs[n.Ident], n)
			bindDefaults(out, n)
			bindReturns(out, n)
		case pyast.Lambda:
			bindDefaults(out, n)
		}
	})
	bindCalls(tree, out, defs)
	return out
}

// bindTarget binds all identifiers in target to value.
func bindTarget(out map[string][]*pyast.Node, target, value *pyast.Node) {
	if value == nil {
		return
	}
	walk(target, func(n *pyast.Node) {
		if n.Ident != "" {
			out[n.Ident] = append(out[n.Ident], value)
		}
	})
}

// bindCaptures binds pattern capture names in match to its subject expression.
func bindCaptures(out map[string][]*pyast.Node, match *pyast.Node) {
	subject := nodeAt(match, 0)
	if subject == nil {
		return
	}
	for _, c := range nodesAt(match, 1) {
		walk(c, func(n *pyast.Node) {
			switch n.Kind {
			case pyast.MatchAs, pyast.MatchStar, pyast.MatchMapping:
				if n.Ident != "" {
					out[n.Ident] = append(out[n.Ident], subject)
				}
			}
		})
	}
}

// bindDefaults binds parameters of def to its default value expressions.
func bindDefaults(out map[string][]*pyast.Node, def *pyast.Node) {
	names, values := parameters(argumentsOf(def))
	for _, value := range values {
		for _, name := range names {
			out[name] = append(out[name], value)
		}
	}
}

// bindReturns binds def's function name to all returned or yielded expressions.
func bindReturns(out map[string][]*pyast.Node, def *pyast.Node) {
	if def.Ident == "" {
		return
	}
	walk(def, func(n *pyast.Node) {
		switch n.Kind {
		case pyast.Return, pyast.Yield, pyast.YieldFrom:
			if value := nodeAt(n, 0); value != nil {
				out[def.Ident] = append(out[def.Ident], value)
			}
		}
	})
}

// bindCalls binds function and lambda parameters to passed call arguments.
func bindCalls(tree *pyast.Node, out map[string][]*pyast.Node, defs map[string][]*pyast.Node) {
	walk(tree, func(n *pyast.Node) {
		fn := nodeAt(n, 0)
		if n.Kind != pyast.Call || fn == nil {
			return
		}
		var callees []*pyast.Node
		if fn.Kind == pyast.Lambda {
			callees = append(callees, fn)
		} else if fn.Ident != "" {
			callees = append(callees, defs[fn.Ident]...)
			for _, bound := range out[fn.Ident] {
				if bound.Kind == pyast.Lambda {
					callees = append(callees, bound)
				}
			}
		}
		if len(callees) == 0 {
			return
		}
		passed := slices.Clone(nodesAt(n, 1))
		for _, kw := range nodesAt(n, 2) {
			if kw != nil {
				passed = append(passed, lastNode(kw))
			}
		}
		for _, callee := range callees {
			names, _ := parameters(argumentsOf(callee))
			for _, value := range passed {
				if value == nil {
					continue
				}
				for _, name := range names {
					out[name] = append(out[name], value)
				}
			}
		}
	})
}

// argumentsOf returns the arguments child node of a function or lambda definition.
func argumentsOf(def *pyast.Node) *pyast.Node {
	for _, field := range def.Fields {
		for _, n := range field {
			if n != nil {
				return n
			}
		}
	}
	return nil
}

// parameters extracts parameter names and default expressions from an arguments node in CPython field order.
func parameters(args *pyast.Node) (names []string, values []*pyast.Node) {
	if args == nil {
		return nil, nil
	}
	for _, i := range []int{0, 1, 2, 3, 5} {
		for _, arg := range nodesAt(args, i) {
			if arg != nil && arg.Ident != "" {
				names = append(names, arg.Ident)
			}
		}
	}
	for _, i := range []int{4, 6} {
		for _, value := range nodesAt(args, i) {
			if value != nil {
				values = append(values, value)
			}
		}
	}
	return names, values
}

// nodeAt returns the single node in field i of n, or nil.
func nodeAt(n *pyast.Node, i int) *pyast.Node {
	if i >= 0 && i < len(n.Fields) && len(n.Fields[i]) == 1 {
		return n.Fields[i][0]
	}
	return nil
}

// nodesAt returns the node slice in field i of n.
func nodesAt(n *pyast.Node, i int) []*pyast.Node {
	if i >= 0 && i < len(n.Fields) {
		return n.Fields[i]
	}
	return nil
}

// lastNode returns the single node in the last field of n.
func lastNode(n *pyast.Node) *pyast.Node {
	return nodeAt(n, len(n.Fields)-1)
}
