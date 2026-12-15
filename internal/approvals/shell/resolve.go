package shell

import (
	"cmp"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Static resolution of shell expansions decidable from the command line: brace expansions, literal variable assignments, inline functions,
// aliases, and literal command substitutions. Every approval floor inspects both the original text and resolved copies, and the runtime
// walk reuses this brace expander.

// Brace expansion bounds: nesting levels followed, and words one expansion may give.
const (
	MaxBraceLevels = 8
	MaxBraceWords  = 1024
)

// Closing returns the byte offset where ')' or '}' closes the opening '(' or '{' at open in text, respecting quotes, escapes, and nesting, or -1.
func Closing(text string, open int) int {
	want, nest := byte(')'), byte('(')
	if text[open] == '{' {
		want, nest = '}', '{'
	}
	level := 0
	for i := open; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\':
			i++
		case c == '\'':
			if j := strings.IndexByte(text[i+1:], '\''); j >= 0 {
				i += j + 1
			} else {
				return -1
			}
		case c == '"':
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
		case c == nest:
			level++
		case c == want:
			level--
			if level == 0 {
				return i
			}
		}
	}
	return -1
}

// BraceAt finds the first unquoted brace expansion in word ({a,b} or a {1..3} sequence) and returns its bounds and its items, or -1.
func BraceAt(word string) (open, end int, items []string) {
	for i := 0; i < len(word); i++ {
		switch c := word[i]; {
		case c == '\\':
			i++
		case c == '\'':
			if j := strings.IndexByte(word[i+1:], '\''); j >= 0 {
				i += j + 1
			}
		case c == '"':
			for i++; i < len(word) && word[i] != '"'; i++ {
				if word[i] == '\\' {
					i++
				}
			}
		case c == '$' && i+1 < len(word) && (word[i+1] == '{' || word[i+1] == '('):
			if j := Closing(word, i+1); j > 0 {
				i = j
			}
		case c == '{':
			level, start := 0, i+1
			var parts []string
			for j := i + 1; j < len(word); j++ {
				switch word[j] {
				case '\\':
					j++
				case '\'':
					if k := strings.IndexByte(word[j+1:], '\''); k >= 0 {
						j += k + 1
					}
				case '"':
					for j++; j < len(word) && word[j] != '"'; j++ {
						if word[j] == '\\' {
							j++
						}
					}
				case '{':
					level++
				case ',':
					if level == 0 {
						parts = append(parts, word[start:j])
						start = j + 1
					}
				case '}':
					if level > 0 {
						level--
						continue
					}
					if len(parts) > 0 {
						return i, j, append(parts, word[start:j])
					}
					if sequence := sequenceOf(word[i+1 : j]); sequence != nil {
						return i, j, sequence
					}
					j = len(word)
				}
			}
		}
	}
	return -1, -1, nil
}

// sequenceOf expands a numeric or single-letter range sequence (1..5, a..e, 1..10..2) up to MaxBraceWords items.
func sequenceOf(text string) []string {
	parts := strings.Split(text, "..")
	if len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	step := 1
	if len(parts) == 3 {
		n, err := strconv.Atoi(parts[2])
		if err != nil || n == 0 || n == math.MinInt {
			return nil
		}
		if n < 0 {
			n = -n
		}
		step = n
	}
	from, err1 := strconv.Atoi(parts[0])
	to, err2 := strconv.Atoi(parts[1])
	letters := err1 != nil || err2 != nil
	if letters {
		if len(parts[0]) != 1 || len(parts[1]) != 1 {
			return nil
		}
		from, to = int(parts[0][0]), int(parts[1][0])
	}
	dir := cmp.Compare(to, from)
	var remaining uint64
	if dir > 0 {
		remaining = uint64(to) - uint64(from)
	} else if dir < 0 {
		remaining = uint64(from) - uint64(to)
	}
	var out []string
	for n := from; len(out) <= MaxBraceWords; {
		if letters {
			out = append(out, string(rune(n)))
		} else {
			out = append(out, strconv.Itoa(n))
		}
		if dir == 0 || uint64(step) > remaining {
			break
		}
		remaining -= uint64(step)
		n += step * dir
	}
	return out
}

