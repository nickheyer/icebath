package detect

import (
	"iter"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Interpreter names by family
var interpreters = []struct {
	family string
	re     *regexp.Regexp
}{
	{"python", regexp.MustCompile(`\A(?:py(?:\.exe)?|python[23]?(?:\.\p{Nd}+)*(?:\.exe)?)\z`)},
	{"node", regexp.MustCompile(`\A(?:node(?:js)?(?:\.exe)?)\z`)},
	{"perl", regexp.MustCompile(`\A(?:perl[0-9]*(?:\.\p{Nd}+)*(?:\.exe)?)\z`)},
	{"ruby", regexp.MustCompile(`\A(?:ruby[0-9.]*(?:\.exe)?)\z`)},
	{"php", regexp.MustCompile(`\A(?:php(?:\.exe)?)\z`)},
	{"powershell", regexp.MustCompile(`\A(?:powershell(?:\.exe)?|pwsh(?:\.exe)?)\z`)},
	{"bun", regexp.MustCompile(`\A(?:bun(?:\.exe)?)\z`)},
	{"deno", regexp.MustCompile(`\A(?:deno(?:\.exe)?)\z`)},
	{"lua", regexp.MustCompile(`\A(?:lua(?:jit)?[0-9.-]*(?:\.exe)?)\z`)},
}

// Flags of read-only tools that execute another program.
var programFlags = map[string]map[string]bool{
	"sort": strs.Set("--compress-program"), "rg": strs.Set("--pre", "--hostname-bin"), "ag": strs.Set("--pager"), "man": strs.Set("--pager", "--html", "-P", "-H"),
}

// Long options of read-only tools that take an argument so the following token is treated as data.
var programLongArgOptions = map[string]map[string]bool{
	"rg": strs.Set("--after-context", "--before-context", "--color", "--colors", "--context", "--context-separator", "--dfa-size-limit", "--encoding",
		"--engine", "--field-context-separator", "--field-match-separator", "--file", "--generate", "--glob", "--hostname-bin",
		"--hyperlink-format", "--iglob", "--ignore-file", "--max-columns", "--max-count", "--max-depth", "--max-filesize", "--path-separator",
		"--pre", "--pre-glob", "--regex-size-limit", "--regexp", "--replace", "--sort", "--sortr", "--threads", "--type", "--type-add",
		"--type-clear", "--type-not"),
	"sort": strs.Set("--batch-size", "--buffer-size", "--compress-program", "--field-separator", "--files0-from", "--key", "--output", "--parallel",
		"--random-source", "--sort", "--temporary-directory"),
	"man": strs.Set("--config-file", "--encoding", "--extension", "--locale", "--manpath", "--pager", "--preprocessor", "--prompt", "--recode",
		"--sections", "--systems"),
	"ag": strs.Set("--ackmate-dir-filter", "--color-line-number", "--color-match", "--color-path", "--depth", "--filename-pattern",
		"--file-search-regex", "--ignore", "--ignore-dir", "--max-count", "--pager", "--path-to-ignore", "--width", "--workers"),
}

// Short option letters of read-only tools that take an argument.
var programShortArgLetters = map[string]string{"rg": "efEmjgdtTABCMr", "sort": "koStT", "man": "CRLmMSserEPp", "ag": "gGmpW"}

// Commands besides the shells that execute shell code passed as arguments.
var carriers = strs.Set("eval", "source", ".")

// Maximum eval nesting depth scanned before failing closed.
const maxEvalNesting = 8

// interpreterFamily returns the interpreter family for word, or empty if unrecognized.
func interpreterFamily(word string) string {
	name := pythonLowerName(shell.Base(word))
	for _, entry := range interpreters {
		if entry.re.MatchString(name) {
			return entry.family
		}
	}
	return ""
}

// execFlag returns the inline code-execution flag for fam in args, or empty if none is present. Options are read the way getopt reads
// them: a cluster of short letters ends at the first letter taking a value, which takes the next word when it closes its word, and the
// scan stops at the first operand. name is the executable's lowercased base name, which picks the PowerShell switch table.
func execFlag(fam, name string, args []string) string {
	if fam == "powershell" {
		for _, run := range shell.PowerShellRuns(name, args) {
			if run.Kind != "" {
				return "-" + run.Kind
			}
		}
		return ""
	}
	spec := shell.Interpreter(fam)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-" || !strings.HasPrefix(arg, "-") {
			// Deno accepts inline code via a bare eval subcommand after global options.
			if fam == "deno" && pythonLowerName(arg) == "eval" {
				return "eval"
			}
			return ""
		}
		if option, long := strings.CutPrefix(arg, "--"); long {
			opt, _, equals := strings.Cut(option, "=")
			if slices.Contains(spec.CodeLong, opt) {
				return "--" + opt
			}
			if slices.Contains(spec.ValuedLong, opt) && !equals {
				i++
			}
			continue
		}
		for k := 1; k < len(arg); k = shell.AttachedEnd(fam, arg, k) {
			if strings.IndexByte(spec.CodeShort, arg[k]) >= 0 {
				return "-" + arg[k:k+1]
			}
			if strings.IndexByte(spec.ValuedShort, arg[k]) >= 0 {
				if k == len(arg)-1 {
					i++
				}
				break
			}
		}
	}
	return ""
}

