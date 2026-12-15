package shell

import (
	"encoding/base64"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

// psSwitch is one PowerShell command-line switch, accepting any prefix of name at least as long as least. kind is command, file or
// encoded for the switches that say what runs, valued for a switch that takes the next word, and "" for a flag.
type psSwitch struct {
	name, least, kind string
}

// PowerShell 7 (pwsh) switches in the order its parser matches them.
var pwshSwitches = []psSwitch{
	{"help", "h", ""}, {"?", "?", ""}, {"login", "l", ""}, {"noexit", "noe", ""}, {"noprofile", "nop", ""}, {"nologo", "nol", ""},
	{"noninteractive", "noni", ""}, {"socketservermode", "so", ""}, {"servermode", "s", ""}, {"namedpipeservermode", "nam", ""},
	{"sshservermode", "sshs", ""}, {"interactive", "i", ""}, {"configurationfile", "configurationfile", "valued"},
	{"configurationname", "config", "valued"}, {"custompipename", "cus", "valued"}, {"command", "c", "command"},
	{"commandwithargs", "cwa", "command"}, {"windowstyle", "w", "valued"}, {"file", "f", "file"}, {"executionpolicy", "ex", "valued"},
	{"ep", "ep", "valued"}, {"encodedcommand", "e", "encoded"}, {"ec", "e", "encoded"}, {"encodedarguments", "encodeda", "valued"},
	{"ea", "ea", "valued"}, {"settingsfile", "settings", "valued"}, {"inputformat", "inp", "valued"}, {"if", "if", "valued"},
	{"outputformat", "o", "valued"}, {"of", "o", "valued"}, {"workingdirectory", "wo", "valued"}, {"wd", "wd", "valued"},
	{"version", "v", ""},
}

// Windows PowerShell 5.1 (powershell.exe) switches in the order its parser matches them. -Version and -PSConsoleFile take a value
// there, unlike pwsh's -Version flag.
var windowsPowerShellSwitches = []psSwitch{
	{"help", "h", ""}, {"?", "?", ""}, {"noexit", "noe", ""}, {"importsystemmodules", "imp", ""}, {"showinitialprompt", "show", ""},
	{"noprofile", "nop", ""}, {"nologo", "nol", ""}, {"noninteractive", "noni", ""}, {"servermode", "s", ""},
	{"namedpipeservermode", "nam", ""}, {"interactive", "i", ""}, {"configurationname", "config", "valued"}, {"command", "c", "command"},
	{"windowstyle", "w", "valued"}, {"file", "f", "file"}, {"executionpolicy", "ex", "valued"}, {"ep", "ep", "valued"},
	{"encodedcommand", "e", "encoded"}, {"ec", "e", "encoded"}, {"encodedarguments", "encodeda", "valued"}, {"ea", "ea", "valued"},
	{"sta", "st", ""}, {"mta", "mta", ""}, {"outputformat", "o", "valued"}, {"of", "o", "valued"}, {"inputformat", "in", "valued"},
	{"if", "if", "valued"}, {"version", "v", "valued"}, {"psconsolefile", "ps", "valued"},
}

// Leading characters PowerShell accepts before a switch name.
var powershellDashes = []string{"-", "–", "—", "―"}

// PowerShellName reports whether word names PowerShell (pwsh or powershell, any case, any folder, with or without .exe) and returns
// the lowercased name without .exe.
func PowerShellName(word string) (string, bool) {
	name := strings.TrimSuffix(lowerName(lastPiece(word)), ".exe")
	return name, name == "pwsh" || name == "powershell"
}

// powershellSwitch classifies word using Windows PowerShell 5.1 (windows=true) or pwsh rules: a leading '-', '/', or Unicode dash with
// an optional second dash followed by any case-insensitive switch prefix. Returns command, file, encoded, valued, "" (other known flag),
// unknown (unrecognized switch), or end ('--'), plus matched=false for positional operands (-Command on powershell.exe, -File on pwsh)
// and full as the canonical switch name (or "").
func powershellSwitch(word string, windows bool) (kind string, ok bool, full string) {
	key, ok := strings.CutPrefix(word, "/")
	for _, dash := range powershellDashes {
		if trimmed, cut := strings.CutPrefix(word, dash); cut && !ok {
			key, ok = trimmed, true
		}
	}
	if !ok {
		return positional(windows), false, ""
	}
	for _, dash := range powershellDashes {
		if trimmed, cut := strings.CutPrefix(key, dash); cut {
			key = trimmed
			break
		}
	}
	if key == "" {
		return "end", true, ""
	}
	table := pwshSwitches
	if windows {
		table = windowsPowerShellSwitches
	}
	key = lowerName(key)
	for _, s := range table {
		if strings.HasPrefix(s.name, key) && len(key) >= len(s.least) {
			return s.kind, true, s.name
		}
	}
	return "unknown", true, ""
}

// positional returns what a first operand is: the -Command string for powershell.exe and the -File script for pwsh.
func positional(windows bool) string {
	if windows {
		return "command"
	}
	return "file"
}

// PowerShellRun represents one parsed interpretation for a PowerShell command line. Kind is command, file, encoded, or "" (no execution),
// and At is the args index where its value words begin (-Command text, -File path, or encoded command). Colon-attached switches
// (-Command:dir, -File:x.ps1, -ec:BASE64) set Joined and store the inline prefix in Attached, followed by args[At:]. Value returns all value words.
type PowerShellRun struct {
	Kind string
	At   int
	// Attached is the value written in the switch's own word, after its colon, when Joined is set.
	Attached string
	Joined   bool
	// Guess reports that the reading rests on a guess about a switch the table does not know.
	Guess bool
}

// Value returns the run's value words: any colon-attached prefix followed by args[At:].
func (r PowerShellRun) Value(args []string) []string {
	rest := args[min(r.At, len(args)):]
	if r.Joined {
		return append([]string{r.Attached}, rest...)
	}
	return rest
}

// PowerShellRuns parses a PowerShell command line across all flag/value interpretations for unknown switches so unrecognized options never
// hide -Command text. Words after '--' start positional operands, and colon switches are evaluated both verbatim and split into switch plus
// attached value (-ec:BASE64). A single forward pass evaluates each switch position once in linear time.
func PowerShellRuns(name string, args []string) []PowerShellRun {
	runs, _ := powershellRead(name, args)
	return runs
}

// PowerShellEncoded reports whether a PowerShell invocation passes base64-encoded commands or script arguments under any switch
// interpretation (-EncodedCommand or -EncodedArguments under any accepted prefix or alias like -e/-ec/-en/-enc/-encodeda/-ea, separate or colon-attached).
func PowerShellEncoded(name string, args []string) bool {
	runs, arguments := powershellRead(name, args)
	return arguments || slices.ContainsFunc(runs, func(r PowerShellRun) bool { return r.Kind == "encoded" })
}

// powershellRead is PowerShellRuns, and also reports whether some reading holds an -EncodedArguments switch.
func powershellRead(name string, args []string) (out []PowerShellRun, encodedArguments bool) {
	name, _ = PowerShellName(name)
	windows := strings.HasPrefix(name, "powershell")
	type place struct {
		kind, at int
		attached string
		joined   bool
	}
	added := map[place]int{}
	kinds := map[string]int{"": 0, "command": 1, "file": 2, "encoded": 3}
	add := func(r PowerShellRun) {
		key := place{kinds[r.Kind], r.At, r.Attached, r.Joined}
		if at, ok := added[key]; ok {
			out[at].Guess = out[at].Guess && r.Guess
			return
		}
		added[key] = len(out)
		out = append(out, r)
	}
	// reach[i] is set when a reading reaches word i at the start of a switch, and guessed[i] when every reading that does rests on a
	// guess.
	reach, certain := make([]bool, len(args)+1), make([]bool, len(args)+1)
	reach[0], certain[0] = true, true
	mark := func(i int, sure bool) {
		if i <= len(args) {
			reach[i] = true
			certain[i] = certain[i] || sure
		}
	}
	encodes := func(full string) bool { return full == "encodedarguments" || full == "ea" }
	for i := 0; i <= len(args); i++ {
		if !reach[i] {
			continue
		}
		guess := !certain[i]
		if i == len(args) {
			add(PowerShellRun{Kind: "", At: len(args), Guess: guess})
			break
		}
		kind, ok, full := powershellSwitch(args[i], windows)
		encodedArguments = encodedArguments || ok && encodes(full)
		// pwsh takes a word that starts with / for a switch on Windows and for the script's path everywhere else, where every
		// absolute path starts with one (a script with a pwsh shebang line is run this way). The command line does not say which
		// system reads it, so the word is read both ways.
		if ok && !windows && strings.HasPrefix(args[i], "/") && len(args[i]) > 1 {
			add(PowerShellRun{Kind: "file", At: i, Guess: guess})
		}
		// A switch with its value attached by a colon, read beside the word as written.
		if head, value, joined := strings.Cut(args[i], ":"); ok && joined {
			switch attached, isSwitch, whole := powershellSwitch(head, windows); {
			case !isSwitch || attached == "end":
			case attached == "command" || attached == "file" || attached == "encoded":
				add(PowerShellRun{Kind: attached, At: i + 1, Attached: value, Joined: true, Guess: guess})
			default:
				// Colon-assigned flags (-NoProfile:$false), valued switches with inline values, and unknown switches all advance cleanly to the next word.
				encodedArguments = encodedArguments || encodes(whole)
				mark(i+1, false)
			}
		}
		switch {
		case !ok:
			add(PowerShellRun{Kind: kind, At: i, Guess: guess})
		case kind == "command" || kind == "file" || kind == "encoded":
			add(PowerShellRun{Kind: kind, At: i + 1, Guess: guess})
		case kind == "end":
			add(PowerShellRun{Kind: positional(windows), At: i + 1, Guess: true})
		case kind == "unknown":
			mark(i+1, false)
			mark(i+2, false)
		case kind == "valued":
			mark(i+2, !guess)
		default:
			mark(i+1, !guess)
		}
	}
	return out, encodedArguments
}

// PowerShellScripts returns every inline script PowerShell may execute across switch interpretations (see PowerShellCode).
func PowerShellScripts(name string, args []string) []string {
	scripts, _ := PowerShellCode(name, args)
	return scripts
}

// PowerShellCode extracts inline scripts across all switch interpretations: joined -Command words (or positional operands for
// powershell.exe, where -Command is the default) plus decoded -EncodedCommand text. -File and pwsh positional operands do not execute
// inline code. Undecodable encoded commands are reported in unknown.
func PowerShellCode(name string, args []string) (scripts []string, unknown string) {
	for _, run := range PowerShellRuns(name, args) {
		script := ""
		value := run.Value(args)
		switch {
		case run.Kind == "command":
			script = strings.Join(value, " ")
		case run.Kind == "encoded" && len(value) > 0:
			decoded, ok := PowerShellDecoded(value[0])
			if !ok {
				unknown = "an encoded PowerShell command that failed to decode"
				continue
			}
			script = decoded
		}
		if script != "" && !slices.Contains(scripts, script) {
			scripts = append(scripts, script)
		}
	}
	return scripts, unknown
}

// PowerShellDecoded decodes an -EncodedCommand value: base64 of UTF-16LE text.
func PowerShellDecoded(encoded string) (string, bool) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(data)%2 != 0 {
		return "", false
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		units[i] = uint16(data[2*i]) | uint16(data[2*i+1])<<8
	}
	return string(utf16.Decode(units)), true
}

