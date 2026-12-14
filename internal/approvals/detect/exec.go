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
}

// Options that execute inline code from the command line, keyed by family.
var execFlags = map[string]map[string]bool{
	"python": strs.Set("-c"), "node": strs.Set("-e", "--eval", "-p", "--print"), "perl": strs.Set("-e", "--eval"), "ruby": strs.Set("-e"),
	"php": strs.Set("-r"), "powershell": strs.Set("-command", "-c", "-file", "-f"), "bun": strs.Set("-e", "--eval"), "deno": strs.Set("eval", "-e", "--eval"),
}

// Interpreter options that consume a separate argument, keyed by family.
var interpreterArgOptions = map[string]map[string]bool{
	"python": strs.Set("-W", "-X", "--check-hash-based-pycs"),
	"node": strs.Set("-C", "--conditions", "--cpu-prof-dir", "--diagnostic-dir", "--icu-data-dir", "--import", "--loader", "--openssl-config",
		"--require", "--title"),
	"perl": strs.Set("-0", "-F", "-I", "-M", "-m", "-x"), "ruby": strs.Set("-C", "-E", "-F", "-I", "-K", "-r"), "php": strs.Set("-c", "-d", "-z"),
	"powershell": strs.Set("-configurationname", "-custompipename", "-executionpolicy", "-inputformat", "-outputformat", "-settingsfile",
		"-version", "-windowstyle", "-workingdirectory"),
	"bun": strs.Set("--config", "--cwd", "--env-file", "--preload", "--require"), "deno": strs.Set("-L", "--log-level"),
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

var (
	// Shell invocation flags that take an argument, and valid short-option cluster letters.
	bashArgOptions = strs.Set("-O", "+O", "-o", "+o", "--init-file", "--rcfile")
	bashLetters    = "ilrsDcabefhkmnptuvxBCEHPTOo"
	// Commands that execute shell code passed as arguments.
	carriers = strs.Set("eval", "sh", "bash", "zsh", "ksh", "dash", "source", ".")
)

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

// execFlag returns the inline code-execution flag for fam in args, or empty if none is present.
func execFlag(fam string, args []string) string {
	flags, withArg := execFlags[fam], interpreterArgOptions[fam]
	powershell := fam == "powershell"
	skip := false
	for _, arg := range args {
		if skip {
			skip = false
			continue
		}
		if arg == "--" || !powershell && !strings.HasPrefix(arg, "-") {
			// Deno accepts inline code via a bare eval subcommand after global options.
			if fam == "deno" && pythonLowerName(arg) == "eval" {
				return "eval"
			}
			break
		}
		option, _, equals := strings.Cut(arg, "=")
		comparable := option
		if powershell {
			comparable = pythonLowerName(option)
		}
		if flags[comparable] {
			return comparable
		}
		// Attached option values like -Wonce or ruby -rjson are not flag clusters.
		attached := false
		for short := range withArg {
			if strings.HasPrefix(short, "-") && !strings.HasPrefix(short, "--") && strings.HasPrefix(option, short) && len(option) > len(short) {
				attached = true
				break
			}
		}
		if !powershell && !strings.HasPrefix(option, "--") && utf8.RuneCountInString(option) > 2 && !attached {
			for _, letter := range option[1:] {
				if flags["-"+string(letter)] {
					return "-" + string(letter)
				}
			}
		}
		skip = withArg[comparable] && !equals
	}
	return ""
}

// onlyLetters reports whether every rune in s appears in allowed.
func onlyLetters(s, allowed string) bool {
	for _, r := range s {
		if !strings.ContainsRune(allowed, r) {
			return false
		}
	}
	return true
}

// bashOptionCursor scans leading shell flags on args, reporting whether -c/--command was seen, any inline --command=value payload,
// and the index of the first positional argument after options.
func bashOptionCursor(args []string) (commandFlag bool, inline string, hasInline bool, pos int) {
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if !strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+") || arg == "-" || arg == "+" {
			break
		}
		if arg == "--command" {
			commandFlag = true
			i++
			break
		}
		if value, ok := strings.CutPrefix(arg, "--command="); ok {
			return true, value, true, i + 1
		}
		if bashArgOptions[arg] {
			i += 2
			continue
		}
		if strings.HasPrefix(arg, "--") {
			i++
			continue
		}
		letters := arg[1:]
		// Short option letters are case-sensitive, so non-shell flags like -Wc are not shell clusters.
		if !onlyLetters(letters, bashLetters) {
			i++
			continue
		}
		hasC := strings.Contains(letters, "c")
		commandFlag = commandFlag || hasC
		i++
		if strings.ContainsAny(letters, "Oo") {
			i++
		}
		if hasC {
			break
		}
	}
	return commandFlag, "", false, i
}