// programFlag checks read-only tools for options that invoke another program and returns the flag and program name.
func programFlag(tool string, args []string) (string, string, bool) {
	flags := programFlags[tool]
	for i := 0; i < len(args); {
		arg := args[i]
		if arg == "--" {
			break
		}
		option, payload, has := strings.Cut(arg, "=")
		matched := ""
		if flags[option] {
			matched = option
		}
		if tool == "man" && (strings.HasPrefix(arg, "-P") || strings.HasPrefix(arg, "-H")) && utf8.RuneCountInString(arg) > 2 {
			matched, payload, has = arg[:2], arg[2:], true
		}
		switch {
		case matched != "":
			if !has && i+1 < len(args) {
				payload, has = args[i+1], true
			}
			// Execute options consume their target even if it begins with a dash.
			if payload != "" {
				return matched, payload, true
			}
			if has && !strings.Contains(arg, "=") {
				i += 2
			} else {
				i++
			}
		case programLongArgOptions[tool][option] && !has:
			i += 2
		case strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && utf8.RuneCountInString(arg) > 1:
			// In a short cluster, the first valued letter consumes the remainder of the token or the next token if last.
			owner, k := -1, 1
			for _, letter := range arg[1:] {
				if strings.ContainsRune(programShortArgLetters[tool], letter) {
					owner = k
					break
				}
				k++
			}
			if owner == utf8.RuneCountInString(arg)-1 {
				i += 2
			} else {
				i++
			}
		default:
			i++
		}
	}
	return "", "", false
}

// finding describes an inline execution vector and its optional payload. A finding without a description only carries an extracted payload
// for rule inspection and does not trigger an approval prompt on its own.
type finding struct {
	description string
	payload     string
	has         bool
	// remote reports that the payload runs on another machine or in a container.
	remote bool
}

// Reasons a construct in command position cannot be read, which mark the scan incomplete.
const (
	unreadStdin    = "a program read from standard input that cannot be inspected"
	unreadEval     = "eval, source, or trap running dynamic text"
	unreadExec     = "exec, command, or builtin with a dynamic command name"
	unreadGlob     = "a glob pattern in command position"
	unreadSubst    = "a program read from a process substitution that cannot be inspected"
	unreadEncoded  = "an encoded PowerShell command that failed to decode"
	unreadValue    = "a variable holding a command determined at runtime"
	descriptionExe = "script execution via -e/-c flag"
)

// env options that take the next word as their value.
var envValued = strs.Set("-u", "--unset", "-C", "--chdir", "-S", "--split-string")