// Braced expands unquoted brace expressions in word up to MaxBraceLevels deep and MaxBraceWords total, reporting whether expansion
// completed cleanly. When a limit is hit, it returns the words expanded so far and false.
func Braced(word string) ([]string, bool) {
	return Lexer{}.braced(word, 0)
}

// braced expands word at nesting level, charging the length of every word it builds to the budget of l.
func (l Lexer) braced(word string, level int) ([]string, bool) {
	l.spend(len(word) + 1)
	open, end, items := BraceAt(word)
	if open < 0 {
		return []string{word}, true
	}
	if level > MaxBraceLevels || len(items) > MaxBraceWords {
		return []string{word}, false
	}
	var out []string
	for _, item := range items {
		expansions, whole := l.braced(word[:open]+item+word[end+1:], level+1)
		if !whole {
			return out, false
		}
		for _, expanded := range expansions {
			if len(out) >= MaxBraceWords {
				return out, false
			}
			out = append(out, expanded)
		}
	}
	return out, true
}

// BraceWords expands a command word containing a brace expression into unquoted argv words ({sh,-c,'x'} becomes sh, -c, x).
// Returns ok=false if word has no brace expression, and marks the scan incomplete if expansion hits a bound.
func (l Lexer) BraceWords(word string) ([]string, bool) {
	if !strings.Contains(word, "{") {
		return nil, false
	}
	if open, _, _ := BraceAt(word); open < 0 {
		return nil, false
	}
	expanded, whole := l.braced(word, 0)
	if !whole {
		l.Unread("a brace expansion larger than the analyzer allows")
	}
	l.spend(len(expanded) + 1)
	out := make([]string, 0, len(expanded))
	for _, item := range expanded {
		value, ok := unquote(item)
		if !ok {
			return nil, false
		}
		out = append(out, value)
	}
	return out, len(out) > 1
}

// Function represents a shell function defined on a command line: name, body, definition offset, and whether it runs in a subshell.
type Function struct {
	Name, Body string
	At         int
	Subshell   bool
}

// Matches shell function headers (name () or function name) up to the opening brace or parenthesis.
var functionDefinition = regexp.MustCompile(`(?:^|[\s;&|(){}` + "`" + `])(?:function[ \t]+([A-Za-z_][A-Za-z0-9_.:-]*)(?:[ \t]*\(\s*\))?|` +
	`([A-Za-z_][A-Za-z0-9_.:-]*)[ \t]*\(\s*\))\s*[{(]`)

// Functions returns the functions text defines, in order.
func Functions(text string) []Function {
	if !strings.Contains(text, "(") && !strings.Contains(text, "function") {
		return nil
	}
	var out []Function
	for _, m := range functionDefinition.FindAllStringSubmatchIndex(text, -1) {
		name := ""
		switch {
		case m[2] >= 0:
			name = text[m[2]:m[3]]
		case m[4] >= 0:
			name = text[m[4]:m[5]]
		}
		open := m[1] - 1
		end := Closing(text, open)
		if name == "" || end < 0 {
			continue
		}
		out = append(out, Function{Name: name, Body: text[open+1 : end], At: m[0], Subshell: text[open] == '('})
	}
	return out
}

// Builtins that declare variables from NAME=VALUE operands.
var declarers = map[string]bool{"export": true, "readonly": true, "declare": true, "typeset": true, "local": true}

// Assigned returns every value each variable may hold on the line: the value the carried state gives it before the line starts, then
// every value the line gives it through a NAME=VALUE statement or a declaring builtin (export, declare, typeset, local, readonly). The
// carried value stays among them when the line assigns the variable too, since a reference before that assignment reads it. aliases is
// every text the carried state and the line give each alias.
func (l Lexer) Assigned(text string) (variables, aliases map[string][]string) {
	pair := l.Memo("assigned", text, func() any {
		variables, aliases := l.assigned(text)
		return [2]map[string][]string{variables, aliases}
	}).([2]map[string][]string)
	return pair[0], pair[1]
}

