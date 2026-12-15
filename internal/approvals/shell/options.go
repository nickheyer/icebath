package shell

import (
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Ordinary programs that execute commands via specific options or embedded scripts, handled by the wrapper table.
// Static command arguments yield shell runs, while dynamic or input-driven execution (such as sed e on input or awk system() on variables)
// yields Unknown runs.

// LongMatch resolves a --name[=value] word against names, either by exact match or by a unique prefix, and returns the full name,
// any value after =, whether = was present, and whether a unique match was found.
func LongMatch(word string, names []string) (full, value string, inline, ok bool) {
	if !strings.HasPrefix(word, "--") || word == "--" {
		return "", "", false, false
	}
	raw, value, inline := strings.Cut(word[2:], "=")
	if slices.Contains(names, raw) {
		return raw, value, inline, true
	}
	hit := ""
	for _, name := range names {
		if strings.HasPrefix(name, raw) && raw != "" {
			if hit != "" {
				return "", "", false, false
			}
			hit = name
		}
	}
	return hit, value, inline, hit != ""
}

// optionValues extracts option values for commands (long names without dashes or single letters) from '=', short clusters, or the next
// word. names lists all long options for unambiguous prefix matching, and valued lists short options taking values so clusters terminate
// accurately. Options may appear anywhere among positional operands.
func optionValues(args []string, commands []string, names []string, valued string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		word := args[i]
		if word == "--" {
			break
		}
		if full, value, inline, ok := LongMatch(word, names); ok {
			if !slices.Contains(commands, full) {
				continue
			}
			if !inline && i+1 < len(args) {
				value, i = args[i+1], i+1
			}
			out = append(out, value)
			continue
		}
		if len(word) < 2 || word[0] != '-' || word[1] == '-' {
			continue
		}
		for k := 1; k < len(word); k++ {
			letter := word[k : k+1]
			if strings.IndexByte(valued, word[k]) < 0 && !slices.Contains(commands, letter) {
				continue
			}
			value := word[k+1:]
			if value == "" && i+1 < len(args) {
				value, i = args[i+1], i+1
			}
			if slices.Contains(commands, letter) {
				out = append(out, value)
			}
			break
		}
	}
	return out
}

// TarValued holds the short options of tar that take a value, so a cluster ends at them.
const TarValued = "bCfFgHIKLNTVX"

// GNU and BSD tar long options, shared by the command reader and the skill lock so ambiguous abbreviations are rejected consistently.
var (
	tarCommands = []string{"to-command", "checkpoint-action", "use-compress-program", "info-script", "new-volume-script", "rsh-command",
		"rmt-command", "I", "F"}
	TarLongNames = []string{
		"to-command", "checkpoint-action", "use-compress-program", "info-script", "new-volume-script", "rsh-command",
		"rmt-command", "to-stdout", "totals", "touch", "checkpoint", "usage", "utc", "index-file", "incremental", "interactive",
		"ignore-case", "ignore-command-error", "ignore-failed-read", "ignore-zeros", "new-volume", "newer", "newer-mtime",
		"no-recursion", "record-size", "recursion", "recursive-unlink", "remove-files", "restrict", "check-device", "check-links",
		"file", "directory", "files-from", "exclude", "exclude-from", "format", "label", "listed-incremental", "owner", "group",
		"mode", "mtime", "transform", "xform", "starting-file", "after-date", "tape-length", "strip-components", "blocking-factor",
		"volno-file", "cd", "create", "append", "update", "catenate", "concatenate", "delete", "extract", "get", "list", "diff",
		"compare", "absolute-names", "absolute-paths", "insecure", "one-top-level",
	}
)

// tarRuns parses tar command options (--to-command, --checkpoint-action=exec=, -I/--use-compress-program, -F/--info-script/--new-volume-script,
// and --rsh-command/--rmt-command). A leading non-dash word is parsed as a traditional bundled option cluster consuming subsequent words in order.
func tarRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	add := func(name, value string) {
		if name == "checkpoint-action" {
			action, ok := strings.CutPrefix(value, "exec=")
			if !ok {
				return
			}
			value = action
		}
		if strings.TrimSpace(value) != "" {
			out = append(out, Run{Code: value, Shell: true})
		}
	}
	rest := args
	if len(args) > 0 && args[0] != "" && !strings.HasPrefix(args[0], "-") && strings.Trim(args[0], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
		next := 1
		for _, letter := range args[0] {
			if strings.ContainsRune(TarValued, letter) && next < len(args) {
				if letter == 'I' || letter == 'F' {
					add(string(letter), args[next])
				}
				next++
			}
		}
		rest = args[next:]
	}
	for i := 0; i < len(rest); i++ {
		word := rest[i]
		if full, value, inline, ok := LongMatch(word, TarLongNames); ok && slices.Contains(tarCommands, full) {
			if !inline && i+1 < len(rest) {
				value, i = rest[i+1], i+1
			}
			add(full, value)
			continue
		}
		if len(word) < 2 || word[0] != '-' || word[1] == '-' {
			continue
		}
		for k := 1; k < len(word); k++ {
			if strings.IndexByte(TarValued, word[k]) < 0 {
				continue
			}
			value := word[k+1:]
			if value == "" && i+1 < len(rest) {
				value, i = rest[i+1], i+1
			}
			if word[k] == 'I' || word[k] == 'F' {
				add(word[k:k+1], value)
			}
			break
		}
	}
	return out
}

// rsync's long options that run a command, and those sharing a prefix with them.
var rsyncNames = []string{"rsh", "rsync-path", "recursive", "relative", "remove-source-files", "remove-sent-files", "remote-option",
	"read-batch", "reflink", "exclude", "exclude-from", "existing", "executability", "ignore-existing", "info", "inplace", "include",
	"include-from", "iconv", "ipv4", "ipv6"}

// rsyncRuns reads rsync: -e/--rsh runs its command on this machine to reach the other end, and --rsync-path runs on the other end.
func rsyncRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	for _, value := range optionValues(args, []string{"rsh", "e"}, rsyncNames, "eBfMT@") {
		if strings.TrimSpace(value) != "" {
			out = append(out, Run{Code: value, Shell: true})
		}
	}
	for _, value := range optionValues(args, []string{"rsync-path"}, rsyncNames, "eBfMT@") {
		if strings.TrimSpace(value) != "" {
			out = append(out, Run{Code: value, Shell: true, Remote: true})
		}
	}
	return out
}