// Commands that run their text operand as shell code in the current shell, and PowerShell commands that run code given as text.
var (
	evalCommands       = strs.Set("eval", "source", ".", "trap")
	powershellCarriers = strs.Set("iex", "invoke-expression", "invoke-command", "icm", "start-process", "saps", "start-job", "sajb")
)

// execFindings lazily yields inline execution findings (interpreter flags, heredocs, shell -c, and tool exec flags) along with indirect
// programs executed by command: shell strings, stdin programs, interpreter inline code and spawned commands, encoded or carried PowerShell,
// cmd /c, xargs items, stdin makefiles, variable-held commands, and dynamic command words. Unreadable constructs mark l incomplete.
// Results are memoized per text within a detection call.
func execFindings(l shell.Lexer, command string) iter.Seq[finding] {
	return func(yield func(finding) bool) {
		found := l.Memo("findings", command, func() any {
			var out []finding
			keep := func(f finding) bool {
				out = append(out, f)
				return true
			}
			variables, _ := l.Assigned(command)
			for region := range l.Regions(command) {
				assignedPrograms(l, command, region, keep)
			}
			for ws := range l.CommandWords(command) {
				readCommand(l, command, ws, variables, keep)
			}
			return out
		}).([]finding)
		for _, f := range found {
			if !yield(f) {
				return
			}
		}
	}
}

// assignedPrograms yields commands triggered by variable assignments in region (PAGER=, GIT_SSH_COMMAND=, LESSOPEN=, PROMPT_COMMAND=,
// and GIT_CONFIG_* via shell.VariablePrograms) whether set inline, standalone, via declaring builtins (export, declare, typeset, readonly,
// local), or via env. Dynamic assignments (non-literal substitutions, read, printf -v, mapfile, declare -n), preloaded libraries, and
// runtime option variables mark the scan incomplete. Shell startup scripts (BASH_ENV=, ENV=) are checked by file-reading walks.
func assignedPrograms(l shell.Lexer, command string, region [2]int, yield func(finding) bool) bool {
	words, _ := l.Words(command[:region[1]], region[0])
	args := shell.Arguments(words)
	set := map[string]string{}
	var names []string
	assign := func(w shell.Word) {
		name, value, _ := strings.Cut(w.Value, "=")
		if !shell.ProgramVariable(name) {
			return
		}
		if _, raw, _ := strings.Cut(w.Raw, "="); l.Computed(raw) {
			l.Unread(unreadValue)
		}
		if _, ok := set[name]; !ok {
			names = append(names, name)
		}
		set[name] = value
	}
	k := 0
	for ; k < len(args) && shell.Assignment(args[k].Raw); k++ {
		assign(args[k])
	}
	if k < len(args) {
		name, operands := args[k].Value, args[k+1:]
		l.AssignsProgram(name, operands)
		switch base := strings.ToLower(shell.Base(name)); {
		case shell.Declarer(base):
			for _, w := range operands {
				if shell.Assigns(w.Value) {
					assign(w)
				}
			}
		case base == "env":
			valued := false
		options:
			for _, w := range operands {
				switch {
				case valued:
					valued = false
				case shell.Assigns(w.Value):
					assign(w)
				case envValued[w.Value]:
					valued = true
				case !strings.HasPrefix(w.Value, "-"):
					break options
				}
			}
		}
	}
	lookup := func(name string) string { return set[name] }
	for _, name := range names {
		for _, program := range l.VariablePrograms(name, set[name], lookup) {
			if l.Candidate() && !yield(finding{payload: program, has: true}) {
				return false
			}
		}
	}
	return true
}

