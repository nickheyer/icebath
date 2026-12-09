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

// Options that run code given on the command line, by family
var execFlags = map[string]map[string]bool{
	"python": strs.Set("-c"), "node": strs.Set("-e", "--eval", "-p", "--print"), "perl": strs.Set("-e", "--eval"), "ruby": strs.Set("-e"),
	"php": strs.Set("-r"), "powershell": strs.Set("-command", "-c", "-file", "-f"), "bun": strs.Set("-e", "--eval"), "deno": strs.Set("eval", "-e", "--eval"),
}

// Interpreter options that take a value, by family
var interpreterArgOptions = map[string]map[string]bool{
	"python": strs.Set("-W", "-X", "--check-hash-based-pycs"),
	"node": strs.Set("-C", "--conditions", "--cpu-prof-dir", "--diagnostic-dir", "--icu-data-dir", "--import", "--loader", "--openssl-config",
		"--require", "--title"),
	"perl": strs.Set("-0", "-F", "-I", "-M", "-m", "-x"), "ruby": strs.Set("-C", "-E", "-F", "-I", "-K", "-r"), "php": strs.Set("-c", "-d", "-z"),
	"powershell": strs.Set("-configurationname", "-custompipename", "-executionpolicy", "-inputformat", "-outputformat", "-settingsfile",
		"-version", "-windowstyle", "-workingdirectory"),
	"bun": strs.Set("--config", "--cwd", "--env-file", "--preload", "--require"), "deno": strs.Set("-L", "--log-level"),
}

// Options of read only tools that run another program
var programFlags = map[string]map[string]bool{
	"sort": strs.Set("--compress-program"), "rg": strs.Set("--pre", "--hostname-bin"), "ag": strs.Set("--pager"), "man": strs.Set("--pager", "--html", "-P", "-H"),
}

// Long options of the read only tools that take a value, so the word after them is data, not another option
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

// Short option letters of the read only tools that take a value
var programShortArgLetters = map[string]string{"rg": "efEmjgdtTABCMr", "sort": "koStT", "man": "CRLmMSserEPp", "ag": "gGmpW"}

var (
	// Shell invocation options that take a value, and the letters a short option bundle may hold
	bashArgOptions = strs.Set("-O", "+O", "-o", "+o", "--init-file", "--rcfile")
	bashLetters    = "ilrsDcabefhkmnptuvxBCEHPTOo"
	// Commands that run shell text they are given
	carriers = strs.Set("eval", "sh", "bash", "zsh", "ksh", "dash", "source", ".")
)

// Deepest eval chain whose code is read: each nested eval rereads the rest of the command, so every level is a full rescan
const maxEvalNesting = 8

// Interpreter family a program word names, empty when it names none
func interpreterFamily(word string) string {
	name := pythonLowerName(shell.Base(word))
	for _, entry := range interpreters {
		if entry.re.MatchString(name) {
			return entry.family
		}
	}
	return ""
}

// Interpreter option that runs code from the command line, empty when none is given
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
			// Deno runs inline code through a bare eval subcommand, the first word after its global options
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
		// -Wonce and ruby -rjson attach a value to their option: they are no bundle holding an execution flag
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

// Whether every letter of s is one of the allowed
func onlyLetters(s, allowed string) bool {
	for _, r := range s {
		if !strings.ContainsRune(allowed, r) {
			return false
		}
	}
	return true
}

// Whether a shell is given -c, and the text -c runs when there is any. A shell keeps reading its invocation options after the c, so the
// whole option prefix is read first (its values, -- and +c included) and the first word after it is the command text: sh -c -x cmd,
// bash -c -o nounset cmd and bash -c -- cmd all run cmd
func bashExecPayload(args []string) (found bool, payload string, has bool) {
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if !strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+") {
			break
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
		// Option letters are case sensitive, so only the documented alphabet makes a bundle: -Wc is no shell option
		if !onlyLetters(letters, bashLetters) {
			i++
			continue
		}
		found = found || strings.Contains(letters, "c")
		i++
		if strings.ContainsAny(letters, "Oo") {
			i++
		}
	}
	if found && i < len(args) {
		return true, args[i], true
	}
	return found, "", false
}

// Option of a read only tool that runs a program, and the program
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
			// The option owns its program whatever it looks like: the tools run a dash-led program rather than read it as an option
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
			// In a short bundle the first letter that takes a value owns the rest of the word, or the next word when it comes last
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

// Script text a PowerShell -Command or -c runs: every word after it joined by spaces, as PowerShell joins them, so commands after its
// first one reach the command position rules. -File and -f run a path, and a word that is no option is the script itself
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

// Way a command runs code it carries, and that code when it is there
type finding struct {
	description string
	payload     string
	has         bool
}

// Ways the command runs code it carries: interpreter flags and heredocs, shell -c, programs read only tools run. Read as they are asked
// for, so a caller that stops at one spends no budget on the rest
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

// Shell code eval runs: its words joined by spaces. eval takes no options, so only a leading -- is its own
func evalPayload(args []string) string {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	return strings.Join(args, " ")
}

// Hands the code each eval of the command gives back to the shell to each until it returns false. Each eval is read to the end of its
// own command, so the words of an outer command around a $(eval ...) are not its code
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

// Code the command runs and the eval depth it runs at
type payload struct {
	text  string
	depth int
}

// Code of each program bearing option and each eval of the source. Eval code is one level deeper; past maxEvalNesting it is left unread
// and the source goes into capped, so the caller refuses what it could not read
func nestedPayloads(l shell.Lexer, source string, depth int, capped *[]string) []payload {
	return slices.Collect(nestedPayloadSeq(l, source, depth, capped))
}

// The payloads of nestedPayloads, read as they are asked for; the source goes into capped only when the caller reads them all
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

// Whether a command position word is one that runs shell text it is given, so quoted text in the command is code rather than prose
func hasCarrier(l shell.Lexer, command string) bool {
	for ws := range l.CommandWords(command) {
		if carriers[pythonLowerName(shell.Base(l.Deobfuscate(ws.Word)))] {
			return true
		}
	}
	return false
}