// Git configuration keys that execute external commands (hooks, pagers, editors, transports, helpers, and drivers).
// Aliases execute shell commands only when prefixed with '!'.
var gitCommandKeys = regexp.MustCompile(`^(core\.(sshcommand|editor|pager|fsmonitor|askpass|gitproxy)|sequence\.editor|diff\.external|` +
	`diff\..+\.(command|textconv)|difftool\..+\.cmd|mergetool\..+\.cmd|merge\..+\.driver|filter\..+\.(clean|smudge|process)|` +
	`credential(\..+)?\.helper|alias\..+|gpg(\..+)?\.program|pager\..+|uploadpack\.packobjectshook|remote\..+\.(uploadpack|receivepack|vcs)|` +
	`interactive\.difffilter|sendemail\.(smtpserver|tocmd|cccmd)|web\.browser|browser\..+\.(cmd|path)|man\..+\.(cmd|path)|ssh\.variant)$`)

// GitCommand extracts the shell command executed by a git KEY=VALUE config entry (stripping the leading '!' on shell aliases and
// credential helpers) and reports whether the key executes a command. Non-bang aliases run git subcommands, non-bang credential helpers
// invoke git-credential helpers, and boolean core.fsmonitor values execute nothing.
func GitCommand(key, value string) (string, bool) {
	key = strings.ToLower(key)
	if !gitCommandKeys.MatchString(key) {
		return "", false
	}
	switch {
	case strings.HasPrefix(key, "alias.") || strings.HasPrefix(key, "credential"):
		code, shell := strings.CutPrefix(value, "!")
		return code, shell
	case key == "core.fsmonitor":
		switch strings.ToLower(value) {
		case "true", "false", "yes", "no", "on", "off", "1", "0", "":
			return "", false
		}
	}
	return value, strings.TrimSpace(value) != ""
}

// GitValuedOptions lists the global git options before a subcommand that take a separate value argument (or --opt=value).
var GitValuedOptions = []string{"-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--super-prefix", "--config-env",
	"--attr-source"}

// gitValuedSet indexes GitValuedOptions for O(1) lookup.
var gitValuedSet = strs.Set(GitValuedOptions...)

// GitTakesValue reports whether flag is a global git option that consumes the next argument when written without =.
func GitTakesValue(flag string) bool {
	return gitValuedSet[flag]
}

// gitRuns extracts commands from pre-subcommand -c KEY=VALUE overrides and `git config KEY VALUE` writes affecting later git invocations.
// Alias definitions only trigger for their matching subcommand.
func gitRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	var settings [][2]string
	sub, at := "", len(args)
	for i := 0; i < len(args); i++ {
		word := args[i]
		switch {
		case word == "-c" && i+1 < len(args):
			key, value, _ := strings.Cut(args[i+1], "=")
			settings = append(settings, [2]string{key, value})
			i++
		case strings.HasPrefix(word, "-c") && len(word) > 2:
			key, value, _ := strings.Cut(word[2:], "=")
			settings = append(settings, [2]string{key, value})
		case GitTakesValue(word) && i+1 < len(args):
			i++
		case strings.HasPrefix(word, "-"):
		default:
			sub, at = word, i
			i = len(args)
		}
	}
	if sub == "config" {
		var operands []string
		for i := at + 1; i < len(args); i++ {
			switch word := args[i]; {
			case word == "-f" || word == "--file" || word == "--blob" || word == "--type" || word == "--default" || word == "--comment":
				i++
			case strings.HasPrefix(word, "-"):
			default:
				operands = append(operands, word)
			}
		}
		if len(operands) >= 2 {
			settings = append(settings, [2]string{operands[0], operands[1]})
			sub = ""
		}
	}
	for _, setting := range settings {
		key := strings.ToLower(setting[0])
		if name, ok := strings.CutPrefix(key, "alias."); ok && sub != "" && name != strings.ToLower(sub) {
			continue
		}
		if code, ok := GitCommand(setting[0], setting[1]); ok {
			out = append(out, Run{Code: code, Shell: true})
		}
	}
	return out
}

// trapRuns parses the trap builtin: trap [-lp] [[ACTION] SIGNAL...] registers ACTION as executed code, while a lone operand resets a signal
// and '-' or an empty action clears it.
func trapRuns(_ Lexer, args []string, _ reading) []Run {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") && args[i] != "-" {
		if args[i] == "--" {
			i++
			break
		}
		i++
	}
	if len(args)-i < 2 || args[i] == "-" || strings.TrimSpace(args[i]) == "" || digitsOnly(args[i]) {
		return nil
	}
	return []Run{{Code: args[i], Shell: true}}
}

// completeRuns extracts the -C completion command from complete and compgen builtins.
func completeRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	for _, value := range optionValues(args, []string{"C"}, nil, "oAGWFXPSC") {
		if strings.TrimSpace(value) != "" {
			out = append(out, Run{Code: value, Shell: true})
		}
	}
	return out
}

// bindRuns reads the bind builtin: -x KEYSEQ:COMMAND binds a key to a shell command, and a KEYSEQ:"TEXT" macro types its text into the
// shell when the key is pressed, read as a command too.
func bindRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	unquoted := func(text string) string {
		text = strings.TrimSpace(text)
		if len(text) >= 2 && (text[0] == '"' || text[0] == '\'') && text[len(text)-1] == text[0] {
			text = text[1 : len(text)-1]
		}
		return text
	}
	for _, value := range optionValues(args, []string{"x", "X"}, nil, "mqufrxX") {
		if _, command, ok := strings.Cut(value, ":"); ok && unquoted(command) != "" {
			out = append(out, Run{Code: unquoted(command), Shell: true})
		}
	}
	for i := 0; i < len(args); i++ {
		word := args[i]
		if len(word) == 2 && word[0] == '-' && strings.IndexByte("mqufrxX", word[1]) >= 0 {
			i++
			continue
		}
		if strings.HasPrefix(word, "-") {
			continue
		}
		if _, macro, ok := strings.Cut(word, ":"); ok {
			if text := strings.TrimSpace(macro); len(text) >= 2 && (text[0] == '"' || text[0] == '\'') {
				out = append(out, Run{Code: ReadlineText(unquoted(text)), Shell: true, Guess: true})
			}
		}
	}
	return out
}