// readCommand yields indirect findings and payloads executed by the command starting at ws (see execFindings).
func readCommand(l shell.Lexer, command string, ws shell.Span, variables map[string][]string, yield func(finding) bool) bool {
	if casePattern.MatchString(command[ws.End:max(ws.Limit, ws.End)]) && caseWord.MatchString(command[:ws.Start]) {
		// A standalone case pattern (*.go) or a|b)) is not a command.
		return true
	}
	executable := l.Deobfuscate(ws.Word)
	words, ok := l.SpanWords(command, ws)
	name := strings.TrimSuffix(pythonLowerName(shell.Base(executable)), ".exe")
	fam := interpreterFamily(executable)
	emit := func(f finding) bool {
		f.remote = f.remote || ws.Remote
		return yield(f)
	}
	payload := func(code string) bool {
		if strings.TrimSpace(code) == "" || !l.Candidate() {
			return true
		}
		return emit(finding{payload: code, has: true})
	}
	if !ok {
		if fam != "" || programFlags[name] != nil {
			return emit(finding{description: MalformedExec})
		}
		return true
	}
	tokens := shell.Values(words)
	if len(tokens) == 0 {
		return true
	}
	args := tokens[1:]
	arguments := shell.Arguments(words)
	switch {
	case runtimeWord(l, ws.Word, variables) && !namedProgram(l, ws.Word):
		// A command word only known at run time: the rest is read both as a shell's arguments and as a command a wrapper runs.
		if word := ws.Word; globWord(l, word) {
			l.Unread(unreadGlob)
		}
		for _, call := range l.Calls("sh", args) {
			if call.Command && call.Has && !payload(call.Code) {
				return false
			}
		}
		return payload(shell.Join(args...))
	case globWord(l, ws.Word):
		l.Unread(unreadGlob)
	}
	if spread, ok := l.BraceWords(ws.Word); ok {
		rest := ""
		if len(arguments) > 1 {
			rest = " " + command[arguments[1].Start:arguments[len(arguments)-1].End]
		}
		if !payload(shell.Join(spread...) + rest) {
			return false
		}
	}
	if evalCommands[name] || name == "exec" || name == "command" || name == "builtin" {
		if !readCarrier(l, command, ws, name, arguments, variables, payload) {
			return false
		}
	}
	if powershellCarriers[name] {
		carried, unknown := shell.PowerShellCarried(command[ws.Start:max(ws.Limit, ws.End)])
		if unknown != "" {
			l.Unread(unknown)
		}
		for _, code := range carried {
			if !payload(code) {
				return false
			}
		}
	}
	switch {
	case fam != "" && execFlag(fam, name, args) != "":
		f := finding{description: descriptionExe}
		if fam != "powershell" {
			if !emit(f) {
				return false
			}
			for _, code := range execCode(fam, args) {
				if !codePayloads(l, fam, code, payload) {
					return false
				}
			}
			return true
		}
		scripts, unknown := shell.PowerShellCode(name, args)
		if unknown != "" {
			l.Unread(unreadEncoded)
		}
		if len(scripts) == 0 && !emit(f) {
			return false
		}
		for _, script := range scripts {
			if !emit(finding{f.description, script, true, false}) {
				return false
			}
			if !codePayloads(l, fam, script, payload) {
				return false
			}
		}
		if powershellStdin(name, args) && !stdinProgram(l, command, ws, fam, payload) {
			return false
		}
	case fam != "" && slices.ContainsFunc(words, shell.Word.Heredoc):
		if !emit(finding{description: "script execution via heredoc"}) || !stdinProgram(l, command, ws, fam, payload) {
			return false
		}
	case fam != "" && fam != "powershell" && interpreterReadsStdin(fam, args):
		if !stdinProgram(l, command, ws, fam, payload) {
			return false
		}
	case shell.CmdName(name):
		lines := shell.CmdRuns(args)
		for _, line := range lines {
			if !emit(finding{descriptionExe, line, true, false}) {
				return false
			}
		}
	default:
		if _, ok := shell.ShellName(name); ok {
			if !readShell(l, command, ws, name, args, payload, emit) {
				return false
			}
		}
		if _, ok := shell.WrapperName(name); ok && !readFed(l, command, ws, name, args, payload) {
			return false
		}
		if programFlags[name] != nil {
			if option, program, ok := programFlag(name, args); ok &&
				!emit(finding{"arbitrary program execution via " + name + " " + option, program, true, false}) {
				return false
			}
		}
	}
	return true
}