// assigned reads what Assigned returns.
func (l Lexer) assigned(text string) (variables, aliases map[string][]string) {
	variables, aliases = map[string][]string{}, map[string][]string{}
	add := func(set map[string][]string, name, value string) {
		if !slices.Contains(set[name], value) {
			set[name] = append(set[name], value)
		}
	}
	if c := l.c; c != nil {
		for name, value := range c.Variables {
			add(variables, name, value)
		}
		for name, value := range c.Aliases {
			add(aliases, name, value)
		}
	}
	for region := range l.regions(text) {
		words, ok := l.Words(text[:region[1]], region[0])
		if !ok {
			continue
		}
		args := Arguments(words)
		k := 0
		for ; k < len(args) && Assignment(args[k].Raw); k++ {
			name, value, _ := strings.Cut(args[k].Value, "=")
			add(variables, name, value)
		}
		if k >= len(args) {
			continue
		}
		switch command := lowerName(args[k].Value); {
		case declarers[command]:
			for _, w := range args[k+1:] {
				if name, value, ok := strings.Cut(w.Value, "="); ok && Assigns(w.Value) {
					add(variables, name, value)
				}
			}
		case command == "alias":
			for _, w := range args[k+1:] {
				if name, value, ok := strings.Cut(w.Value, "="); ok && name != "" && !strings.HasPrefix(name, "-") {
					add(aliases, name, value)
				}
			}
		}
	}
	return variables, aliases
}

// Matches a variable reference: $NAME, ${NAME}, and the special parameters.
var reference = regexp.MustCompile(`\$(?:\{([A-Za-z_][A-Za-z0-9_]*)\}|([A-Za-z_][A-Za-z0-9_]*)|\{?([0-9@*#?$!-])\}?)`)

// selfReferences locates references to variable name ($NAME or ${NAME}) inside an assigned value, representing the prior value before
// assignment. operated is true when an operator is applied (${NAME:-x}, ${#NAME}, ${!NAME}), preventing plain value substitution.
func selfReferences(value, name string) (spans [][2]int, operated bool) {
	if !strings.Contains(value, "$") {
		return nil, false
	}
	for _, m := range reference.FindAllStringSubmatchIndex(value, -1) {
		if m[2] >= 0 && value[m[2]:m[3]] == name || m[4] >= 0 && value[m[4]:m[5]] == name {
			spans = append(spans, [2]int{m[0], m[1]})
		}
	}
	for at := 0; at < len(value); {
		k := strings.Index(value[at:], "${")
		if k < 0 {
			break
		}
		at += k + 2
		inner := value[at:]
		if end := Closing(value, at-1); end >= 0 {
			inner = value[at:end]
		}
		if inner != name && leadingName(strings.TrimLeft(inner, "#!")) == name {
			operated = true
		}
	}
	return spans, operated
}

// prior returns the values among values, every value the line and the carried state give variable name, that do not refer to the
// variable itself. They are what a reference inside one of its own assignments (PATH=/opt/bin:$PATH) can stand for.
func prior(name string, values []string) []string {
	var out []string
	for _, value := range values {
		if spans, operated := selfReferences(value, name); len(spans) == 0 && !operated {
			out = append(out, value)
		}
	}
	return out
}

// settled resolves candidate values for variable name outside its own assignments from all values assigned on the line or in carried state:
// non-self-referential values plus self-referential values with $NAME replaced by non-self values. If every value references itself, the
// prior value comes from outside the line (replaced with empty like an unset variable) and decided becomes false (same when an operator
// modifies the variable). Returned values never self-reference, guaranteeing termination.
func settled(name string, values []string) (out []string, decided bool) {
	type own struct {
		value string
		spans [][2]int
	}
	var owns []own
	decided = true
	for _, value := range values {
		switch spans, operated := selfReferences(value, name); {
		case operated:
			decided = false
		case len(spans) > 0:
			owns = append(owns, own{value, spans})
		default:
			out = append(out, value)
		}
	}
	if len(owns) == 0 {
		return out, decided
	}
	before := slices.Clone(out)
	if len(before) == 0 {
		before, decided = []string{""}, false
	}
	for _, o := range owns {
		for _, earlier := range before {
			edits := make([]Edit, len(o.spans))
			for i, span := range o.spans {
				edits[i] = Edit{span[0], span[1], earlier}
			}
			if value := Splice(o.value, edits); len(out) < maxResolved && !slices.Contains(out, value) {
				out = append(out, value)
			}
		}
	}
	return out, decided
}