// bindkeyRuns reads zsh's bindkey -s IN OUT, which types OUT into the shell when IN is pressed, read as a command.
func bindkeyRuns(_ Lexer, args []string, _ reading) []Run {
	if !slices.Contains(args, "-s") || len(args) == 0 {
		return nil
	}
	return []Run{{Code: ReadlineText(args[len(args)-1]), Shell: true, Guess: true}}
}

// Matches the readline and zsh macro escapes that end a line.
var readlineBreak = regexp.MustCompile(`\\(C-[mjMJ]|[nr])`)

// ReadlineText decodes readline or zsh key-binding escapes: \n, \r, \C-m, and \C-j terminate lines, while escaped quotes and backslashes
// decode to themselves.
func ReadlineText(text string) string {
	return readlineBreak.ReplaceAllString(strings.NewReplacer(`\"`, `"`, `\'`, "'", `\\`, `\`).Replace(text), "\n")
}

// makeRuns reads make: a makefile read from standard input (-f -) runs its recipes, and so does every --eval text's recipe lines.
// Makefiles on disk are read by the walks that read files.
func makeRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	for _, file := range optionValues(args, []string{"f", "file", "makefile"}, []string{"file", "makefile", "eval"}, "fCIjlEoOW") {
		if file == "-" || file == "/dev/stdin" {
			// Stdin-fed make runs have no inline command words, so skip make's own arguments.
			out = append(out, Run{At: len(args), End: len(args), Feed: FeedMakefile})
		}
	}
	for _, text := range optionValues(args, []string{"eval", "E"}, []string{"file", "makefile", "eval"}, "fCIjlEoOW") {
		for _, recipe := range MakeRecipes(text) {
			out = append(out, Run{Code: recipe, Shell: true})
		}
	}
	return out
}

// MakeRecipes extracts recipe commands from makefile text, stripping leading tabs and @, -, and + prefixes and joining backslash-continued lines.
func MakeRecipes(text string) []string {
	var out []string
	lines := strings.Split(strings.ReplaceAll(text, "\\\n", ""), "\n")
	for _, line := range lines {
		recipe, ok := strings.CutPrefix(line, "\t")
		if !ok {
			// A rule recipe can also follow a semicolon on the rule line.
			if head, after, found := strings.Cut(line, ";"); found && strings.Contains(head, ":") && !strings.HasPrefix(head, "#") {
				recipe, ok = after, true
			}
		}
		if !ok {
			continue
		}
		recipe = strings.TrimLeft(recipe, "@-+ \t")
		if strings.TrimSpace(recipe) != "" {
			out = append(out, recipe)
		}
	}
	return out
}

// sedRuns parses sed scripts from -e/--expression options or the first operand: the 'e' command runs its argument (or each input line when
// omitted), and the s///e flag runs the resulting pattern space. Passing --sandbox before '--' and the first operand disables both.
func sedRuns(_ Lexer, args []string, _ reading) []Run {
	names := []string{"expression", "file", "in-place", "line-length", "null-data", "zero-terminated", "separate", "sandbox", "debug",
		"posix", "quiet", "silent", "regexp-extended", "unbuffered", "binary", "follow-symlinks", "help", "version"}
	if optionBeforeOperand(args, "sandbox", names, []string{"expression", "file", "line-length"}, "efl", "i") {
		return nil
	}
	scripts := optionValues(args, []string{"e", "expression"}, names, "efl")
	if len(scripts) == 0 && len(optionValues(args, []string{"f", "file"}, names, "efl")) == 0 {
		for i := 0; i < len(args); i++ {
			word := args[i]
			if word == "--" {
				if i+1 < len(args) {
					scripts = append(scripts, args[i+1])
				}
				break
			}
			if word == "-l" || word == "--line-length" {
				i++
				continue
			}
			if !strings.HasPrefix(word, "-") || word == "-" {
				scripts = append(scripts, word)
				break
			}
		}
	}
	// sed runs the unchanged lines of standard input only when every script is written on the line, standard input is all sed reads,
	// and every command in every script is an e without text.
	operands := sedOperands(args, names)
	fromFile := len(optionValues(args, []string{"f", "file"}, names, "efl")) > 0
	if len(optionValues(args, []string{"e", "expression"}, names, "efl")) == 0 && !fromFile && len(operands) > 0 {
		operands = operands[1:]
	}
	exact := !fromFile && !slices.ContainsFunc(operands, func(word string) bool { return word != "-" })
	type read struct {
		commands []string
		unknown  string
	}
	var reads []read
	for _, script := range scripts {
		commands, unknown, fed := sedCommands(script)
		reads = append(reads, read{commands, unknown})
		exact = exact && fed
	}
	var out []Run
	for _, r := range reads {
		for _, command := range r.commands {
			out = append(out, Run{Code: command, Shell: true})
		}
		switch {
		case r.unknown == "":
		case exact:
			out = append(out, Run{Shell: true, Unknown: r.unknown, Feed: FeedCommands})
		default:
			out = append(out, Run{Shell: true, Unknown: r.unknown})
		}
	}
	return out
}

// optionBeforeOperand reports whether long flag name (without '--') appears before '--' and the first positional operand.
// valuedLong and valuedShort list options taking the next word when separate, and attachedShort lists short options taking inline attached values.
func optionBeforeOperand(args []string, want string, names, valuedLong []string, valuedShort, attachedShort string) bool {
	for i := 0; i < len(args); i++ {
		word := args[i]
		if word == "--" {
			return false
		}
		if full, _, inline, ok := LongMatch(word, names); ok {
			if full == want && !inline {
				return true
			}
			if !inline && slices.Contains(valuedLong, full) {
				i++
			}
			continue
		}
		if len(word) < 2 || word[0] != '-' || word[1] == '-' {
			return false
		}
		for k := 1; k < len(word); k++ {
			if strings.IndexByte(attachedShort, word[k]) >= 0 {
				break
			}
			if strings.IndexByte(valuedShort, word[k]) >= 0 {
				if k == len(word)-1 {
					i++
				}
				break
			}
		}
	}
	return false
}

// sedOperands returns sed's operands: the words that are neither options nor the value of -e, -f or -l. A long option sed does not
// have counts as an operand, so a reading that depends on sed having no file to read never rests on a guess about it.
func sedOperands(args, names []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		word := args[i]
		if word == "--" {
			return append(out, args[i+1:]...)
		}
		if full, _, inline, ok := LongMatch(word, names); ok {
			if !inline && (full == "expression" || full == "file" || full == "line-length") {
				i++
			}
			continue
		}
		if len(word) < 2 || word[0] != '-' || word[1] == '-' {
			out = append(out, word)
			continue
		}
		// A cluster ends at e, f or l, which takes the rest of the word or else the next word, and at i, which takes the rest as a suffix.
		for k := 1; k < len(word); k++ {
			if word[k] == 'i' {
				break
			}
			if strings.IndexByte("efl", word[k]) >= 0 {
				if k == len(word)-1 {
					i++
				}
				break
			}
		}
	}
	return out
}

// sedCommands returns the commands a sed script runs through e and through the e flag of s (its replacement, when it replaces the whole
// line with literal text), and the reason the script runs text from its input that no reader can see, or "". fed reports that every
// command in the script is an e without text, so sed runs each input line unchanged.
func sedCommands(script string) (commands []string, unknown string, fed bool) {
	// bare and other report an e without text and any other command met so far.
	bare, other := false, false
	i := 0
	skipSpace := func() {
		for i < len(script) && (script[i] == ' ' || script[i] == '\t' || script[i] == ';' || script[i] == '\n' || script[i] == '}' ||
			script[i] == '{') {
			i++
		}
	}
	delimited := func(delim byte, regex bool) string {
		var b strings.Builder
		for i < len(script) && script[i] != delim {
			if regex && script[i] == '[' && delim != '[' {
				// Skip POSIX bracket expressions ([...], [^/], []...], [:...:], [....], [=...=]) so a delimiter inside does not end the pattern.
				b.WriteByte(script[i])
				i++
				if i < len(script) && script[i] == '^' {
					b.WriteByte(script[i])
					i++
				}
				if i < len(script) && script[i] == ']' {
					b.WriteByte(script[i])
					i++
				}
				for i < len(script) && script[i] != ']' {
					if script[i] == '[' && i+1 < len(script) && (script[i+1] == ':' || script[i+1] == '.' || script[i+1] == '=') {
						kind := script[i+1]
						b.WriteByte(script[i])
						b.WriteByte(kind)
						i += 2
						for i < len(script) {
							if script[i] == kind && i+1 < len(script) && script[i+1] == ']' {
								b.WriteByte(kind)
								b.WriteByte(']')
								i += 2
								break
							}
							b.WriteByte(script[i])
							i++
						}
						continue
					}
					b.WriteByte(script[i])
					i++
				}
				if i < len(script) && script[i] == ']' {
					b.WriteByte(script[i])
					i++
				}
				continue
			}
			if script[i] == '\\' && i+1 < len(script) {
				b.WriteByte(script[i])
				i++
			}
			b.WriteByte(script[i])
			i++
		}
		i++
		return b.String()
	}
	address := func() {
		for i < len(script) {
			switch c := script[i]; {
			case c >= '0' && c <= '9', c == '$', c == ',', c == '~', c == '+', c == '!', c == ' ':
				i++
			case c == '/':
				i++
				delimited('/', true)
			case c == '\\' && i+1 < len(script):
				delim := script[i+1]
				i += 2
				delimited(delim, true)
			default:
				return
			}
		}
	}
	toLineEnd := func() string {
		end := strings.IndexByte(script[i:], '\n')
		if end < 0 {
			end = len(script) - i
		}
		text := script[i : i+end]
		i += end
		return text
	}
	for {
		skipSpace()
		if i >= len(script) {
			return commands, unknown, bare && !other
		}
		address()
		if i >= len(script) {
			return commands, unknown, bare && !other
		}
		command := script[i]
		i++
		other = other || command != 'e'
		switch command {
		case 'e':
			if text := strings.TrimSpace(toLineEnd()); text != "" {
				commands = append(commands, text)
				other = true
				break
			}
			bare = true
			if unknown == "" {
				unknown = "sed e runs each input line as a command"
			}
		case 's':
			if i >= len(script) {
				return commands, unknown, bare && !other
			}
			delim := script[i]
			i++
			pattern := delimited(delim, true)
			replacement := delimited(delim, false)
			flags := ""
			for i < len(script) && strings.IndexByte(";\n}", script[i]) < 0 {
				if script[i] == 'w' || script[i] == 'W' {
					toLineEnd()
					break
				}
				flags += script[i : i+1]
				i++
			}
			if strings.Contains(flags, "e") {
				whole := pattern == ".*" || pattern == "^.*$" || pattern == "^.*"
				if whole && !strings.ContainsAny(replacement, `\&`) {
					commands = append(commands, replacement)
				} else if unknown == "" {
					unknown = "sed s///e runs a line of its input as a command"
				}
			}
		case 'y':
			if i < len(script) {
				delim := script[i]
				i++
				delimited(delim, false)
				delimited(delim, false)
			}
		case 'a', 'i', 'c', 'r', 'R', 'w', 'W', 'b', 't', 'T', ':':
			text := toLineEnd()
			if command == 'b' || command == 't' || command == 'T' || command == ':' {
				if cut := strings.IndexByte(text, ';'); cut >= 0 {
					i -= len(text) - cut
				}
			}
		}
	}
}

// awkRuns reads awk: its program (the first operand, or the -f file read elsewhere, and gawk's -e/--source texts) runs the string given
// to system(), the command piped from with getline, and the command printed into with print | or printf |. A command built from
// anything but a string literal is an Unknown run. --sandbox disables command execution only when given before -- and before the program.
func awkRuns(_ Lexer, args []string, _ reading) []Run {
	names := []string{"source", "file", "field-separator", "assign", "include", "load", "exec", "posix", "traditional", "sandbox",
		"lint", "help", "version", "characters-as-bytes", "dump-variables", "debug", "profile", "pretty-print", "optimize", "re-interval",
		"use-lc-numeric", "non-decimal-data", "bignum", "gen-pot", "copyright", "csv"}
	if optionBeforeOperand(args, "sandbox", names, []string{"source", "file", "field-separator", "assign", "include", "load", "exec"}, "efFvilE", "") {
		return nil
	}
	programs := optionValues(args, []string{"e", "source"}, names, "efFvilE")
	if len(programs) == 0 && len(optionValues(args, []string{"f", "file", "E", "exec"}, names, "efFvilE")) == 0 {
		for i := 0; i < len(args); i++ {
			word := args[i]
			if word == "--" {
				if i+1 < len(args) {
					programs = append(programs, args[i+1])
				}
				break
			}
			if len(word) == 2 && strings.IndexByte("fFvilE", word[1]) >= 0 && word[0] == '-' {
				i++
				continue
			}
			if !strings.HasPrefix(word, "-") {
				programs = append(programs, word)
				break
			}
		}
	}
	var out []Run
	for _, program := range programs {
		commands, unknown, fed := awkCommands(program)
		for _, command := range commands {
			out = append(out, Run{Code: command, Shell: true})
		}
		switch {
		case unknown == "":
		case fed && len(args) == 1:
			// The program is awk's only word, so awk reads standard input, and nothing else it loads changes a line before it runs.
			out = append(out, Run{Shell: true, Unknown: unknown, Feed: FeedCommands})
		default:
			out = append(out, Run{Shell: true, Unknown: unknown})
		}
	}
	return out
}

// awk operators two characters long.
var awkPairs = strs.Set("||", "&&", "==", "!=", "<=", ">=", "+=", "-=", "*=", "/=", "%=", "^=", "++", "--", "|&", ">>")

// awkCommands returns the string-literal commands an awk program runs through system(), getline and output pipes, and the reason it
// runs a command it builds at run time, or "". fed reports that the whole program is {system($0)}, so awk runs each input line
// unchanged.
func awkCommands(program string) (commands []string, unknown string, fed bool) {
	type token struct {
		text    string
		literal bool
	}
	var tokens []token
	// operand reports whether a / at this point starts a regular expression rather than dividing.
	operand := true
	for i := 0; i < len(program); {
		c := program[i]
		switch {
		case c == '"':
			var b strings.Builder
			j := i + 1
			for j < len(program) && program[j] != '"' {
				if program[j] == '\\' && j+1 < len(program) {
					switch program[j+1] {
					case 'n':
						b.WriteByte('\n')
					case 't':
						b.WriteByte('\t')
					default:
						b.WriteByte(program[j+1])
					}
					j += 2
					continue
				}
				b.WriteByte(program[j])
				j++
			}
			tokens = append(tokens, token{b.String(), true})
			i, operand = j+1, false
		case c == '/' && operand:
			j := i + 1
			for j < len(program) && program[j] != '/' && program[j] != '\n' {
				if program[j] == '\\' {
					j++
				}
				j++
			}
			tokens = append(tokens, token{"/re/", false})
			i, operand = j+1, false
		case c == '#':
			for i < len(program) && program[i] != '\n' {
				i++
			}
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '\n':
			tokens = append(tokens, token{";", false})
			i, operand = i+1, true
		case c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '$':
			j := i + 1
			for j < len(program) && (program[j] == '_' || program[j] >= 'a' && program[j] <= 'z' || program[j] >= 'A' && program[j] <= 'Z' ||
				program[j] >= '0' && program[j] <= '9' || program[j] == '.') {
				j++
			}
			word := program[i:j]
			tokens = append(tokens, token{word, false})
			i = j
			operand = word == "print" || word == "printf" || word == "return" || word == "in" || word == "getline"
		default:
			j := i + 1
			if j < len(program) && awkPairs[program[i:j+1]] {
				j++
			}
			text := program[i:j]
			tokens = append(tokens, token{text, false})
			i = j
			operand = text != ")" && text != "]"
		}
	}
	addExpr := func(expr []token) {
		for len(expr) >= 2 && !expr[0].literal && expr[0].text == "(" && !expr[len(expr)-1].literal && expr[len(expr)-1].text == ")" {
			depth := 0
			wrapped := true
			for j := 0; j < len(expr)-1; j++ {
				if !expr[j].literal && expr[j].text == "(" {
					depth++
				} else if !expr[j].literal && expr[j].text == ")" {
					depth--
					if depth == 0 {
						wrapped = false
						break
					}
				}
			}
			if !wrapped {
				break
			}
			expr = expr[1 : len(expr)-1]
		}
		if len(expr) == 0 {
			if unknown == "" {
				unknown = "awk runs a dynamically built command"
			}
			return
		}
		var b strings.Builder
		for _, item := range expr {
			if !item.literal {
				if unknown == "" {
					unknown = "awk runs a dynamically built command"
				}
				return
			}
			b.WriteString(item.text)
		}
		commands = append(commands, b.String())
	}
	for k, t := range tokens {
		switch {
		case t.text == "system" && !t.literal && k+2 < len(tokens) && tokens[k+1].text == "(":
			end, depth := k+2, 1
			for end < len(tokens) && depth > 0 {
				if !tokens[end].literal && tokens[end].text == "(" {
					depth++
				} else if !tokens[end].literal && tokens[end].text == ")" {
					depth--
					if depth == 0 {
						break
					}
				}
				end++
			}
			if end < len(tokens) && depth == 0 {
				addExpr(tokens[k+2 : end])
			} else if unknown == "" {
				unknown = "awk runs a dynamically built command"
			}
		case (t.text == "|" || t.text == "|&") && !t.literal && k+1 < len(tokens):
			if tokens[k+1].text == "getline" {
				start, depth := k, 0
				for start > 0 {
					prev := tokens[start-1]
					if !prev.literal {
						if prev.text == ")" || prev.text == "]" {
							depth++
						} else if prev.text == "(" || prev.text == "[" {
							if depth == 0 {
								break
							}
							depth--
						} else if depth == 0 && (prev.text == ";" || prev.text == "{" || prev.text == "}" || prev.text == "," ||
							prev.text == "=" || prev.text == "&&" || prev.text == "||" || prev.text == "?" || prev.text == ":") {
							break
						}
					}
					start--
				}
				addExpr(tokens[start:k])
				continue
			}
			end, depth := k+1, 0
			for end < len(tokens) {
				cur := tokens[end]
				if !cur.literal {
					if cur.text == "(" || cur.text == "[" {
						depth++
					} else if cur.text == ")" || cur.text == "]" {
						if depth == 0 {
							break
						}
						depth--
					} else if depth == 0 && (cur.text == ";" || cur.text == "}" || cur.text == "," || cur.text == "&&" || cur.text == "||" ||
						cur.text == "|" || cur.text == "|&" || cur.text == ">" || cur.text == ">>") {
						break
					}
				}
				end++
			}
			addExpr(tokens[k+1 : end])
		}
	}
	var shape []string
	for _, t := range tokens {
		switch {
		case t.literal:
			shape = append(shape, `"`)
		case t.text != ";":
			shape = append(shape, t.text)
		}
	}
	return commands, unknown, slices.Equal(shape, []string{"{", "system", "(", "$0", ")", "}"})
}

