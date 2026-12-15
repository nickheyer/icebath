package shell

import (
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Carried is the shell state a command starts with that its line does not show: what the session's earlier commands left in the shell,
// which the shell restores before it runs the command. Every floor reads it as set before the line starts.
type Carried struct {
	// Assigned variables mapped to their values
	Variables map[string]string
	// Defined aliases mapped to their expansion text
	Aliases map[string]string
	// Defined functions, each marked as defined prior to the command line (At == -1)
	Functions []Function
	// Variables with values the reader cannot statically resolve (arrays, runtime-computed expressions, unknown variable references)
	Opaque map[string]bool
	// Non-definition statements executed while restoring shell state, or ""
	Statements string
	// True on nested copies where outer scanning already inspected Statements
	nested bool
}

// Reasons a command cannot be fully inspected due to carried shell state.
const (
	unreadCarried      = "commands in saved shell state from earlier commands that run before this one"
	unreadPreload      = "a library preloaded into the command"
	unreadOptionCode   = "code loaded through a runtime option variable"
	unreadOpaque       = "a variable with a value that cannot be analyzed"
	unreadParameter    = "a runtime variable expansion that cannot be resolved"
	unreadCommandValue = "a variable holding a command determined at runtime"
)

// Matches a shell function header at the start of text (name () or function name up to the opening brace or parenthesis).
var definitionAt = regexp.MustCompile(`\A(?:function[ \t]+([A-Za-z_][A-Za-z0-9_.:-]*)(?:[ \t]*\(\s*\))?|` +
	`([A-Za-z_][A-Za-z0-9_.:-]*)[ \t]*\(\s*\))\s*[{(]`)

// Matches a variable name.
var variableName = regexp.MustCompile(`\A[A-Za-z_][A-Za-z0-9_]*\z`)

// Matches a decimal integer, the value export -p prints for a variable with the integer attribute.
var integerValue = regexp.MustCompile(`\A[+-]?[0-9]+\z`)

// ReadCarried parses saved session shell state sourced before each command (export -p output, function and alias definitions, and restore
// options), returning nil when text is empty. Non-definition statements, arithmetic assignments, redirections, and ambiguous function bodies
// are preserved in Statements so approval floors inspect them as pre-command code. Oversized state exceeding the budget is kept intact in Statements.
func ReadCarried(text string) *Carried {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	text = ExpandANSIC(text)
	c := &Carried{Variables: map[string]string{}, Aliases: map[string]string{}, Opaque: map[string]bool{}}
	l := New(text)
	if l.Run(func() { c.read(l, text) }) != nil {
		return &Carried{Variables: map[string]string{}, Aliases: map[string]string{}, Opaque: map[string]bool{}, Statements: text}
	}
	return c
}

// read parses every statement in state text into c in order.
func (c *Carried) read(l Lexer, text string) {
	limits := map[int]int{}
	var starts []int
	for region := range l.regions(text) {
		if _, seen := limits[region[0]]; !seen {
			starts = append(starts, region[0])
		}
		limits[region[0]] = region[1]
	}
	slices.Sort(starts)
	var statements []string
	refs := map[string]string{}
	// Ending offset after the last parsed function definition or array assignment, skipping inner commands as standalone state statements.
	until := 0
	for _, start := range starts {
		if start < until {
			continue
		}
		if end, body, exact, ok := c.definition(l, text, start, starts); ok {
			until = end
			if !exact {
				// The shell may terminate the function body earlier than the reader and execute the remainder while restoring state.
				statements = append(statements, body)
			}
			continue
		}
		if !c.statement(l, text, start, limits[start], refs, &until) {
			statements = append(statements, l.CommandAt(text, start))
		}
	}
	for name, target := range refs {
		if value, ok := c.Variables[target]; ok && !c.Opaque[target] {
			c.Variables[name] = value
			continue
		}
		delete(c.Variables, name)
		c.Opaque[name] = true
	}
	c.Statements = strings.Join(slices.DeleteFunc(statements, func(s string) bool { return strings.TrimSpace(s) == "" }), "\n")
}

// definition reads the function defined at start, returning the end of its definition, its body, whether the shell ends the body
// where the reader does (exact), and whether a definition starts there.
func (c *Carried) definition(l Lexer, text string, start int, starts []int) (end int, body string, exact, ok bool) {
	m := definitionAt.FindStringSubmatchIndex(text[start:])
	if m == nil {
		return 0, "", false, false
	}
	name := ""
	switch {
	case m[2] >= 0:
		name = text[start+m[2] : start+m[3]]
	case m[4] >= 0:
		name = text[start+m[4] : start+m[5]]
	}
	open := start + m[1] - 1
	closing := Closing(text, open)
	if name == "" || closing < 0 {
		return 0, "", false, false
	}
	body = text[open+1 : closing]
	c.Functions = append(c.Functions, Function{Name: name, Body: body, At: -1, Subshell: text[open] == '('})
	return closing + 1, body, text[open] == '{' && l.closes(text, open, closing, starts), true
}

// closes reports whether the shell closes the brace group opening at open at offset end: the '}' at end must start a command and no earlier
// command-starting '}' may close the group first. starts contains sorted command start offsets in text.
func (l Lexer) closes(text string, open, end int, starts []int) bool {
	before := strings.TrimRight(text[open+1:end], " \t")
	if before == "" || !strings.ContainsRune(";\n&", rune(before[len(before)-1])) {
		return false
	}
	depth := 0
	for i := sort.SearchInts(starts, open+1); i < len(starts) && starts[i] < end; i++ {
		switch _, _, word := l.ReadWord(text[:end], starts[i]); word {
		case "{":
			depth++
		case "}":
			if depth--; depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

// statement parses a pure definition statement (variables, aliases, or restore options) at start into c and reports whether it was purely
// declarative. Non-declarative statements are left for the caller to inspect as commands, and until advances past parsed array literals.
func (c *Carried) statement(l Lexer, text string, start, limit int, refs map[string]string, until *int) bool {
	words, ok := l.Words(text[:limit], start)
	args := Arguments(words)
	switch {
	case !ok || len(args) != len(words):
		// An unclosed quote, or a redirection, which the shell carries out as it restores the state.
		return false
	case len(args) == 0:
		return true
	}
	k := 0
	for ; k < len(args) && Assigns(args[k].Raw); k++ {
		if !c.assign(l, text, args[k], "", refs, until) {
			return false
		}
	}
	if k == len(args) {
		return true
	}
	if k > 0 {
		// NAME=VALUE in front of a command runs the command.
		return false
	}
	command, operands := args[0].Value, args[1:]
	switch {
	case Declarer(command):
		flags := ""
		for _, w := range operands {
			switch {
			case strings.HasPrefix(w.Value, "-") || strings.HasPrefix(w.Value, "+"):
				if strings.HasPrefix(w.Value, "-") {
					flags += w.Value[1:]
				}
			case Assigns(w.Value):
				if !c.assign(l, text, w, flags, refs, until) {
					return false
				}
			case w.Value == "" || strings.ContainsAny(w.Value, "=$`"):
				return false
			}
		}
		return true
	case command == "alias":
		for _, w := range operands {
			name, value, ok := strings.Cut(w.Value, "=")
			switch {
			case w.Value == "-p":
			case !ok || name == "" || strings.HasPrefix(name, "-"):
				return false
			default:
				c.Aliases[name] = value
			}
		}
		return true
	case command == "shopt" && len(operands) == 2 && operands[0].Value == "-s" && operands[1].Value == "expand_aliases",
		command == "set" && len(operands) == 1 && (operands[0].Value == "+e" || operands[0].Value == "+u"):
		return true
	}
	return false
}

// assign records one NAME=VALUE assignment into c under declare flags and reports whether it is a pure assignment. Values containing
// expansions stay opaque because the shell evaluates them at restore time, and embedded substitutions are inspected separately by the caller.
// Array literals (NAME=(...)) stay opaque and advance past their elements.
func (c *Carried) assign(l Lexer, text string, w Word, flags string, refs map[string]string, until *int) bool {
	name, value, _ := strings.Cut(w.Value, "=")
	_, raw, _ := strings.Cut(w.Raw, "=")
	if !variableName.MatchString(name) {
		// NAME[subscript]=VALUE evaluates the subscript.
		return false
	}
	if raw == "" && w.End < len(text) && text[w.End] == '(' {
		end := Closing(text, w.End)
		if end < 0 {
			return false
		}
		line := text[end+1:]
		if n := strings.IndexByte(line, '\n'); n >= 0 {
			line = line[:n]
		}
		if strings.TrimSpace(line) != "" {
			return false
		}
		delete(c.Variables, name)
		c.Opaque[name] = true
		// Keep array assignments that hold expansions or command/process substitutions in Statements so inner commands are scanned.
		inner := text[w.End+1 : end]
		if l.expandsAt(inner) || strings.Contains(inner, "<(") || strings.Contains(inner, ">(") {
			return false
		}
		*until = max(*until, end+1)
		return true
	}
	switch {
	case strings.ContainsRune(flags, 'i') && !integerValue.MatchString(value):
		// The shell evaluates the value as arithmetic, which can run a command through an array subscript.
		return false
	case l.expandsAt(raw):
		delete(c.Variables, name)
		c.Opaque[name] = true
		return true
	case strings.ContainsRune(flags, 'n'):
		refs[name] = value
		return true
	}
	delete(c.Opaque, name)
	c.Variables[name] = value
	return true
}

// expandsAt reports whether a raw value contains an unescaped '$' or '`' outside single quotes that the shell expands on assignment.
func (l Lexer) expandsAt(raw string) bool {
	for st := range l.Scan(raw, 0, -1, Options{}) {
		if st.Kind == Char && st.Quote != '\'' && (raw[st.I] == '$' || raw[st.I] == '`') {
			return true
		}
	}
	return false
}

// size returns the runes of everything in c a reading may read.
func (c *Carried) size() int {
	if c == nil {
		return 0
	}
	n := utf8.RuneCountInString(c.Statements)
	for _, value := range c.Variables {
		n += utf8.RuneCountInString(value)
	}
	for _, value := range c.Aliases {
		n += utf8.RuneCountInString(value)
	}
	for _, f := range c.Functions {
		n += utf8.RuneCountInString(f.Body)
	}
	return n
}

// Nested returns c for a reading inside one that already read what c runs: the same definitions, without the statements and the
// programs its variables make the command run, which the outer reading read once. A nil c stays nil.
func (c *Carried) Nested() *Carried {
	if c == nil || c.nested {
		return c
	}
	nested := *c
	nested.Statements, nested.nested = "", true
	return &nested
}

// Variable returns the value assigned to name in c and whether it is present (always "", false when c is nil).
func (c *Carried) Variable(name string) (string, bool) {
	if c == nil {
		return "", false
	}
	value, ok := c.Variables[name]
	return value, ok
}

// Exported returns the variable map assigned in c, or nil when c is nil.
func (c *Carried) Exported() map[string]string {
	if c == nil {
		return nil
	}
	return c.Variables
}

// Startup returns the startup files the carried state has a shell source as it starts, which every shell the command starts reads:
// BASH_ENV for bash and ENV for sh, dash and ksh.
func (c *Carried) Startup() []string {
	var out []string
	for _, name := range []string{"BASH_ENV", "ENV"} {
		if value, _ := c.Variable(name); strings.TrimSpace(value) != "" {
			out = append(out, value)
		}
	}
	return out
}

// Environment variables that configure commands executed by later tools (pagers, editors, ssh transports, prompt hooks, input filters).
var commandVariables = strs.Set("PAGER", "MANPAGER", "GIT_PAGER", "EDITOR", "VISUAL", "GIT_EDITOR", "SUDO_EDITOR", "GIT_SSH_COMMAND",
	"GIT_SSH", "GIT_ASKPASS", "SSH_ASKPASS", "SUDO_ASKPASS", "GIT_EXTERNAL_DIFF", "GIT_PROXY_COMMAND", "PROMPT_COMMAND", "PS0", "PS4",
	"LESSOPEN", "LESSCLOSE", "BROWSER", "RSYNC_RSH", "CVS_RSH", "FCEDIT")

// Variables that load a library into every program the command starts, which no reader can see.
var preloadVariables = strs.Set("LD_PRELOAD", "LD_AUDIT", "DYLD_INSERT_LIBRARIES")

// ProgramVariable reports whether setting a variable can trigger code execution (command hooks, git settings, preloaded libraries, or
// runtime option flags).
func ProgramVariable(name string) bool {
	return commandVariables[name] || preloadVariables[name] || name == "NODE_OPTIONS" || name == "PERL5OPT" ||
		name == "GIT_CONFIG_PARAMETERS" || strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_")
}

// VariablePrograms extracts commands triggered by setting name to value: direct command variables (PAGER=, GIT_SSH_COMMAND=, PROMPT_COMMAND=,
// stripping leading '|' on input filters) and git environment config (GIT_CONFIG_PARAMETERS or GIT_CONFIG_KEY_n paired with lookup).
// Preloaded libraries and inline runtime option code (NODE_OPTIONS --import/--require data: URLs, PERL5OPT -M) mark the scan incomplete.
func (l Lexer) VariablePrograms(name, value string, lookup func(string) string) []string {
	switch {
	case preloadVariables[name]:
		if value != "" {
			l.Unread(unreadPreload)
		}
	case commandVariables[name]:
		if code := strings.TrimLeft(strings.TrimSpace(value), "| "); code != "" {
			return []string{code}
		}
	case name == "NODE_OPTIONS" && nodeLoadsCode(value), name == "PERL5OPT" && perlLoadsCode(value):
		l.Unread(unreadOptionCode)
	case name == "GIT_CONFIG_PARAMETERS":
		var out []string
		words, err := strs.Shell(value)
		if err != nil {
			l.Unread(unreadCommandValue)
		}
		for _, word := range words {
			key, setting, _ := strings.Cut(word, "=")
			if command, ok := GitCommand(key, setting); ok && strings.TrimSpace(command) != "" {
				out = append(out, command)
			}
		}
		return out
	case strings.HasPrefix(name, "GIT_CONFIG_KEY_"):
		setting := lookup("GIT_CONFIG_VALUE_" + strings.TrimPrefix(name, "GIT_CONFIG_KEY_"))
		if command, ok := GitCommand(value, setting); ok && strings.TrimSpace(command) != "" {
			return []string{command}
		}
	}
	return nil
}

// AssignsProgram marks the scan incomplete when a statement assigns a ProgramVariable dynamically (non-literal command substitution,
// input-reading builtins like read/mapfile/readarray/printf -v/getopts, or namerefs via declare -n). name is the command word and operands
// are its arguments.
func (l Lexer) AssignsProgram(name string, operands []Word) {
	switch lowerName(name) {
	case "read", "mapfile", "readarray", "printf", "getopts":
		for _, w := range operands {
			if ProgramVariable(strings.TrimPrefix(w.Value, "-v")) {
				l.Unread(unreadCommandValue)
				return
			}
		}
	default:
		if !Declarer(name) {
			return
		}
		reference := false
		for _, w := range operands {
			if strings.HasPrefix(w.Value, "-") && strings.ContainsRune(w.Value, 'n') {
				reference = true
			}
			if _, target, ok := strings.Cut(w.Value, "="); ok && reference && ProgramVariable(target) {
				l.Unread(unreadCommandValue)
				return
			}
		}
	}
}

// nodeLoadsCode reports whether a NODE_OPTIONS value loads a module given inline as a data: URL.
func nodeLoadsCode(value string) bool {
	words, err := strs.Shell(value)
	if err != nil {
		return strings.Contains(strings.ToLower(value), "data:")
	}
	for i, word := range words {
		option, given, has := strings.Cut(word, "=")
		switch option {
		case "--import", "--require", "-r", "--loader", "--experimental-loader":
			if !has && i+1 < len(words) {
				given = words[i+1]
			}
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(given)), "data:") {
				return true
			}
		}
	}
	return false
}

// perlLoadsCode reports whether a PERL5OPT value executes code via -M or -m (which perl evaluates as a use statement).
func perlLoadsCode(value string) bool {
	words, err := strs.Shell(value)
	if err != nil {
		return true
	}
	for i, word := range words {
		if !strings.HasPrefix(word, "-M") && !strings.HasPrefix(word, "-m") {
			continue
		}
		module := word[2:]
		if module == "" && i+1 < len(words) {
			module = words[i+1]
		}
		if strings.ContainsAny(module, "; \t\n(){}'\"$@`") {
			return true
		}
	}
	return false
}

// Builtins and keywords that neither launch external programs nor read command-configuring variables, so carried state cannot alter them.
var inertWords = strs.Set("unset", "export", "declare", "typeset", "readonly", "local", "cd", "pwd", "echo", "printf", "true", "false",
	":", "alias", "unalias", "test", "[", "[[", "]]", "type", "hash", "umask", "shift", "return", "exit", "break", "continue", "wait", "jobs",
	"if", "then", "else", "elif", "fi", "do", "done", "while", "until", "for", "in", "case", "esac", "{", "}", "!")

// RunsProgram reports whether text executes anything beyond pure non-spawning builtins (external programs, functions, eval/source, or
// spawning builtins).
func (l Lexer) RunsProgram(text string) bool {
	for ws := range l.CommandWords(text) {
		if !inertWords[lowerName(l.Deobfuscate(ws.Word))] {
			return true
		}
	}
	return false
}

// Declarer reports whether name is a builtin that sets variables from NAME=VALUE operands (export, declare, typeset, local, readonly).
func Declarer(name string) bool {
	return declarers[lowerName(name)]
}

// Computed reports whether word contains a non-literal command substitution outside single quotes evaluated at runtime.
func (l Lexer) Computed(word string) bool {
	for st := range l.Scan(word, 0, -1, Options{Unquoted: true, Quoted: true}) {
		if st.Kind != Subst || st.Quote == '\'' || st.J < 0 {
			continue
		}
		inner := word[st.I+1 : st.J-1]
		if word[st.I] != '`' {
			inner = word[st.I+2 : st.J-1]
		}
		if !l.output(inner, 0, 0).Known {
			return true
		}
	}
	return false
}

// CarriedCommands returns what carriedCommands does, for a reader that walks a command without its resolved readings.
func (l Lexer) CarriedCommands(text string) []string {
	return l.carriedCommands(text)
}

// carriedCommands returns (once per detection call) pre-command statements restored from carried state plus commands triggered by carried
// variables when text runs external programs. Nested scans and pure-builtin commands skip variable-triggered commands.
func (l Lexer) carriedCommands(text string) []string {
	c := l.c
	if c == nil || c.nested || l.b != nil && l.b.carriedRead {
		return nil
	}
	if l.b != nil {
		l.b.carriedRead = true
	}
	var out []string
	if c.Statements != "" {
		out = append(out, c.Statements)
	}
	if !l.RunsProgram(text) {
		return out
	}
	lookup := func(name string) string { return c.Variables[name] }
	var programs []string
	for _, name := range slices.Sorted(maps.Keys(c.Variables)) {
		// A library preloaded by an earlier call is already present in the environment (similar to an executable on disk) and cannot be
		// inspected statically. Only setting the preload variable in a command is marked incomplete.
		if preloadVariables[name] {
			continue
		}
		for _, program := range l.VariablePrograms(name, c.Variables[name], lookup) {
			if !slices.Contains(programs, program) {
				programs = append(programs, program)
			}
		}
	}
	if len(programs) > 0 {
		out = append(out, strings.Join(programs, "\n"))
	}
	// bash runs command_not_found_handle for a command word it finds nowhere, which the reader cannot rule out for any program.
	for _, f := range c.Functions {
		if f.Name == "command_not_found_handle" {
			out = append(out, callBody(f.Body, nil))
		}
	}
	return out
}

// opaque reports whether the carried state holds name in a form the reader does not take apart.
func (l Lexer) opaque(name string) bool {
	return l.c != nil && l.c.Opaque[name]
}

// leadingName returns the variable name text starts with, or "".
func leadingName(text string) string {
	n := 0
	for n < len(text) && (text[n] == '_' || text[n] >= 'A' && text[n] <= 'Z' || text[n] >= 'a' && text[n] <= 'z' ||
		n > 0 && text[n] >= '0' && text[n] <= '9') {
		n++
	}
	return text[:n]
}