// Matches the rest of a case pattern after its first word (alternatives after | and closing parenthesis) and the opening case keyword.
var (
	casePattern = regexp.MustCompile(`\A[ \t]*(?:\|[ \t]*[^\s|;&()<>]+[ \t]*)*\)`)
	caseWord    = regexp.MustCompile(`(?:^|[\s;&|(])case\s`)
)

// runtimeWord reports whether a command word relies on runtime expansion (environment variables or non-literal command substitutions),
// making the executable name unknown statically.
func runtimeWord(l shell.Lexer, word string, variables map[string][]string) bool {
	return strings.ContainsAny(word, "$`") && l.Expands(word, variables)
}

// namedProgram reports whether a command word containing expansions still fixes its executable basename: every expansion is double-quoted
// (preventing word splitting and globbing) and precedes the final '/'. For example, "$HOME/bin/tool" always invokes "tool".
func namedProgram(l shell.Lexer, word string) bool {
	slash, expanded, skip := -1, 0, 0
	for st := range l.Scan(word, 0, -1, shell.Options{Unquoted: true, Quoted: true}) {
		if st.I < skip {
			continue
		}
		c := word[st.I]
		switch {
		case st.Kind == shell.Char && c == '/':
			slash = st.I
		case st.Quote == '\'':
		case st.Kind == shell.Subst:
			if st.Quote != '"' {
				return false
			}
			expanded = st.J
		// A backtick left as a character opens a substitution that never closes.
		case st.Kind == shell.Char && c == '`':
			return false
		case st.Kind == shell.Char && c == '$' && st.I+1 < len(word):
			end := st.I + 1
			switch next := word[end]; {
			case next == '(':
				return false
			case next == '{':
				if end = shell.Closing(word, end); end < 0 {
					return false
				}
				end++
			case next == '_' || next >= 'A' && next <= 'Z' || next >= 'a' && next <= 'z':
				for end < len(word) && (word[end] == '_' || word[end] >= 'A' && word[end] <= 'Z' || word[end] >= 'a' && word[end] <= 'z' ||
					word[end] >= '0' && word[end] <= '9') {
					end++
				}
			case strings.IndexByte("0123456789@*#?$!-", next) >= 0:
				end++
			default:
				continue
			}
			if st.Quote != '"' {
				return false
			}
			expanded, skip = end, end
		}
	}
	return slash >= expanded && slash+1 < len(word) && strings.Trim(word[slash+1:], `"'`) != ""
}

// globWord reports whether a command word holds an unquoted glob the shell expands from the files it matches ([ and [[ are the test
// commands).
func globWord(l shell.Lexer, word string) bool {
	if word == "[" || word == "[[" || !strings.ContainsAny(word, "*?[") {
		return false
	}
	for st := range l.Scan(word, 0, -1, shell.Options{Unquoted: true, Quoted: true, Brace: true}) {
		if st.Kind == shell.Char && st.Quote == 0 && strings.IndexByte("*?[", word[st.I]) >= 0 {
			return true
		}
	}
	return false
}

// readShell yields every command string the shell at ws runs under each option grammar its name may follow, as a finding, and the
// program it reads on standard input or from a process substitution given as its script.
func readShell(l shell.Lexer, command string, ws shell.Span, name string, args []string, payload func(string) bool,
	emit func(finding) bool) bool {
	stdin := false
	for _, call := range l.Calls(name, args) {
		switch {
		case call.Command:
			if !emit(finding{"shell command via -c/-lc flag", call.Code, call.Has, false}) {
				return false
			}
		case call.ReadsStdin(args):
			stdin = true
		default:
			script, _ := call.Script(args)
			switch {
			case strings.HasPrefix(script, "<("):
				if in := l.Substituted(script); in.Known {
					if !payload(in.Text) {
						return false
					}
				} else {
					l.Unread(unreadSubst)
				}
			case script == "/dev/stdin" || script == "/proc/self/fd/0" || script == "/dev/fd/0":
				stdin = true
			}
		}
	}
	return !stdin || stdinProgram(l, command, ws, "", payload)
}