// Programs in the vim family differ in how they use standard input.
const (
	// vim, vi, view and gvim type the keys they read on standard input unless it is a terminal.
	vimVisual = iota
	// ex runs each line of standard input as an Ex command.
	vimEx
	// nvim reads standard input as buffer text unless it is in Ex mode or -s - makes it keys.
	vimNeo
)

// vim's long options that take the next word as their value.
var vimValued = []string{"cmd", "remote-send", "remote-expr", "servername", "startuptime", "socketid", "windowid", "role", "listen",
	"server", "log", "gui-dialog-file"}

// vimRuns returns the reader for one vim family program. Each -c, --cmd and +command is an Ex command line read by the Ex reader
// (see ExCommands), and so are the keys --remote-send types and the expression --remote-expr evaluates. A command the reader cannot
// see is an Unknown run. Standard input gets a wordless run that the pipeline reader reads: FeedEx in Ex mode, FeedKeys outside it,
// and no run after a - operand, which makes standard input text. Options are read the way vim reads them, so a valued one takes the
// next word whatever it is. Before a word that starts with a dash, -q and -S are read without a value, so that word is read as an
// option.
func vimRuns(kind int) func(Lexer, []string, reading) []Run {
	return func(_ Lexer, args []string, _ reading) []Run {
		var r exReader
		// ex tracks vim's mode option by option, and the last option wins. keyed reports that nvim reads keys on standard input. text
		// reports a - operand, which makes standard input buffer text and moves vim's commands elsewhere.
		ex, keyed, text := kind == vimEx, false, false
	words:
		for i := 0; i < len(args); i++ {
			word := args[i]
			value := func() string {
				if i+1 < len(args) {
					i++
					return args[i]
				}
				return ""
			}
			switch {
			case word == "--":
				break words
			case word == "-":
				// In Ex mode a - only makes vim silent.
				text = text || !ex
			case strings.HasPrefix(word, "+"):
				r.script(word[1:], 0, false)
			case strings.HasPrefix(word, "--"):
				name, given, inline := strings.Cut(word[2:], "=")
				if !inline && slices.Contains(vimValued, name) {
					given = value()
				}
				switch name {
				case "cmd":
					r.script(given, 0, false)
				case "remote-send":
					r.remote(given)
				case "remote-expr":
					r.expr(given)
				}
			case strings.HasPrefix(word, "-"):
				for k := 1; k < len(word); k++ {
					last := k == len(word)-1
					switch c := word[k]; {
					case c == 'c':
						command := word[k+1:]
						if last {
							command = value()
						}
						r.script(command, 0, false)
						k = len(word)
					case c == 'e' || c == 'E':
						ex = true
					case c == 'v' && kind != vimNeo:
						ex = false
					case c == 's' && !ex:
						// Outside Ex mode -s takes a key file, and - there means standard input.
						if last && value() == "-" {
							keyed = true
						}
						k = len(word)
					case strings.IndexByte("uUiTWtPw", c) >= 0:
						// -w followed by digits sets window height, while other forms consume the next word.
						if last {
							value()
						}
						k = len(word)
					case c == 'S' || c == 'q':
						// The file is optional before a word that starts with a dash.
						if last && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
							i++
						}
						k = len(word)
					case c == 'l' && kind == vimNeo:
						// nvim runs the script file after -l and passes it every later word.
						break words
					case c == 'V':
						// The rest of the word is a level and a file.
						k = len(word)
					}
				}
			}
		}
		var out []Run
		for _, command := range r.commands {
			out = append(out, Run{Code: command, Shell: true})
		}
		if r.unknown != "" {
			out = append(out, Run{Shell: true, Unknown: r.unknown})
		}
		end := len(args)
		switch {
		case text:
		case ex:
			out = append(out, Run{At: end, End: end, Feed: FeedEx})
		case kind != vimNeo || keyed:
			out = append(out, Run{At: end, End: end, Feed: FeedKeys})
		}
		return out
	}
}