// assignmentSpans collects word byte spans for every variable assigned via NAME=VALUE or a declaring builtin in text.
func (l Lexer) assignmentSpans(text string) map[string][][2]int {
	return l.Memo("assignment spans", text, func() any {
		out := map[string][][2]int{}
		for region := range l.regions(text) {
			words, ok := l.Words(text[:region[1]], region[0])
			if !ok {
				continue
			}
			args := Arguments(words)
			k := 0
			for ; k < len(args) && Assignment(args[k].Raw); k++ {
				name, _, _ := strings.Cut(args[k].Value, "=")
				out[name] = append(out[name], [2]int{args[k].Start, args[k].End})
			}
			if k >= len(args) || !declarers[lowerName(args[k].Value)] {
				continue
			}
			for _, w := range args[k+1:] {
				if name, _, ok := strings.Cut(w.Value, "="); ok && Assigns(w.Value) {
					out[name] = append(out[name], [2]int{w.Start, w.End})
				}
			}
		}
		return out
	}).(map[string][][2]int)
}

// Expands reports whether word contains an unresolvable expansion: an unassigned or purely self-referential variable (see settled), a
// special/positional parameter, an unsupported ${...} operator, or a non-literal command substitution. Single-quoted text never expands.
// Opaque carried variables and unresolvable ${...} forms on assigned variables mark the scan incomplete because environment-word guesses
// do not cover them.
func (l Lexer) Expands(word string, variables map[string][]string) bool {
	skip := 0
	for st := range l.Scan(word, 0, -1, Options{Unquoted: true, Quoted: true}) {
		if st.Quote == '\'' || st.I < skip {
			continue
		}
		c := word[st.I]
		switch {
		case st.Kind == Subst && c == '`':
			if st.J <= st.I+1 || !l.output(word[st.I+1:st.J-1], 0, 0).Known {
				return true
			}
		case st.Kind == Subst:
			if st.J <= st.I+2 || !l.output(word[st.I+2:st.J-1], 0, 0).Known {
				return true
			}
		case c == '$' && st.Kind == Char:
			m := reference.FindStringSubmatchIndex(word[st.I:])
			if m != nil && m[0] == 0 && (m[2] >= 0 || m[4] >= 0) {
				name := word[st.I+max(m[2], m[4]) : st.I+max(m[3], m[5])]
				if l.opaque(name) {
					l.Unread(unreadOpaque)
					return true
				}
				if values, decided := settled(name, variables[name]); len(values) == 0 || !decided {
					return true
				}
				continue
			}
			if !strings.HasPrefix(word[st.I:], "${") {
				if m != nil && m[0] == 0 || strings.HasPrefix(word[st.I:], "$(") {
					return true
				}
				continue
			}
			end := Closing(word, st.I+1)
			if end < 0 {
				return true
			}
			_, decided, named := l.parameter(word[st.I:end+1], variables)
			switch {
			case decided:
				skip = end + 1
				continue
			case named:
				l.Unread(unreadParameter)
			}
			return true
		}
	}
	return false
}