// bashExecPayload checks whether shell arguments include -c or --command and extracts the command payload after option flags.
func bashExecPayload(args []string) (found bool, payload string, has bool) {
	commandFlag, inline, hasInline, i := bashOptionCursor(args)
	if hasInline {
		return true, inline, true
	}
	if commandFlag && i < len(args) {
		return true, args[i], true
	}
	return commandFlag, "", false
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

// powershellPayload extracts the script joined from arguments after PowerShell -Command/-c; -File/-f runs a script file.
func powershellPayload(args []string) (string, bool) {
	skip := false
	for i, arg := range args {
		if skip {
			skip = false
			continue
		}
		option := pythonLowerName(arg)
		if option == "-command" || option == "-c" {
			payload := strings.Join(args[i+1:], " ")
			return payload, payload != ""
		}
		if option == "-file" || option == "-f" || !strings.HasPrefix(option, "-") {
			return "", false
		}
		skip = interpreterArgOptions["powershell"][option]
	}
	return "", false
}

// finding describes an inline execution vector and its optional payload.
type finding struct {
	description string
	payload     string
	has         bool
}

// execFindings lazily yields inline execution findings (interpreter flags, heredocs, shell -c, and tool exec flags).
func execFindings(l shell.Lexer, command string) iter.Seq[finding] {
	return func(yield func(finding) bool) {
		for segment := range l.Segments(command) {
			for ws := range l.CommandWords(segment) {
				executable := l.Deobfuscate(ws.Word)
				tokens, ok := shell.SegmentTokens(segment, ws.Start)
				name := pythonLowerName(shell.Base(executable))
				fam := interpreterFamily(executable)
				if !ok {
					if (fam != "" || programFlags[name] != nil) && !yield(finding{description: MalformedExec}) {
						return
					}
					continue
				}
				if len(tokens) == 0 {
					continue
				}
				args := tokens[1:]
				switch {
				case fam != "" && execFlag(fam, args) != "":
					f := finding{description: "script execution via -e/-c flag"}
					if fam == "powershell" {
						f.payload, f.has = powershellPayload(args)
					}
					if !yield(f) {
						return
					}
				case fam != "" && slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "<<") }):
					if !yield(finding{description: "script execution via heredoc"}) {
						return
					}
				default:
					if shell.Shells[name] {
						if found, payload, has := bashExecPayload(args); found && !yield(finding{"shell command via -c/-lc flag", payload, has}) {
							return
						}
					}
					if programFlags[name] != nil {
						if option, program, ok := programFlag(name, args); ok &&
							!yield(finding{"arbitrary program execution via " + name + " " + option, program, true}) {
							return
						}
					}
				}
			}
		}
	}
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
	for segment := range l.Segments(command) {
		for ws := range l.CommandWords(segment) {
			if pythonLowerName(shell.Base(l.Deobfuscate(ws.Word))) != "eval" {
				continue
			}
			tokens, ok := shell.SegmentTokens(l.CommandAt(segment, ws.Start), 0)
			if !ok || len(tokens) == 0 {
				continue
			}
			if code := evalPayload(tokens[1:]); code != "" && !each(code) {
				return
			}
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
		if carriers[pythonLowerName(shell.Base(l.Deobfuscate(ws.Word)))] {
			return true
		}
	}
	return false
}