// Matches a Vim system() or systemlist() call and its argument text up to the closing parenthesis.
var vimSystem = regexp.MustCompile(`\bsystem(?:list)?\s*\(\s*([^)]*)\)`)

// vimLiteral returns the text of a lone Vim string literal ('...' or "...").
func vimLiteral(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if len(text) < 2 || text[0] != text[len(text)-1] || text[0] != '\'' && text[0] != '"' || strings.ContainsRune(text[1:len(text)-1], rune(text[0])) {
		return "", false
	}
	return text[1 : len(text)-1], true
}

// exBang returns the shell command after the first ! of an Ex command line outside a string, when text follows it.
func exBang(ex string) string {
	var quote byte
	for i := 0; i < len(ex); i++ {
		switch c := ex[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '!':
			if rest := strings.TrimSpace(ex[i+1:]); rest != "" && rest[0] != '!' {
				return rest
			}
			return ""
		}
	}
	return ""
}

// Process-execution calls inspected per inline interpreter language family: Python, Perl, Ruby, PHP, Node.js, Bun, Deno, and Lua.
var codeRunners = regexp.MustCompile(`(?:\b(?:os\.(?:system|popen|execute|exec[lv]p?e?|spawn[lv]p?e?|posix_spawnp?)|` +
	`subprocess\.(?:run|call|check_call|check_output|Popen|getoutput|getstatusoutput)|commands\.getoutput|pty\.spawn|` +
	`(?:child_process|cp)\.(?:execFileSync|execFile|execSync|exec|spawnSync|spawn|fork)|Deno\.(?:run|Command)|Bun\.spawn(?:Sync)?|` +
	`Kernel\.(?:system|exec|spawn)|(?:IO|io)\.popen|` +
	`Open3\.(?:popen3|popen2|capture2e?|capture3|pipeline\w*))\b|\.(?:execFileSync|execFile|execSync|spawnSync)\b|` +
	`(?:^|[^.\w$>:])(?:system|execFileSync|execFile|execSync|exec|spawnSync|spawn|shell_exec|passthru|proc_open|popen|qx)\b)\s*`)