// stdinProgram yields the program read from standard input by ws when provided literally (here-string, here-document, or literal upstream
// pipeline output). Non-literal stdin marks the scan incomplete unless piped from a download command (already covered by remote-content).
// fam identifies the interpreter family so its spawned commands are also inspected, or "" for a shell.
func stdinProgram(l shell.Lexer, command string, ws shell.Span, fam string, payload func(string) bool) bool {
	in := l.Input(command, ws.Command)
	switch {
	case in.Known && fam == "":
		return payload(in.Text)
	case in.Known:
		return codePayloads(l, fam, in.Text, payload)
	case in.Fed && in.File == "":
		// Download-to-shell or download-to-interpreter pipes raise a dedicated remote-content finding so users, rules, and saved grants
		// decide them normally, while fail-closed guards still detect the uninspected payload.
		if first := l.Pipeline(command, ws.Command); first >= 0 && pipeRemoteToShell(l, command[first:max(ws.Limit, ws.End)]) {
			l.Covered(unreadStdin)
		} else {
			l.Unread(unreadStdin)
		}
	}
	return true
}

// codePayloads yields the commands inline interpreter code runs, and PowerShell code's carried code, marking the scan incomplete for one
// built at run time.
func codePayloads(l shell.Lexer, fam, code string, payload func(string) bool) bool {
	var commands []string
	unknown := ""
	if fam == "powershell" {
		commands, unknown = shell.PowerShellCarried(code)
	} else {
		commands, unknown = shell.CodeCommands(fam, code)
	}
	if unknown != "" {
		l.Unread(unknown)
	}
	for _, c := range commands {
		if !payload(c) {
			return false
		}
	}
	return true
}

// readCarrier reads eval, source, ., trap, exec, command and builtin: text the outer shell expands at run time marks the scan
// incomplete, and source or . of a process substitution or of standard input reads the program found there.
func readCarrier(l shell.Lexer, command string, ws shell.Span, name string, arguments []shell.Word, variables map[string][]string,
	payload func(string) bool) bool {
	operands := arguments[1:]
	switch name {
	case "eval":
		for _, w := range operands {
			if l.Expands(w.Raw, variables) {
				l.Unread(unreadEval)
				break
			}
		}
	case "trap":
		for _, run := range l.Runs("trap", shell.WordValues(operands)) {
			for _, w := range operands {
				if w.Value == run.Code && l.Expands(w.Raw, variables) {
					l.Unread(unreadEval)
				}
			}
		}
	case "source", ".":
		if len(operands) == 0 {
			return true
		}
		script := operands[0]
		switch {
		case strings.HasPrefix(script.Value, "<("):
			if in := l.Substituted(script.Value); in.Known {
				return payload(in.Text)
			}
			l.Unread(unreadSubst)
		case script.Value == "/dev/stdin" || script.Value == "/proc/self/fd/0" || script.Value == "/dev/fd/0" || script.Value == "-":
			return stdinProgram(l, command, ws, "", payload)
		case l.Expands(script.Raw, variables):
			l.Unread(unreadEval)
		}
	default:
		for _, run := range l.Runs(name, shell.WordValues(operands)) {
			if !run.Shell && run.At < len(operands) && l.Expands(operands[run.At].Raw, variables) {
				l.Unread(unreadExec)
			}
		}
	}
	return true
}

