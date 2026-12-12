package detect

import (
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shell syntax words that may precede the executed command in a split segment (if true; then kill N; fi), peeled for the PID check.
var syntaxPrefixes = strs.Set("then", "do", "else", "elif", "if", "while", "until", "!", "{", "time")

// Matches a redirection operator at the start of a word, longest first, so a here-string word is not read as an argument.
var redirectOp = regexp.MustCompile(`^\d*(?:<<<|<<-|<<|<>|>>|>\||<|>)`)

var (
	killListing     = strs.Set("-l", "-L", "--list", "--table")
	killSignalValue = strs.Set("-s", "-n", "--signal")
)

// Stop-Process parameters that take a value, the WhatIf switch spellings, and the parameters that take none.
var (
	stopValueParams = strs.Set("-id", "-name", "-n", "-processname", "-inputobject")
	whatifSwitches  = strs.Set("-whatif", "-wi", "-whatif:$true", "-wi:$true")
	stopSwitches    = strs.Set("-whatif", "-wi", "-whatif:$true", "-wi:$true", "-force", "-passthru", "-confirm", "-cf", "-verbose", "-vb",
		"-debug", "-db")
	previewCommands = strs.Set("stop-process", "spps", "kill")
)

// Anything that disqualifies a Stop-Process preview wherever it appears, quoted or not: line breaks other than space and tab,
// statement and pipeline separators, call or background ampersands, blocks, subexpressions, splats, backtick escapes, comments,
// redirections, double dashes, Unicode dashes and quotes, and a nested PowerShell.
var previewDisqualifier = regexp.MustCompile("(?i)[\\x{0b}\\x{0c}\\r\\n\\x{1c}-\\x{1f}\\x{85}\\x{a0}\\x{1680}\\x{2000}-\\x{200a}\\x{2028}\\x{2029}" +
	"\\x{202f}\\x{205f}\\x{3000}]|[;|&{}()@$#`,%\\\\<>\\x{2010}-\\x{201f}]|--|powershell|pwsh")

// Matches a colon-bound WhatIf or a prefix of it: only :$true previews, while :$false or :0 run the stop.
var whatifBound = regexp.MustCompile(`(?i)-(?:wh[a-z]*|wi):`)

// Command-substitution bodies (backticks and $(...), double-quoted ones included) run as commands; matched on raw text, so a single-quoted
// literal over-blocks, which is harmless for a kill naming the gateway.
var substitution = regexp.MustCompile("`([^`]*)`|\\$\\(([^()]*)\\)")

// Wrappers whose payload is a command string run in the same process namespace, with the options that introduce it (nil: every
// operand).
var stringRunners = map[string][]string{"eval": nil, "powershell": {"-c", "-command"}, "pwsh": {"-c", "-command"}, "cmd": {"/c", "/k"}}

// Separators of a PowerShell comma list split across words.
var commaSpace = regexp.MustCompile(`\s*,\s*`)

// targetsPID reports whether an executed kill, taskkill, or Stop-Process names pid literally. Dynamic process ids ($(pgrep ...), $PPID)
// are not resolved. Command substitutions are rescanned by this check alone, and eval, powershell -c and cmd /c payloads go to rescan
// so the full walk opens their shell payloads and scripts too.
func targetsPID(command string, pid, depth int, rescan func(string) bool) bool {
	if rescan == nil {
		rescan = func(text string) bool { return targetsPID(text, pid, depth+1, nil) }
	}
	// Only the top-level command can be a preview: a nested payload, script or substitution never is.
	preview := depth == 0 && whatifPreview(command)
	command = terminal.StripInertHeredocs(command)
	if depth < maxScriptDepth {
		for _, match := range substitution.FindAllStringSubmatchIndex(command, -1) {
			start, end := match[2], match[3]
			if start < 0 {
				start, end = match[4], match[5]
			}
			if start >= 0 && targetsPID(command[start:end], pid, depth+1, nil) {
				return true
			}
		}
	}
	for _, segment := range lifecycleSegments(command) {
		offset := 0
		for offset < len(segment) {
			token := segment[offset]
			if syntaxPrefixes[token] {
				if token == "time" && offset+1 < len(segment) && segment[offset+1] == "-p" {
					offset += 2
				} else {
					offset++
				}
				continue
			}
			if at := redirectOp.FindStringIndex(token); at != nil {
				if at[1] == len(token) {
					offset += 2
				} else {
					offset++
				}
				continue
			}
			break
		}
		segment = segment[min(offset, len(segment)):]
		index, ok := executedIndex(segment)
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.ToLower(executableName(segment[index])), ".exe")
		if name == "spps" {
			name = "stop-process"
		}
		args := segment[index+1:]
		switch {
		case name == "kill" && killTargetsPID(args, pid):
			return true
		case (name == "taskkill" || name == "stop-process") && windowsTargetsPID(name, args, pid, preview):
			return true
		}
		if flags, runner := stringRunners[name]; runner && depth < maxScriptDepth {
			if payload := runnerPayload(flags, args); payload != "" && rescan(payload) {
				return true
			}
		}
	}
	return false
}