// Language families where backticks, qx, or %x execute shell commands.
var backtickFamilies = strs.Set("perl", "ruby", "php")

// Matches backtick, qx and %x commands in Perl, Ruby and PHP code.
var backtickCommand = regexp.MustCompile("`([^`]*)`|\\bqx\\s*(?:\\{([^}]*)\\}|\\(([^)]*)\\)|/([^/]*)/)|%x(?:\\{([^}]*)\\}|\\(([^)]*)\\))")

// CodeCommands returns the commands inline interpreter code of family (python, perl, ruby, php, node, bun, deno, lua) runs through the
// language's process calls (os.system, subprocess, child_process, system, exec, backticks and the rest), each a shell command line, and
// the reason it runs one built at run time, which no reader can see, or "".
func CodeCommands(family, code string) (commands []string, unknown string) {
	for _, at := range codeRunners.FindAllStringIndex(code, -1) {
		found, literal, call := codeArguments(family, code[at[1]:])
		if !call {
			continue
		}
		commands = append(commands, found...)
		if !literal && unknown == "" {
			unknown = family + " code runs a dynamically built command"
		}
	}
	if backtickFamilies[family] {
		for _, m := range backtickCommand.FindAllStringSubmatch(code, -1) {
			for _, text := range m[1:] {
				if text == "" {
					continue
				}
				commands = append(commands, text)
				if strings.ContainsAny(text, "$#{") && unknown == "" {
					unknown = family + " code runs a dynamically built command"
				}
			}
		}
	}
	return commands, unknown
}