// readFed inspects how a wrapper uses stdin: xargs argument items (expanded when literal), stdin makefiles, sed e / awk system($0)
// commands, and vim Ex commands or keystrokes. Unknown items only mark the scan incomplete when they land in command position
// (xargs sh -c, xargs -I{} sh -c '{}'), not as operands to a known program. Indirect executions (shell.Run.Unknown) mark the scan
// incomplete unless fed literal stdin, which is inspected directly.
func readFed(l shell.Lexer, command string, ws shell.Span, name string, args []string, payload func(string) bool) bool {
	for _, run := range l.Runs(name, args) {
		if run.Unknown != "" && !run.Executes() {
			l.Unread(run.Unknown)
		}
		switch {
		case run.Executes():
			in := l.Input(command, ws.Command)
			switch {
			case in.Known:
				commands, unknown := run.Typed(in.Text)
				if unknown != "" {
					l.Unread(unknown)
				}
				for _, code := range commands {
					if !payload(code) {
						return false
					}
				}
			case run.Unknown != "":
				// sed and awk execute lines from a file, an unanalyzable pipeline stage, or the terminal rather than inline text.
				l.Unread(run.Unknown)
			case in.Fed && in.File == "":
				// vim reads a script file like any interpreter, and typed keys at a terminal. A stage the reader cannot follow is neither.
				l.Unread(unreadStdin)
			}
		case run.Feed == shell.FeedMakefile:
			in := l.Input(command, ws.Command)
			if !in.Known {
				if in.Fed && in.File == "" {
					l.Unread(unreadStdin)
				}
				continue
			}
			for _, recipe := range shell.MakeRecipes(in.Text) {
				if !payload(recipe) {
					return false
				}
			}
		case run.Feed == shell.FeedItems:
			in := l.Input(command, ws.Command)
			if in.Known {
				for _, argv := range run.Fed(args, in.Text) {
					if !payload(shell.Join(argv...)) {
						return false
					}
				}
				continue
			}
			if in.Fed && in.File == "" && itemsRunAsProgram(l, run, args) {
				l.Unread(unreadStdin)
			}
		}
	}
	return true
}

// Placeholder marking an xargs item with unknown text.
const itemMarker = "icebath-unknown-item"

// itemsRunAsProgram reports whether an xargs item lands in command position or inside a command string executed by the target command.
func itemsRunAsProgram(l shell.Lexer, run shell.Run, args []string) bool {
	vectors := run.Fed(args, itemMarker)
	if len(vectors) == 0 || len(vectors[0]) == 0 {
		return false
	}
	text := shell.Join(vectors[0]...)
	for ws := range l.CommandWords(text) {
		if strings.Contains(ws.Word, itemMarker) {
			return true
		}
	}
	for f := range execFindings(l, text) {
		if strings.Contains(f.payload, itemMarker) {
			return true
		}
	}
	return false
}

// execCode returns the inline code each exec flag of fam carries in args: the rest of a short cluster after the flag, the value after
// =, or the next word.
func execCode(fam string, args []string) []string {
	spec := shell.Interpreter(fam)
	var out []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-" || !strings.HasPrefix(arg, "-") {
			if fam == "deno" && pythonLowerName(arg) == "eval" && i+1 < len(args) {
				out = append(out, args[i+1])
			}
			return out
		}
		if option, long := strings.CutPrefix(arg, "--"); long {
			opt, value, equals := strings.Cut(option, "=")
			if slices.Contains(spec.CodeLong, opt) {
				if !equals && i+1 < len(args) {
					value, i = args[i+1], i+1
				}
				out = append(out, value)
			} else if slices.Contains(spec.ValuedLong, opt) && !equals {
				i++
			}
			continue
		}
		for k := 1; k < len(arg); k = shell.AttachedEnd(fam, arg, k) {
			if strings.IndexByte(spec.CodeShort, arg[k]) >= 0 {
				rest := arg[k+1:]
				value := rest
				if value == "" && i+1 < len(args) {
					value, i = args[i+1], i+1
				}
				out = append(out, value)
				// node and bun treat -pe and -ep as combined flags that read inline code from the next word.
				if (fam == "node" || fam == "bun") && rest != "" && strings.Trim(rest, spec.CodeShort) == "" && i+1 < len(args) {
					out = append(out, args[i+1])
					i++
				}
				break
			}
			if strings.IndexByte(spec.ValuedShort, arg[k]) >= 0 {
				if k == len(arg)-1 {
					i++
				}
				break
			}
		}
	}
	return out
}