// parameter evaluates a ${...} expansion (from ${ through its closing brace) against assigned variables, returning candidate values,
// whether the candidate list is complete (decided), and whether the variable was assigned on the line or in carried state (named).
// For unassigned variables, default forms (${NAME-word}, ${NAME:-word}, ${NAME=word}, ${NAME:=word}) return word with decided=false
// because the environment might set NAME.
func (l Lexer) parameter(form string, variables map[string][]string) (values []string, decided, named bool) {
	// A variable assigned only from its own earlier value holds something the line does not show, so nothing worked out from it is all
	// the form can give.
	sure := true
	defer func() { decided = decided && sure }()
	held := func(name string) ([]string, bool) {
		values, decided := settled(name, variables[name])
		sure = sure && decided
		return values, len(values) > 0
	}
	inner := form[2 : len(form)-1]
	switch {
	case strings.HasPrefix(inner, "#") && len(inner) > 1 && variableName.MatchString(inner[1:]):
		name := inner[1:]
		if l.opaque(name) {
			return nil, false, true
		}
		given, known := held(name)
		if !known {
			return nil, false, false
		}
		for _, value := range given {
			values = append(values, strconv.Itoa(utf8.RuneCountInString(value)))
		}
		return values, true, true
	case strings.HasPrefix(inner, "!"):
		name := leadingName(inner[1:])
		if name == "" || inner[1:] != name || l.opaque(name) {
			return nil, false, name != "" && (variables[name] != nil || l.opaque(name))
		}
		targets, known := held(name)
		if !known {
			return nil, false, false
		}
		for _, target := range targets {
			if !variableName.MatchString(target) || l.opaque(target) {
				return nil, false, true
			}
			pointed, known := held(target)
			if !known {
				return nil, false, true
			}
			values = append(values, pointed...)
		}
		return values, true, true
	}
	name := leadingName(inner)
	if name == "" {
		return nil, false, false
	}
	rest := inner[len(name):]
	given, known := held(name)
	if l.opaque(name) {
		return nil, false, true
	}
	if strings.HasPrefix(rest, "[") {
		end := strings.IndexByte(rest, ']')
		if !known || end < 0 || rest[end+1:] != "" || !slices.Contains([]string{"0", "@", "*"}, rest[1:end]) {
			return nil, false, known
		}
		return slices.Clone(given), true, true
	}
	if rest == "" {
		return slices.Clone(given), known, known
	}
	for _, op := range []string{":-", ":=", ":+", ":?", "-", "=", "+", "?"} {
		word, ok := strings.CutPrefix(rest, op)
		if !ok {
			continue
		}
		alternative, literal := "", !strings.ContainsAny(word, "$`")
		if literal {
			if alternative, literal = unquote(word); !literal {
				return nil, false, known
			}
		}
		kind := op[len(op)-1]
		if !known {
			if literal && (kind == '-' || kind == '=') {
				return []string{alternative}, false, false
			}
			return nil, false, false
		}
		decided = true
		for _, value := range given {
			empty := value == "" && strings.HasPrefix(op, ":")
			switch {
			case kind == '+' && empty:
				values = append(values, "")
			case kind == '+' || empty && kind != '?':
				if !literal {
					return nil, false, true
				}
				values = append(values, alternative)
			case !empty:
				values = append(values, value)
			}
		}
		return values, decided, true
	}
	if !known {
		return nil, false, false
	}
	edit, ok := l.parameterEdit(rest)
	if !ok {
		return nil, false, true
	}
	for _, value := range given {
		values = append(values, edit(value))
	}
	return values, true, true
}