// codeArguments parses string-literal arguments (standalone or in a list) following a process-execution call for family. Returns the first
// literal as a shell command line, all literals as an argv slice when multiple appear, whether the arguments are strictly literal (marking
// false on expressions, concatenations, or dynamic tails), and whether a call actually occurs at that position.
func codeArguments(family, text string) (commands []string, literal, call bool) {
	skipSpace := func(at int, newlines bool) int {
		for at < len(text) && (text[at] == ' ' || text[at] == '\t' || text[at] == '\r' || newlines && text[at] == '\n') {
			at++
		}
		return at
	}
	i := skipSpace(0, true)
	paren := false
	if i < len(text) && text[i] == '(' {
		paren = true
		i = skipSpace(i+1, true)
	} else if _, end, _ := codeLiteral(family, text, i); end < 0 && (i >= len(text) || text[i] != '[') {
		return nil, true, false
	}
	var words []string
	literal = true
	inList := false
	if i < len(text) && text[i] == '[' {
		inList = true
		i++
	}
	for {
		i = skipSpace(i, paren || inList)
		if inList && i < len(text) && text[i] == ']' {
			i = skipSpace(i+1, paren)
			inList = false
			if i < len(text) && strings.IndexByte("+*.", text[i]) >= 0 {
				literal = false
			}
			break
		}
		if !inList && len(words) > 0 {
			if i < len(text) && text[i] == '[' {
				inList = true
				i++
				continue
			}
			if i >= len(text) || text[i] == ')' || text[i] == '{' || text[i] == ';' || text[i] == '\n' || text[i] == '}' || codeKwarg(text, i) {
				break
			}
		}
		word, end, plain := codeLiteral(family, text, i)
		if end < 0 {
			literal = false
			break
		}
		literal = literal && plain
		words = append(words, word)
		i = skipSpace(end, paren || inList)
		if i >= len(text) {
			if inList {
				literal = false
			}
			break
		}
		switch text[i] {
		case ',':
			i++
		case ']':
			if !inList {
				literal = false
				goto done
			}
			inList = false
			i = skipSpace(i+1, paren)
			if i < len(text) && strings.IndexByte("+*.", text[i]) >= 0 {
				literal = false
			}
			goto done
		case ')':
			if inList {
				literal = false
			}
			goto done
		case ';', '\n', '}', '#':
			if inList {
				literal = false
			}
			goto done
		default:
			// Concatenation (+, ., ..), formatting (%, .format), adjacent literals, or any other trailing expression.
			literal = false
			goto done
		}
	}
done:
	if len(words) == 0 {
		return nil, false, true
	}
	commands = []string{words[0]}
	if len(words) > 1 {
		commands = append(commands, Join(words...))
	}
	return commands, literal, true
}

// codeKwarg reports whether text at i starts a keyword argument (name=value, not ==).
func codeKwarg(text string, i int) bool {
	if i >= len(text) || !(text[i] == '_' || text[i] >= 'a' && text[i] <= 'z' || text[i] >= 'A' && text[i] <= 'Z') {
		return false
	}
	j := i + 1
	for j < len(text) && (text[j] == '_' || text[j] >= 'a' && text[j] <= 'z' || text[j] >= 'A' && text[j] <= 'Z' || text[j] >= '0' && text[j] <= '9') {
		j++
	}
	for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
		j++
	}
	return j < len(text) && text[j] == '=' && (j+1 >= len(text) || text[j+1] != '=')
}

// Language families where double-quoted strings interpolate variables.
var interpolating = strs.Set("perl", "ruby", "php")