// PowerShell commands and forms that run code given to them as text: Invoke-Expression and iex, Invoke-Command and icm with a script
// block, the call and dot-source operators with a script block, [scriptblock]::Create, and Start-Process, saps and start.
var (
	psInvoke      = regexp.MustCompile(`(?i)(?:^|[\s;|({&])(?:iex|invoke-expression)\b(?:\s+-c(?:o(?:m(?:m(?:a(?:n(?:d)?)?)?)?)?)?)?\s*`)
	psPipedInvoke = regexp.MustCompile(`(?i)\|\s*(?:iex|invoke-expression)\b`)
	psBlock       = regexp.MustCompile(`(?i)(?:\b(?:invoke-command|icm|start-job|sajb)\b[^{;|]*|[&.]\s*)\{`)
	psCreate      = regexp.MustCompile(`(?i)\[scriptblock\]::create\(\s*`)
	psStart       = regexp.MustCompile(`(?i)(?:^|[\s;|({&])(?:start-process|saps|start)\s+`)
)

// PowerShellCarried extracts nested code or process launches invoked from a PowerShell script: literal strings after iex, script blocks
// passed to Invoke-Command/&/., [scriptblock]::Create literals, and Start-Process command lines. Dynamically constructed code (such as iex
// on a variable, download, or piped expression) is reported in unknown.
func PowerShellCarried(script string) (carried []string, unknown string) {
	statement := func(text string) string {
		if end := strings.IndexAny(text, ";|\n"); end >= 0 {
			return text[:end]
		}
		return text
	}
	for _, at := range psInvoke.FindAllStringIndex(script, -1) {
		code := statement(script[at[1]:])
		// Without an inline argument, iex evaluates piped input inspected by the loop below.
		if strings.TrimSpace(code) == "" {
			continue
		}
		if text, ok := psLiteral(code); ok {
			carried = append(carried, text)
		} else if unknown == "" {
			unknown = "PowerShell runs dynamically built code"
		}
	}
	for _, at := range psPipedInvoke.FindAllStringIndex(script, -1) {
		before := script[:at[0]]
		start := strings.LastIndexAny(before, ";|\n")
		if text, ok := psLiteral(before[start+1:]); ok {
			carried = append(carried, text)
		} else if unknown == "" {
			unknown = "PowerShell pipes dynamically built code into Invoke-Expression"
		}
	}
	for _, at := range psBlock.FindAllStringIndex(script, -1) {
		open := at[1] - 1
		if end := Closing(script, open); end > open {
			carried = append(carried, script[open+1:end])
		}
	}
	for _, at := range psCreate.FindAllStringIndex(script, -1) {
		open := strings.LastIndexByte(script[:at[1]], '(')
		end := Closing(script, open)
		if text, ok := psLiteral(script[open+1 : max(end, open+1)]); end > open && ok {
			carried = append(carried, text)
		} else if unknown == "" {
			unknown = "PowerShell creates a script block from dynamically built code"
		}
	}
	for _, at := range psStart.FindAllStringIndex(script, -1) {
		if line := psStartLine(script[at[1]:]); line != "" {
			carried = append(carried, line)
		}
	}
	return carried, unknown
}