// parameterEdit applies non-glob ${NAME...} string operators: literal prefix/suffix trimming (#, ##, %, %%), literal replacement
// (/, //, /#, /%), case conversion (^, ^^, ",", ",,", ~, ~~), and literal substring slicing (:offset, :offset:length). Returns ok=false otherwise.
func (l Lexer) parameterEdit(rest string) (edit func(string) string, ok bool) {
	literal := func(text string) (string, bool) {
		if strings.ContainsAny(text, "*?[\\'\"$`") {
			return "", false
		}
		return text, true
	}
	for _, op := range []string{"##", "#", "%%", "%"} {
		pattern, found := strings.CutPrefix(rest, op)
		if !found {
			continue
		}
		pattern, ok := literal(pattern)
		if !ok {
			return nil, false
		}
		if op[0] == '#' {
			return func(value string) string { return strings.TrimPrefix(value, pattern) }, true
		}
		return func(value string) string { return strings.TrimSuffix(value, pattern) }, true
	}
	if body, found := strings.CutPrefix(rest, "/"); found {
		mode := byte(0)
		if body != "" && strings.ContainsRune("/#%", rune(body[0])) {
			mode, body = body[0], body[1:]
		}
		pattern, replacement, _ := strings.Cut(body, "/")
		pattern, ok1 := literal(pattern)
		replacement, ok2 := literal(replacement)
		if !ok1 || !ok2 || pattern == "" {
			return nil, false
		}
		return func(value string) string {
			switch mode {
			case '/':
				return strings.ReplaceAll(value, pattern, replacement)
			case '#':
				if strings.HasPrefix(value, pattern) {
					return replacement + value[len(pattern):]
				}
				return value
			case '%':
				if strings.HasSuffix(value, pattern) {
					return value[:len(value)-len(pattern)] + replacement
				}
				return value
			}
			return strings.Replace(value, pattern, replacement, 1)
		}, true
	}
	cases := map[string]func(string) string{"^^": strings.ToUpper, ",,": strings.ToLower, "~~": swapCase,
		"^": firstRune(strings.ToUpper), ",": firstRune(strings.ToLower), "~": firstRune(swapCase)}
	if change, found := cases[rest]; found {
		return change, true
	}
	if spec, found := strings.CutPrefix(rest, ":"); found {
		from, length, bounded := strings.Cut(spec, ":")
		offset, err1 := strconv.Atoi(strings.TrimSpace(from))
		count, err2 := strconv.Atoi(strings.TrimSpace(length))
		if err1 != nil || bounded && err2 != nil {
			return nil, false
		}
		return func(value string) string {
			runes := []rune(value)
			start := offset
			if start < 0 {
				start += len(runes)
			}
			if start < 0 || start > len(runes) {
				return ""
			}
			end := len(runes)
			switch {
			case bounded && count >= 0:
				end = min(start+count, len(runes))
			case bounded:
				end = len(runes) + count
			}
			if end < start {
				return ""
			}
			return string(runes[start:end])
		}, true
	}
	return nil, false
}

// firstRune applies change only to the first rune in value.
func firstRune(change func(string) string) func(string) string {
	return func(value string) string {
		if value == "" {
			return value
		}
		_, size := utf8.DecodeRuneInString(value)
		return change(value[:size]) + value[size:]
	}
}

// swapCase returns value with the case of every letter swapped.
func swapCase(value string) string {
	return strings.Map(func(r rune) rune {
		if upper := strings.ToUpper(string(r)); upper != string(r) {
			return []rune(upper)[0]
		}
		return []rune(strings.ToLower(string(r)))[0]
	}, value)
}

// Maximum resolved copies of one command line.
const maxResolved = 64

// Resolved returns copies of text with the words the line decides at run time put in place: each variable reference replaced by each
// value the line assigns it, each alias the line defines expanded in command position, each command substitution in command position
// replaced by its literal output, and each brace expansion in command position spread into its words. It also returns the body of each
// function the line defines, once per call, with the call's arguments in place of $1 to $9, $@ and $*. Every copy is charged to the
// budget, and past maxResolved copies the scan is marked incomplete.
func (l Lexer) Resolved(text string) []string {
	return l.Memo("resolved", text, func() any { return l.resolved(text) }).([]string)
}

// resolved computes Resolved copies and, once per detection call, prepends pre-command statements and variable-triggered commands from
// carried shell state (see carriedCommands). Functions defined in carried state count as defined before the command line.
func (l Lexer) resolved(text string) []string {
	variables, aliases := l.Assigned(text)
	functions := Functions(text)
	if l.c != nil {
		functions = append(slices.Clone(l.c.Functions), functions...)
	}
	var out []string
	seen := map[string]bool{text: true}
	add := func(copy string) bool {
		if seen[copy] {
			return true
		}
		if len(out) >= maxResolved {
			l.Unread("too many expanded forms of one command to analyze")
			return false
		}
		l.spend(utf8.RuneCountInString(copy) + 1)
		seen[copy] = true
		out = append(out, copy)
		return true
	}
	for _, command := range l.carriedCommands(text) {
		if !add(command) {
			return out
		}
	}
	if strings.ContainsAny(text, "$`") {
		if expanded, ok := l.substituteCommands(text); ok {
			if !add(expanded) {
				return out
			}
		}
	}
	if strings.Contains(text, "$") {
		for _, copy := range l.substituteVariables(text, variables) {
			if !add(copy) {
				return out
			}
		}
	}
	var edits [][]Edit
	called := map[string]bool{}
	for _, f := range functions {
		called[f.Name] = true
	}
	for region := range l.regions(text) {
		words, ok := l.Words(text[:region[1]], region[0])
		args := Arguments(words)
		if !ok || len(args) == 0 {
			continue
		}
		k := 0
		for k < len(args) && Assignment(args[k].Raw) {
			k++
		}
		if k >= len(args) {
			continue
		}
		head := args[k]
		var replacements []string
		for _, value := range aliases[head.Raw] {
			replacements = append(replacements, value)
		}
		if spread, ok := l.BraceWords(head.Raw); ok {
			replacements = append(replacements, Join(spread...))
		}
		for _, replacement := range replacements {
			edits = append(edits, []Edit{{head.Start, head.End, replacement}})
		}
		if called[head.Value] {
			for _, f := range functions {
				if f.Name == head.Value && f.At < head.Start {
					if !add(callBody(f.Body, WordValues(args[k+1:]))) {
						return out
					}
				}
			}
		}
	}
	for _, edit := range edits {
		if !add(Splice(text, edit)) {
			return out
		}
	}
	return out
}