// interpreterReadsStdin reports whether the interpreter of fam reads its program from standard input: no inline code flag and no
// script operand, or the operand -.
func interpreterReadsStdin(fam string, args []string) bool {
	spec := shell.Interpreter(fam)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-":
			return true
		case arg == "--":
			return i+1 >= len(args) || args[i+1] == "-"
		case !strings.HasPrefix(arg, "-"):
			return false
		case strings.HasPrefix(arg, "--"):
			if opt, _, equals := strings.Cut(arg[2:], "="); slices.Contains(spec.ValuedLong, opt) && !equals {
				i++
			}
		default:
			for k := 1; k < len(arg); k = shell.AttachedEnd(fam, arg, k) {
				if strings.IndexByte(spec.ValuedShort, arg[k]) >= 0 {
					if k == len(arg)-1 {
						i++
					}
					break
				}
			}
		}
	}
	return true
}

// powershellStdin reports whether PowerShell reads its commands from standard input: -Command - or -File -.
func powershellStdin(name string, args []string) bool {
	for _, run := range shell.PowerShellRuns(name, args) {
		if value := run.Value(args); (run.Kind == "command" || run.Kind == "file") && len(value) > 0 && value[0] == "-" {
			return true
		}
	}
	return false
}

// evalPayload joins eval arguments into a shell string, stripping an optional leading --.
func evalPayload(args []string) string {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	return strings.Join(args, " ")
}

// eachEval passes each eval invocation's payload to each until it returns false.
func eachEval(l shell.Lexer, command string, each func(code string) bool) {
	for ws := range l.CommandWords(command) {
		if pythonLowerName(shell.Base(l.Deobfuscate(ws.Word))) != "eval" {
			continue
		}
		words, ok := l.SpanWords(command, ws)
		tokens := shell.Values(words)
		if !ok || len(tokens) == 0 {
			continue
		}
		if code := evalPayload(tokens[1:]); code != "" && l.Candidate() && !each(code) {
			return
		}
	}
}

// payload pairs extracted code with its eval nesting depth.
type payload struct {
	text  string
	depth int
}

// nestedPayloads collects all program-flag and eval payloads from source, appending unread deep-eval sources to capped.
func nestedPayloads(l shell.Lexer, source string, depth int, capped *[]string) []payload {
	return slices.Collect(nestedPayloadSeq(l, source, depth, capped))
}

// nestedPayloadSeq lazily yields nested payloads from source and records overflow to capped only when fully consumed.
func nestedPayloadSeq(l shell.Lexer, source string, depth int, capped *[]string) iter.Seq[payload] {
	return func(yield func(payload) bool) {
		for f := range execFindings(l, source) {
			if f.has && f.payload != "" && !yield(payload{f.payload, depth}) {
				return
			}
		}
		switch {
		case depth < maxEvalNesting:
			eachEval(l, source, func(code string) bool { return yield(payload{code, depth + 1}) })
		case capped != nil:
			held := false
			eachEval(l, source, func(string) bool {
				held = true
				return false
			})
			if held {
				*capped = append(*capped, source)
			}
		}
	}
}

// hasCarrier reports whether command contains a command-position carrier that executes quoted text.
func hasCarrier(l shell.Lexer, command string) bool {
	for ws := range l.CommandWords(command) {
		name := strings.TrimSuffix(pythonLowerName(shell.Base(l.Deobfuscate(ws.Word))), ".exe")
		if _, isShell := shell.ShellName(name); carriers[name] || isShell {
			return true
		}
	}
	return false
}
