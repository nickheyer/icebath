package tools

import (
	"cmp"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/pyast"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Replacement of every value a parsed snippet types into a page, whatever its quotes, prefix or type
const typedMaskText = "'***'"

// Helpers of the snippet that type their text into a page, by the position of the text when it is passed positionally
var typingCalls = map[string]int{"fill_input": 1, "type_text": 0}

// Helpers of the snippet that press one key, by the position of the key when it is passed positionally
var keyCalls = map[string]int{"press_key": 0, "dispatch_key": 1}

// Browser commands that put text into a page, matched by the end of a command string: inserted text, IME composition text, key events
var typingMethods = []string{"insertText", "imeSetComposition", "dispatchKeyEvent"}

// Fields of a key event that tell which key it is, shown only when the event names a key that types no character
var keyFields = map[string]bool{"code": true, "keyIdentifier": true, "windowsVirtualKeyCode": true, "nativeVirtualKeyCode": true}

var (
	// A call of a typing or key helper, or a typing command named, each starting a region whose literals are masked in code that does not
	// parse. A helper name must not follow a letter, digit or underscore, which typingMatches checks
	typingCall = regexp.MustCompile(`(?:fill_input|type_text|press_key|dispatch_key)[` + strs.SpaceClass + `]*\(|` +
		`insertText|imeSetComposition|dispatchKeyEvent`)
	// el.value = in script, the plain way a snippet sets an input. A == or === comparison is refused by valueAssigns
	valueAssign = regexp.MustCompile(`\.value[` + strs.SpaceClass + `]*=`)
)

// Opening quotes of a literal, the first that matches winning: triple quotes before single ones, and the backslash escaped quotes of a
// string written inside a string
var literalQuotes = []string{"'''", `"""`, `\'`, `\"`, "\\`", "'", `"`, "`"}

// Span of the code that is shown masked, and the text shown in its place
type typedMask struct {
	start, end int
	with       string
}

// Arguments of a browser_exec call as a person sees them: the code with every value it types into a page masked, then every secret shape
// and held value of the profile masked. Arguments whose code is no text show as given. The handler always gets the code as written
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

// Value a param of a browser command that it puts into a page shows as, whatever its type
const typedValueText = "***"

// Params of browser commands that hold script the browser runs: the expression Runtime.evaluate runs, the function Runtime.callFunctionOn
// calls, and the source of a script added to every new document
var scriptParams = []string{"expression", "functionDeclaration", "source"}

// Arguments of a browser_cdp call as a person sees them: what the command puts into a page masked as the same command is masked in
// browser_exec code, then every secret shape and held value of the profile masked in the params, field by field. Arguments whose params
// are no object show as given. The handler always gets them as written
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

// Params of a browser command with what it puts into a page masked: the text of inserted text and of an IME composition; the text of a
// key event and its key, with its key codes, unless the key it names types no character; the literal script sets an input's value to or
// inserts, the script read as raw text as code that does not parse is; and each value handed to a function whose script does either.
// The params given are left as they are
func typedParams(method string, params map[string]any) map[string]any {
	out := maps.Clone(params)
	if e, ok := commandEntries(method); ok {
		key, _ := params["key"].(string)
		named := e == keyEventEntries && utf8.RuneCountInString(key) > 1
		for name := range params {
			if typedEntry(name, e) && !(named && (name == "key" || keyFields[name])) {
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

// Entries a browser command puts into a page, by the end of its method: those of a key event for dispatchKeyEvent, the text for the other
// typing commands. False for a command that types nothing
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

// Arguments handed to a function whose script types into a page, each with its value masked: the value and the unserializable value of
// an argument object, and the whole of an item that is no object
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

// Masks of script a browser command runs, read as raw text as code that does not parse is: every literal of each region that types into
// a page, and the literal after each .value assignment
func scriptMasks(script string) []typedMask {
	return append(unparsed(script), valueMasks(script)...)
}

// Code of a browser_exec call as a person sees it: every value it types into a page replaced by ***, selectors, URLs and the rest as
// written. When finding the typed values fails, every string literal of the code is masked, so showing a call never fails
func maskTyped(code string) string {
	return applyMasks(code, masksOf(code, typedMasks))
}

// Masks find gives of the code, or of every literal in it when find panics or gives a span outside the code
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

// Code with the masks applied in order of their start, the longer first where two start together and the first given where two are the
// same. A mask starting inside one already applied is dropped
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

// Masks of every value the code types into a page: those its syntax tree gives, or every literal of each typing call region when it does
// not parse, then the literal after each .value assignment. Code nested deeper than the parser goes has every literal masked instead
func typedMasks(code string) []typedMask {
	var masks []typedMask
	tree, err := pyast.Parse(code)
	switch {
	case errors.Is(err, pyast.ErrTooComplex):
		// CPython's parser raises MemoryError for source nested this deep, which the display masking answers by masking every literal
		return literalRegions(code, 0, len(code))
	case err != nil || tree == nil:
		masks = unparsed(code)
	default:
		masks = parsedMasks(tree, code)
	}
	return append(masks, valueMasks(code)...)
}

// Masks of the literal after each .value assignment of the text
func valueMasks(text string) []typedMask {
	var masks []typedMask
	for _, end := range valueAssigns(text) {
		if m, ok := literalMask(text, end); ok {
			masks = append(masks, m)
		}
	}
	return masks
}

// Prefix, opening quote and end of the string literal at start. A backslash escape never ends it, and one that never closes ends at its
// line break (\r, \r\n or \n, as the parser ends a line), a triple quoted one at the end of the code, with an empty quote. False when no
// literal starts there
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

// The f, r, b or u marker of one or two letters that opens a string literal at start, empty for none. Two letters give way to one when no
// quote follows them, and one letter followed by another marker letter is no prefix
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

// Whether a literal can open at the byte: a quote, or the backslash of an escaped quote
func opensLiteral(c byte) bool {
	return c == '\'' || c == '"' || c == '`' || c == '\\'
}

// End of the # comment at i, its line break excluded
func skipComment(code string, i int) int {
	if n := strings.IndexAny(code[i:], "\r\n"); n >= 0 {
		return i + n
	}
	return len(code)
}

// Mask of the string literal at start, its prefix and quotes kept around ***
func literalMask(code string, start int) (typedMask, bool) {
	prefix, quote, end, ok := literalEnd(code, start)
	if !ok {
		return typedMask{}, false
	}
	return typedMask{start, end, prefix + quote + "***" + quote}, true
}

// Index of the parenthesis that closes the call i sits inside, string literals and comments stepped over, the end of the code when none
// closes it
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

// A mask for every string literal in code[start:end], found by scanning the raw text. Quoted text in a comment is masked too, and a lone
// quote there (# don't) ends with the comment; a literal that never closes outside a comment leaves the scan out of step, so the rest of
// the region is masked whole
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

// Spans of the string literals of the code as callEnd steps over them: comments skipped, a literal that never closes ending at its line
// break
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

// End of the literal span holding the offset, -1 when no literal holds it
func holdingSpan(spans [][2]int, at int) int {
	i, _ := slices.BinarySearchFunc(spans, at, func(span [2]int, at int) int { return cmp.Compare(span[0], at+1) })
	if i > 0 && at < spans[i-1][1] {
		return spans[i-1][1]
	}
	return -1
}

// Every literal inside each typing call region of code that does not parse. The region of a typing command named inside a string, as in
// cdp('Input.insertText', text='...'), starts after that string, so the scan starts in step with the quotes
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

// Spans of every typing call match of the code, left to right and apart, a helper name refused where it follows a letter, digit or
// underscore (Python's \b before a word)
func typingMatches(code string) [][2]int {
	var found [][2]int
	for i := 0; i < len(code); {
		loc := typingCall.FindStringIndex(code[i:])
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

// Whether the rune is a word character of Python's regular expressions: a letter, a number or the underscore
func wordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// Ends of every .value = assignment of the text, past the space after the =, never a == or === comparison
func valueAssigns(text string) []int {
	var ends []int
	for i := 0; i < len(text); {
		loc := valueAssign.FindStringIndex(text[i:])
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

// Whether a string is script that sets an input's value or inserts text
func scriptTyping(text string) bool {
	return strings.Contains(text, "insertText") || len(valueAssigns(text)) > 0
}

// Spans of every value a parsed snippet types into a page
type typedValues struct {
	code         string
	bindings     map[string][]*pyast.Node
	out          []typedMask
	followed     map[string]bool     // names whose bound values strings has masked
	dictFollowed map[dictFollow]bool // names whose bound dicts dictText has read for one kind of entries
}

// A name dictText follows, with the entries it reads and whether the name is spread
type dictFollow struct {
	name   string
	e      entries
	spread bool
}

// Entries of a params dict, and keywords of a call, that carry what the call puts into a page, by the call the dict goes to
type entries uint8

const (
	textEntries     entries = iota // text of Input.insertText and Input.imeSetComposition
	keyEventEntries                // text, unmodifiedText, the key and the key codes of Input.dispatchKeyEvent
	keyEntries                     // key of press_key and dispatch_key
)

// Whether an entry or keyword of the name carries what a call of the entries puts into a page
func typedEntry(name string, e entries) bool {
	switch e {
	case textEntries:
		return name == "text"
	case keyEventEntries:
		return name == "text" || name == "unmodifiedText" || name == "key" || keyFields[name]
	}
	return name == "key"
}

// Spans of every value the parsed code types into a page: the visit of every call, every f-string and t-string, and every chain of
// binary operations, each once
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

// Visits every node under root, root included, breadth first and parents before their children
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

// Masks the span of the node
func (t *typedValues) mask(n *pyast.Node) {
	t.out = append(t.out, typedMask{n.Start, n.End, typedMaskText})
}

// Whether a constant is a value a page can be given: a string, bytes or a number, never None, True, False or the ellipsis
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

// Masks every string, bytes and number constant of expr, an f-string or t-string whole, and the values bound to each name and attribute
// name it reads, each name followed once for the whole snippet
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

// Whether a key is a string naming one that types no character, such as Enter or Tab
func namedKey(n *pyast.Node) bool {
	return n != nil && n.Kind == pyast.Constant && n.IsStr && utf8.RuneCountInString(n.Str) > 1
}

// Masks a key a helper presses or an event names, unless it is a string naming a key: one character is typed text, and any other
// expression has the values it reads masked
func (t *typedValues) key(expr *pyast.Node) {
	if !namedKey(expr) {
		t.strings(expr)
	}
}

// Masks one entry or keyword of a call that puts it into a page: text always, a key unless it names one, and the code and key codes of a
// key event unless the event names a key
func (t *typedValues) entry(name string, value *pyast.Node, e entries, named bool) {
	switch {
	case !typedEntry(name, e):
	case name == "key":
		t.key(value)
	case keyFields[name]:
		if !named {
			t.strings(value)
		}
	default:
		t.strings(value)
	}
}

// Masks the entries of a params dict that carry what a call puts into a page, the dict given literally, by name, spread, merged with |,
// built by dict(), or returned by a function the snippet defines. Spread says expr is spread with ** into a call or a dict, so it is a
// params dict for sure: then any other expression whose entries cannot be read (a comprehension, a subscript, a conditional) has every
// value it reads masked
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

// Whether the key entry of a dict literal names a key that types no character, the last such entry deciding
func namedKeyIn(keys, values []*pyast.Node) bool {
	named := false
	for i := range min(len(keys), len(values)) {
		if key := keys[i]; key != nil && key.Kind == pyast.Constant && key.IsStr && key.Str == "key" {
			named = namedKey(values[i])
		}
	}
	return named
}

// Whether the key keyword of a call names a key that types no character
func namedKeyword(keywords []*pyast.Node) bool {
	named := false
	for _, kw := range keywords {
		if kw != nil && kw.Ident == "key" {
			named = namedKey(lastNode(kw))
		}
	}
	return named
}

// Typing command a call names: the method a string argument or keyword value ends in, empty for none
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

// Masks what a call puts into a page: the text of a typing helper, the key of a key helper, and the text, key and dicts handed to a
// browser command that inserts text or sends a key event, a splat counting as the value it may carry; and the values a format call puts
// into script that sets an input's value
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
	if pos, ok := typingCalls[name]; ok {
		for i, arg := range args {
			if i == pos || arg != nil && arg.Kind == pyast.Starred {
				t.strings(arg)
			}
		}
		t.keywords(keywords, textEntries, false)
		return
	}
	if pos, ok := keyCalls[name]; ok {
		for i, arg := range args {
			switch {
			case arg != nil && arg.Kind == pyast.Starred:
				t.strings(arg)
			case i == pos:
				t.key(arg)
			}
		}
		t.keywords(keywords, keyEntries, false)
		return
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

// Masks the keywords of a typing call that carry what it puts into a page, and the entries of each ** dict; for a browser command, the
// entries of each dict any other keyword passes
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

// Whether a string of the snippet is script that sets an input's value or inserts text: a str constant, or a literal part of an f-string
// or t-string, holding .value = or insertText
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

// Masks the values of the replacement fields of an f-string or t-string that come after script setting an input's value or inserting
// text, as in f"el.value = '{pw}'"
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

// Masks the operands joined or formatted after script that sets an input's value or inserts text, in a chain of binary operations such
// as "el.value = '" + pw + "'" or "el.value = '%s'" % pw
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

// Operands of a chain of binary operations, left to right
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

// Every value bound to each name of the snippet: assignment targets (tuples, attributes and subscripts included), loop and comprehension
// variables, with ... as, walrus targets and match captures; the parameters of each function and lambda the snippet defines, bound to
// their defaults and to every argument a call passes; and a function's name, bound to every value it returns or yields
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

// Binds every name and attribute name in target to value; a tuple target takes the whole value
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

// Binds each name the patterns of a match statement capture to its subject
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

// Binds every parameter of a function or lambda to each default value it declares
func bindDefaults(out map[string][]*pyast.Node, def *pyast.Node) {
	names, values := parameters(argumentsOf(def))
	for _, value := range values {
		for _, name := range names {
			out[name] = append(out[name], value)
		}
	}
}

// Binds a function's name to every value it returns or yields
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

// Binds every parameter of a function or lambda the snippet defines to every argument a call of it passes: a call by the function's name
// or a method's name, of a name bound to a lambda, or of a lambda written in place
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

// Arguments node of a function or lambda definition: the first of its fields that holds a node, as the name of a function is no node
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

// Names of the parameters of an arguments node (positional only, positional, *args, keyword only and **kwargs) and its default values
// (keyword only defaults, then positional ones), by CPython's field order of arguments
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

// The one node of field i of n, nil when the field is absent, empty or a list
func nodeAt(n *pyast.Node, i int) *pyast.Node {
	if i >= 0 && i < len(n.Fields) && len(n.Fields[i]) == 1 {
		return n.Fields[i][0]
	}
	return nil
}

// The nodes of field i of n
func nodesAt(n *pyast.Node, i int) []*pyast.Node {
	if i >= 0 && i < len(n.Fields) {
		return n.Fields[i]
	}
	return nil
}

// The one node of the last field of n: a keyword's value, the right operand of a binary operation, the value of an augmented assignment
// or of a walrus
func lastNode(n *pyast.Node) *pyast.Node {
	return nodeAt(n, len(n.Fields)-1)
}