// substituteVariables generates copies of text with non-single-quoted assigned variables and resolvable ${...} forms replaced by their
// candidate values (using settled values generally, or prior values inside self-assignments). Returned copies never self-reference, ensuring
// termination. When IFS contains non-whitespace characters, an additional copy splits unquoted replacements on IFS delimiters.
func (l Lexer) substituteVariables(text string, variables map[string][]string) []string {
	type at struct {
		start, end int
		key        string
		values     []string
		unquoted   bool
	}
	var found []at
	skip := 0
	assigning := l.assignmentSpans(text)
	for st := range l.Scan(text, 0, -1, Options{}) {
		if st.Kind != Char || st.Quote == '\'' || text[st.I] != '$' || st.I < skip {
			continue
		}
		m := reference.FindStringSubmatchIndex(text[st.I:])
		if m != nil && m[0] == 0 && (m[2] >= 0 || m[4] >= 0) {
			name := text[st.I+max(m[2], m[4]) : st.I+max(m[3], m[5])]
			if len(variables[name]) == 0 {
				continue
			}
			// Inside an assignment to the same variable, references read the prior value assigned elsewhere.
			// All other references use settled values that never reference the variable recursively.
			key, values := name, []string(nil)
			if slices.ContainsFunc(assigning[name], func(span [2]int) bool { return span[0] <= st.I && st.I < span[1] }) {
				key, values = name+"=", prior(name, variables[name])
			} else {
				values, _ = settled(name, variables[name])
			}
			if len(values) > 0 {
				found = append(found, at{st.I, st.I + m[1], key, values, st.Quote == 0})
			}
			continue
		}
		if !strings.HasPrefix(text[st.I:], "${") {
			continue
		}
		end := Closing(text, st.I+1)
		if end < 0 {
			continue
		}
		form := text[st.I : end+1]
		if values, _, _ := l.parameter(form, variables); len(values) > 0 {
			found = append(found, at{st.I, end + 1, form, values, st.Quote == 0})
			skip = end + 1
		}
	}
	if len(found) == 0 {
		return nil
	}
	split := splitter(variables["IFS"])
	choose := func(pick map[string]int, splitting bool) string {
		edits := make([]Edit, 0, len(found))
		for _, f := range found {
			value := f.values[min(pick[f.key], len(f.values)-1)]
			if splitting && f.unquoted {
				value = split(value)
			}
			edits = append(edits, Edit{f.start, f.end, value})
		}
		return Splice(text, edits)
	}
	keys := map[string]int{}
	for _, f := range found {
		keys[f.key] = max(keys[f.key], len(f.values))
	}
	sortedKeys := slices.Sorted(maps.Keys(keys))
	var out []string
	seen := map[string]bool{}
	emit := func(pick map[string]int, splitting bool) {
		if len(out) >= maxResolved {
			return
		}
		copy := choose(pick, splitting)
		if !seen[copy] {
			seen[copy] = true
			out = append(out, copy)
		}
	}
	emit(map[string]int{}, false)
	if split != nil {
		emit(map[string]int{}, true)
	}
	last := map[string]int{}
	product, maxCount := 1, 1
	for _, key := range sortedKeys {
		n := keys[key]
		last[key] = n - 1
		if n > maxCount {
			maxCount = n
		}
		if product <= 16 {
			product *= n
		}
	}
	if maxCount > 1 {
		emit(last, false)
		if split != nil {
			emit(last, true)
		}
	}
	if product <= 16 {
		pick := map[string]int{}
		var walk func(idx int)
		walk = func(idx int) {
			if len(out) >= maxResolved {
				return
			}
			if idx == len(sortedKeys) {
				emit(pick, false)
				return
			}
			key := sortedKeys[idx]
			for k := 0; k < keys[key]; k++ {
				pick[key] = k
				walk(idx + 1)
			}
		}
		walk(0)
	} else {
		for k := 1; k < maxCount-1 && len(out) < maxResolved; k++ {
			diag := make(map[string]int, len(sortedKeys))
			for _, key := range sortedKeys {
				diag[key] = min(k, keys[key]-1)
			}
			emit(diag, false)
		}
		for _, key := range sortedKeys {
			for k := 1; k < keys[key] && len(out) < maxResolved; k++ {
				emit(map[string]int{key: k}, false)
			}
			for k := 0; k < keys[key]-1 && len(out) < maxResolved; k++ {
				alt := maps.Clone(last)
				alt[key] = k
				emit(alt, false)
			}
		}
	}
	return out
}