// nonlethal reports whether a signal spec leaves the gateway running: 0 sends nothing and SIGUSR2 dumps its stacks.
func nonlethal(spec string) bool {
	return slices.Contains(harmlessSignals(), strings.TrimPrefix(strings.ToUpper(spec), "SIG"))
}

// nonlethalOption reports whether a kill option is a harmless signal: -0, -s0, --signal=0, -USR2, -SIGUSR2, -sUSR2 or the number.
func nonlethalOption(arg string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	if nonlethal(strings.TrimLeft(strings.TrimPrefix(arg, "--signal="), "-")) {
		return true
	}
	return (strings.HasPrefix(arg, "-s") || strings.HasPrefix(arg, "-n")) && nonlethal(arg[2:])
}

// pidOperand reports whether token names pid: N, +N, or, when group is set, the process-group target -N, since the supervised gateway
// leads its own process group.
func pidOperand(token string, pid int, group bool) bool {
	if strings.HasPrefix(token, "+") || group && strings.HasPrefix(token, "-") {
		token = token[1:]
	}
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r < '0' || r > '9' }) {
		return false
	}
	return strings.TrimLeft(token, "0") == strconv.Itoa(pid)
}

// anyPID reports whether any token names pid as a process or process-group target.
func anyPID(tokens []string, pid int) bool {
	return slices.ContainsFunc(tokens, func(token string) bool { return pidOperand(token, pid, true) })
}

// signalNumber reports whether arg is a numeric POSIX signal option (-0..-64) rather than a large PGID operand.
func signalNumber(arg string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	n, err := strconv.Atoi(arg[1:])
	return err == nil && n >= 0 && n <= 64
}

// killTargetsPID reports whether POSIX kill with args signals pid; listings and harmless signals send nothing. A -N is a signal number
// until a signal or -- was given, and a process-group target after that. Multiple signal options track across option arguments so an
// earlier nonlethal signal (-0, -s 0) cannot hide a later lethal signal (-9, -s 9), and a lethal signal is never cancelled by a later -0.
func killTargetsPID(args []string, pid int) bool {
	given, harmless, lethal, targeted := false, false, false, false
	for position := 0; position < len(args); {
		arg := args[position]
		switch {
		case arg == "--":
			targeted = targeted || anyPID(args[position+1:], pid)
			return targeted && (lethal || !harmless)
		case !lethal && killListing[arg]:
			return false
		case !lethal && nonlethalOption(arg):
			harmless = true
			given = true
			position++
			continue
		case killSignalValue[arg]:
			next := ""
			if position+1 < len(args) {
				next = args[position+1]
			}
			if !lethal && nonlethal(next) {
				harmless = true
			} else {
				harmless = false
				lethal = true
			}
			given = true
			position += 2
			continue
		case !lethal && harmless && signalNumber(arg):
			harmless = false
			lethal = true
			given = true
			position++
			continue
		case pidOperand(arg, pid, given):
			targeted = true
			position++
			continue
		}
		if at := redirectOp.FindStringIndex(arg); at != nil {
			if at[1] == len(arg) {
				position += 2
			} else {
				position++
			}
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			// The first operand ends option parsing: every later word is a target.
			targeted = targeted || anyPID(args[position+1:], pid)
			return targeted && (lethal || !harmless)
		}
		if !nonlethalOption(arg) {
			harmless = false
			lethal = true
		}
		given = true
		position++
	}
	return targeted && (lethal || !harmless)
}

var taskkillValueFlags = strs.Set("/u", "-u", "/p", "-p", "/fi", "-fi", "/pid", "-pid", "/im", "-im")

// localSystem reports whether host names this machine (empty, ".", localhost, loopback/unspecified IP, or local host name).
func localSystem(host string) bool {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	if host == "" || host == "localhost" || host == "localhost.localdomain" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if stripped, ok := strings.CutPrefix(host, "["); ok {
		host = strings.TrimSuffix(stripped, "]")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		return addr.IsLoopback() || addr.IsUnspecified()
	}
	if me, err := os.Hostname(); err == nil && me != "" {
		if strings.EqualFold(host, me) {
			return true
		}
		if short, _, ok := strings.Cut(me, "."); ok && strings.EqualFold(host, short) {
			return true
		}
	}
	if comp := os.Getenv("COMPUTERNAME"); comp != "" && strings.EqualFold(host, comp) {
		return true
	}
	return false
}