// Maximum outer parentheses psLiteral unwraps before treating the expression as non-literal.
const maxPSParens = 16

// psLiteral reads text that is wholly one PowerShell string literal, optionally inside parentheses: single-quoted with a doubled single
// quote standing for one, or double-quoted with backtick escapes and no $ expansion.
func psLiteral(text string) (string, bool) {
	text = strings.TrimSpace(text)
	for depth := 0; strings.HasPrefix(text, "("); depth++ {
		if depth >= maxPSParens {
			return "", false
		}
		end := Closing(text, 0)
		if end < 0 || strings.TrimSpace(text[end+1:]) != "" {
			return "", false
		}
		text = strings.TrimSpace(text[1:end])
	}
	if text == "" || text[0] != '\'' && text[0] != '"' {
		return "", false
	}
	quote := text[0]
	var b strings.Builder
	for i := 1; i < len(text); i++ {
		c := text[i]
		switch {
		case c == quote && i+1 < len(text) && text[i+1] == quote:
			b.WriteByte(c)
			i++
		case c == quote:
			return b.String(), strings.TrimSpace(text[i+1:]) == ""
		case quote == '"' && c == '$':
			return "", false
		case quote == '"' && c == '`' && i+1 < len(text):
			i++
			switch text[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(text[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", false
}

// psStartLine parses Start-Process arguments (-FilePath/first operand and -ArgumentList/second operand, including -Switch:Value colon forms)
// and returns the launched command line.
func psStartLine(text string) string {
	if end := strings.IndexAny(text, ";|\n"); end >= 0 {
		text = text[:end]
	}
	words, err := SplitPunct(text, "", false)
	if err != nil {
		return ""
	}
	var program string
	var arguments []string
	for i := 0; i < len(words); i++ {
		word := words[i]
		if strings.HasPrefix(word, "-") {
			opt, attached, hasColon := strings.Cut(word, ":")
			lower := strings.ToLower(opt)
			switch {
			case len(lower) >= 2 && strings.HasPrefix("-filepath", lower):
				if hasColon {
					program = attached
				} else if i+1 < len(words) {
					program, i = words[i+1], i+1
				}
			case len(lower) >= 2 && strings.HasPrefix("-argumentlist", lower) || lower == "-args":
				if hasColon {
					arguments = append(arguments, strings.Split(attached, ",")...)
				} else if i+1 < len(words) {
					arguments, i = append(arguments, strings.Split(words[i+1], ",")...), i+1
				}
			case !hasColon && !psStartFlags[strings.TrimPrefix(lower, "-")] && i+1 < len(words):
				i++
			}
			continue
		}
		if program == "" {
			program = word
		} else {
			arguments = append(arguments, strings.Split(word, ",")...)
		}
	}
	if program == "" {
		return ""
	}
	return strings.TrimSpace(program + " " + strings.Join(arguments, " "))
}

// Start-Process switches that do not take an argument.
var psStartFlags = map[string]bool{"nonewwindow": true, "passthru": true, "wait": true, "usenewenvironment": true, "loaduserprofile": true}