// substituteCommands returns text with every literal command substitution outside single quotes replaced by its output (partial words,
// concatenated substitutions, quoted substitutions, and arguments included), matching the exact substitutions Expands treats as decided.
func (l Lexer) substituteCommands(text string) (string, bool) {
	var edits []Edit
	for st := range l.Scan(text, 0, -1, Options{Unquoted: true, Quoted: true}) {
		if st.Kind != Subst || st.Quote == '\'' || st.J <= st.I {
			continue
		}
		var inner string
		if text[st.I] == '`' {
			if st.J <= st.I+1 {
				continue
			}
			inner = text[st.I+1 : st.J-1]
		} else {
			if st.J <= st.I+2 {
				continue
			}
			inner = text[st.I+2 : st.J-1]
		}
		produced := l.output(inner, 0, 0)
		if !produced.Known {
			continue
		}
		value := strings.TrimRight(produced.Text, "\n")
		if st.Quote == '"' {
			value = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value)
		}
		edits = append(edits, Edit{st.I, st.J, value})
	}
	if len(edits) == 0 {
		return "", false
	}
	return Splice(text, edits), true
}

// splitter builds a replacer turning non-whitespace characters from assigned IFS values into spaces to emulate shell word splitting,
// returning nil if IFS is unset or contains only whitespace.
func splitter(values []string) func(string) string {
	var separators []string
	for _, value := range values {
		for _, r := range value {
			if r != ' ' && r != '\t' && r != '\n' && !slices.Contains(separators, string(r)) {
				separators = append(separators, string(r), " ")
			}
		}
	}
	if len(separators) == 0 {
		return nil
	}
	return strings.NewReplacer(separators...).Replace
}

// callBody returns a function body with the call's arguments in place of $1 to $9, ${1} to ${9}, $@, "$@", $* and $#, each argument
// quoted for the shell ("$1" becomes the first argument as one quoted word).
func callBody(body string, args []string) string {
	quoted := Join(args...)
	pairs := []string{`"$@"`, quoted, `"${@}"`, quoted}
	for n := 1; n <= 9; n++ {
		arg := ""
		if n <= len(args) {
			arg = Join(args[n-1])
		}
		pairs = append(pairs, `"$`+strconv.Itoa(n)+`"`, arg, `"${`+strconv.Itoa(n)+`}"`, arg)
	}
	body = strings.NewReplacer(pairs...).Replace(body)
	return reference.ReplaceAllStringFunc(body, func(ref string) string {
		m := reference.FindStringSubmatch(ref)
		switch special := m[3]; {
		case special == "@" || special == "*":
			return quoted
		case special == "#":
			return strconv.Itoa(len(args))
		case special >= "1" && special <= "9":
			n := int(special[0] - '0')
			if n <= len(args) {
				return Join(args[n-1])
			}
			return ""
		}
		return ref
	})
}