// taskkillRemote reports whether lowered taskkill arguments specify a non-local /S target host and no local /S target.
func taskkillRemote(lowered []string) bool {
	remote := false
	for i := 0; i < len(lowered); i++ {
		flag, inline, colon := strings.Cut(lowered[i], ":")
		switch {
		case flag == "/s" || flag == "-s":
			host := inline
			if !colon {
				if i+1 >= len(lowered) {
					return false
				}
				host = lowered[i+1]
				i++
			}
			if localSystem(host) {
				return false
			}
			remote = true
		case taskkillValueFlags[flag] && !colon:
			i++
		}
	}
	return remote
}

// windowsTargetsPID reports whether taskkill /PID n (local only: /S names another host) or Stop-Process -Id n signals pid, including
// /PID:n, -Id:n, comma lists split across words, and Stop-Process's positional id. A whole-command -WhatIf preview signals nothing.
func windowsTargetsPID(name string, args []string, pid int, preview bool) bool {
	args = strings.Fields(commaSpace.ReplaceAllString(strings.Join(args, " "), ","))
	lowered := make([]string, len(args))
	for i, arg := range args {
		lowered[i] = strings.ToLower(arg)
	}
	if name == "stop-process" && preview || name == "taskkill" && taskkillRemote(lowered) {
		return false
	}
	flags := []string{"-id"}
	if name == "taskkill" {
		flags = []string{"/pid", "-pid"}
	}
	var values []string
	for position := 0; position < len(args); position++ {
		flag, inline, colon := strings.Cut(lowered[position], ":")
		switch {
		case slices.Contains(flags, flag) && colon:
			values = append(values, inline)
		case slices.Contains(flags, flag) && position+1 < len(args):
			values = append(values, args[position+1])
		case name == "stop-process" && !strings.HasPrefix(lowered[position], "-"):
			// A bare word after an unlisted option may be that option's value, so scanning continues.
			values = append(values, args[position])
		}
		if name == "stop-process" && stopValueParams[flag] && !colon {
			position++
		}
	}
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			if pidOperand(part, pid, false) {
				return true
			}
		}
	}
	return false
}

// previewWord is a space- or tab-separated word of a raw command and whether it holds a quote.
type previewWord struct {
	text   string
	quoted bool
}

// previewWords splits a raw command on spaces and tabs only, returning false when a quote is unbalanced.
func previewWords(command string) ([]previewWord, bool) {
	var words []previewWord
	var current strings.Builder
	quote, quoted := rune(0), false
	for _, r := range command {
		if quote != 0 || r != ' ' && r != '\t' {
			switch {
			case quote == 0 && (r == '\'' || r == '"'):
				quote, quoted = r, true
			case r == quote:
				quote = 0
			}
			current.WriteRune(r)
			continue
		}
		if current.Len() > 0 {
			words = append(words, previewWord{current.String(), quoted})
			current.Reset()
			quoted = false
		}
	}
	if quote != 0 {
		return nil, false
	}
	if current.Len() > 0 {
		words = append(words, previewWord{current.String(), quoted})
	}
	return words, true
}

// whatifPreview reports whether the whole raw command is one Stop-Process ... -WhatIf statement, a preview that signals nothing: no
// disqualifier anywhere, the first word is Stop-Process, spps or kill, every colon-bound WhatIf is :$true, and -WhatIf or -wi is an
// unquoted word that does not follow a parameter taking a value.
func whatifPreview(command string) bool {
	words, ok := previewWords(command)
	if !ok || len(words) == 0 || words[0].quoted || !previewCommands[strings.ToLower(words[0].text)] {
		return false
	}
	for _, word := range words {
		if whatifSwitches[strings.ToLower(word.text)] {
			continue
		}
		if whatifBound.MatchString(word.text) || previewDisqualifier.MatchString(word.text) {
			return false
		}
	}
	for i := 1; i < len(words); i++ {
		previous, word := strings.ToLower(words[i-1].text), words[i]
		// -X: v binds the next word to X even when it looks like a parameter.
		afterValue := strings.HasPrefix(previous, "-") && (strings.HasSuffix(previous, ":") || !strings.Contains(previous, ":") && !stopSwitches[previous])
		if !word.quoted && whatifSwitches[strings.ToLower(word.text)] && !afterValue {
			return true
		}
	}
	return false
}

// runnerPayload returns the command text a string runner hands to a parser, or "".
func runnerPayload(flags, args []string) string {
	if flags == nil {
		return strings.Join(args, " ")
	}
	for i, arg := range args {
		if slices.Contains(flags, strings.ToLower(arg)) {
			return strings.Join(args[i+1:], " ")
		}
	}
	return ""
}