// codeLiteral parses a single string literal for family at i (including Python prefixed and triple-quoted strings), returning its decoded
// text, the ending offset (or -1 if no literal starts at i), and whether it is free of interpolation.
func codeLiteral(family, text string, i int) (string, int, bool) {
	start := i
	for i < len(text) && strings.IndexByte("rRbBuUfF", text[i]) >= 0 && i-start < 2 {
		i++
	}
	prefix := strings.ToLower(text[start:i])
	if i >= len(text) || text[i] != '\'' && text[i] != '"' && text[i] != '`' {
		return "", -1, false
	}
	quote := text[i : i+1]
	if strings.HasPrefix(text[i:], quote+quote+quote) {
		quote = quote + quote + quote
	}
	body := i + len(quote)
	var b strings.Builder
	for k := body; k < len(text); {
		if strings.HasPrefix(text[k:], quote) {
			value := b.String()
			plain := true
			switch {
			case strings.Contains(prefix, "f"):
				plain = !strings.Contains(value, "{")
			case quote[0] == '"' && interpolating[family]:
				plain = !strings.ContainsAny(value, "$@") && !strings.Contains(value, "#{")
			case quote[0] == '`':
				plain = !strings.Contains(value, "${")
			}
			return value, k + len(quote), plain
		}
		if text[k] == '\\' && k+1 < len(text) && !strings.Contains(prefix, "r") {
			switch text[k+1] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(text[k+1])
			}
			k += 2
			continue
		}
		b.WriteByte(text[k])
		k++
	}
	return "", -1, false
}

// InterpreterSpec describes the command-line option tables for a script interpreter family so detect and skilllock stay in sync.
type InterpreterSpec struct {
	// Short option letters that take inline code (attached or in the next word).
	CodeShort string
	// Long option names (without leading --) that take inline code.
	CodeLong []string
	// Short option letters that take a value (attached or in the next word).
	ValuedShort string
	// Long option names (without leading --) that take a value.
	ValuedLong []string
	// Short option letters taking values attached inside the same word.
	Attached string
}

// interpreterSpecs maps each supported interpreter family to its command-line option specification.
var interpreterSpecs = map[string]InterpreterSpec{
	"python": {
		CodeShort:   "c",
		ValuedShort: "WX",
		ValuedLong:  []string{"check-hash-based-pycs"},
		Attached:    "m",
	},
	"node": {
		CodeShort:   "ep",
		CodeLong:    []string{"eval", "print"},
		ValuedShort: "Cr",
		ValuedLong: []string{
			"conditions", "cpu-prof-dir", "cpu-prof-name", "diagnostic-dir", "disable-warning", "dns-result-order",
			"env-file", "experimental-loader", "heap-prof-dir", "heap-prof-name", "heapsnapshot-signal", "icu-data-dir",
			"import", "input-type", "inspect-port", "loader", "openssl-config", "redirect-warnings", "report-dir",
			"report-directory", "report-filename", "report-signal", "require", "secure-heap", "secure-heap-min",
			"title", "tls-cipher-list", "tls-keylog", "trace-event-categories", "trace-event-file-pattern",
			"unhandled-rejections", "watch-path",
		},
	},
	"perl": {
		CodeShort:   "eE",
		ValuedShort: "I",
		Attached:    "iFmMVxCD0d",
	},
	"ruby": {
		CodeShort:   "e",
		ValuedShort: "CEIrX",
		ValuedLong:  []string{"encoding", "external-encoding", "internal-encoding", "dump", "disable", "enable"},
		Attached:    "FixKW",
	},
	"php": {
		CodeShort:   "rBRE",
		CodeLong:    []string{"run", "process-begin", "process-code", "process-end"},
		ValuedShort: "cdztSFf",
		ValuedLong:  []string{"file", "define", "php-ini", "zend-extension", "docroot", "server", "process-file"},
	},
	"bun": {
		CodeShort:   "ep",
		CodeLong:    []string{"eval", "print"},
		ValuedShort: "cr",
		ValuedLong:  []string{"config", "cwd", "env-file", "preload", "require", "import", "tsconfig-override", "define", "loader", "port"},
	},
	"deno": {
		CodeShort:   "e",
		CodeLong:    []string{"eval"},
		ValuedShort: "L",
		ValuedLong:  []string{"log-level", "config", "import-map", "lock", "cert", "location", "seed", "v8-flags", "env-file", "ext"},
	},
	"lua": {
		CodeShort:   "e",
		ValuedShort: "l",
	},
}

// Interpreter returns the command-line option specification for family (python, node, perl, ruby, php, bun, deno, lua).
func Interpreter(family string) InterpreterSpec {
	return interpreterSpecs[family]
}

// AttachedEnd returns the next cluster offset in arg after the short option at j, skipping any optional inline value attached in the same
// word (such as perl -i.bak/-F:/-MFoo/-xdir/-V:name/-CSDA/-Dtls/-0x1F/-d:Mod, ruby -i.bak/-Fpat/-xdir/-Ke/-W:no-deprecated, or python -m).
func AttachedEnd(family, arg string, j int) int {
	rest := arg[j+1:]
	span := func(text, set string) int { return len(arg) - len(strings.TrimLeft(text, set)) }
	switch family + arg[j:j+1] {
	case "pythonm", "perli", "perlF", "perlm", "perlM", "perlx", "perlV", "rubyi", "rubyF", "rubyx":
		return len(arg)
	case "perlC":
		return span(rest, "IOEioALaSD0123456789")
	case "perlD":
		return span(rest, "_0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	case "perl0":
		if rest != "" && (rest[0] == 'x' || rest[0] == 'X') {
			return span(rest[1:], "0123456789abcdefABCDEF")
		}
		return span(rest, "01234567")
	case "perld":
		rest = strings.TrimPrefix(rest, "t")
		if rest != "" && (rest[0] == ':' || rest[0] == '=') {
			return len(arg)
		}
		return len(arg) - len(rest)
	case "rubyK":
		return min(j+2, len(arg))
	case "rubyW":
		if strings.HasPrefix(rest, ":") {
			return len(arg)
		}
	}
	return j + 1
}
