package detect

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Guard against destructive or opaque osascript / osacompile invocations that can close unsaved apps, delete files,
// send keystrokes, or run shell commands outside the session. Fails closed rather than parsing full AppleScript.

const (
	// Visible program contains a destructive verb or uses JavaScript for Automation.
	OsascriptRisky = "AppleScript can close or quit apps without saving, delete or move files, send keystrokes, or run shell commands (osascript)"
	// Program source is hidden in a script file, stdin, pipe, expansion, or carrier.
	OsascriptOpaque = "osascript program comes from a script file, pipe, carrier or expansion and cannot be reviewed"
)

// ManualOnly lists rule descriptions that smart approval never auto-approves, requiring one-time user approval.
var ManualOnly = strs.Set(OsascriptRisky, OsascriptOpaque)

var (
	// Verbs that discard unsaved work, modify files, synthesize input, or invoke shells (matched broadly across literals and comments).
	osascriptVerbs = regexp2.MustCompile(dialect(`\b(?:close|quit|delete|erase|trash|move|write|save|revert|empty|keystroke|click|restart|eject|kill)\b`+
		`|\bset\s+(?:the\s+)?(?:(?:every|first|second|third|fourth|fifth|sixth|seventh|eighth|ninth|tenth`+
		`|last|front|back|middle|some|-?\d+(?:st|nd|rd|th))\s+)?`+
		`(?:contents|text|value|data|paragraphs?|words?|characters?|attribute\s+runs?)\b`+
		`|\bshut\s*down\b|\blog\s*out\b|\bkey\s*code\b|\bperform\s+action\b|\bdon.?t\s+save\b`+
		`|\bdo\s+(?:shell\s+)?script\b|\b(?:run|load|store)\s+script\b|\bdo\s+javascript\b|\bexecute\b`+
		`|\bopen\s+for\s+access\b|\bset\s+eof\b|\breplacing\b|\bsaving\s+no\b|\bwithout\s+saving\b`+
		`|«`), regexp2.IgnoreCase)
	// Standalone osascript/osacompile token, excluding filenames like test_osascript_bridge.py or osascript-notes.
	osascriptWord = regexp2.MustCompile(dialect(`(?<![\w.-])osa(?:script|compile)(?![\w-]|\.(?!exe\b)\w)`), regexp2.IgnoreCase)
	// Heredoc operator and optional quoted/unquoted delimiter.
	osascriptHeredoc = regexp2.MustCompile(dialect(`\G<<(?P<dash>-?)[ \t]*(?P<q>['"]?)(?P<delim>[^\s'"<>;&|()]+)(?P=q)(?=[\s;&|<>)]|$)`), regexp2.None)
	// Options of find or env that execute named argument commands.
	findExec       = regexp2.MustCompile(dialect(`(?:^|\s)-(?:exec|execdir|ok|okdir)\b`), regexp2.None)
	envSplitString = regexp2.MustCompile(dialect(`(?:^|\s)(?:-\w*S|--split-string)`), regexp2.None)
	// Outside block comments: string literals, |identifiers|, block comment openers, line comments, or ¬ continuations.
	appleLayout = regexp.MustCompile(`(?s)"(?:\\.|[^"\\])*"?|\|[^|]*\|?|\(\*|--[^\n]*|#[^\n]*|¬`)
	// Nested block comment markers inside AppleScript (* ... *).
	appleBlock = regexp.MustCompile(`\(\*|\*\)`)
	// Shell backslash-newline line continuation.
	continuedLine = regexp.MustCompile(`\\\r?\n`)
	// Characters stripped by shell word parsing from program names.
	nameQuoting = strings.NewReplacer(`"`, "", `'`, "", `\`, "")
	// Programs besides the shells, interpreters, eval carriers and wrappers that run commands given as arguments, marking opaque any
	// invocation mentioning osascript.
	osascriptLaunchers = strs.Set("launchctl", "automator")
	// Programs reading AppleScript via -e/-l and their value-taking options.
	osascriptPrograms = map[string]map[string]bool{
		"osascript":  strs.Set("-l", "-s"),
		"osacompile": strs.Set("-l", "-o", "-r", "-t", "-c"),
	}
)

// heredocOperator describes a heredoc delimiter and quoting/tab-stripping flags on an osascript command.
type heredocOperator struct {
	delim     string
	quoted    bool
	stripTabs bool
}

// classifyOsascript returns sorted Osascript* finding descriptions for NFKC-folded text across raw, ANSI-C expanded, and line-joined readings.
func classifyOsascript(l shell.Lexer, text string) []string {
	readings := []string{text}
	if decoded := shell.ExpandANSIC(text); decoded != text {
		readings = append(readings, decoded)
	}
	for _, reading := range slices.Clone(readings) {
		if joined := continuedLine.ReplaceAllString(reading, ""); !slices.Contains(readings, joined) {
			readings = append(readings, joined)
		}
	}
	found := map[string]bool{}
	for _, reading := range readings {
		classifyReading(l, reading, found)
	}
	return slices.Sorted(maps.Keys(found))
}

// classifyReading inspects one normalized reading of text and records matching findings in found.
func classifyReading(l shell.Lexer, text string, found map[string]bool) {
	if !mentionsOsascript(text) {
		return
	}
	bodyStart, bodyEnd := -1, -1
	for ws := range l.CommandWords(text) {
		if bodyStart <= ws.Start && ws.Start < bodyEnd {
			continue
		}
		name := programName(l, ws.Word)
		segment := l.CommandAt(text, ws.Start)
		args := ""
		if n := ws.End - ws.Start; n <= len(segment) {
			args = segment[n:]
		}
		values, program := osascriptPrograms[name]
		if !program {
			switch {
			case expands(l, ws.Word) && (mentionsOsascript(segment) || strings.HasPrefix(ws.Word, "$") || strings.HasPrefix(ws.Word, "`")):
				// Executable resolved dynamically (e.g., X=osascript; $X).
				found[OsascriptOpaque] = true
			case mentionsOsascript(args) && runsItsArguments(l, name, args):
				// Wrapper/carrier executing osascript (e.g., sh -c "osascript ...", xargs osascript).
				found[OsascriptOpaque] = true
			}
			continue
		}
		code, opaque, jxa, doc := osascriptProgram(l, args, values)
		if doc != nil {
			var body string
			body, bodyStart, bodyEnd = heredocBody(text, ws.Start+len(segment), doc.delim, doc.stripTabs)
			// Unquoted heredoc delimiters expand $ and backticks unless escaped by a backslash.
			opaque = opaque || !doc.quoted && expandsBody(body)
			code += "\n" + body
		}
		if opaque || expands(l, maskRedirectTargets(l, args)) {
			found[OsascriptOpaque] = true
		}
		if jxa || matches(osascriptVerbs, code) || matches(osascriptVerbs, stripLayout(code)) {
			found[OsascriptRisky] = true
		}
	}
}

// programName extracts the lowercased executable basename (without .exe) from word, handling both / and \ paths.
func programName(l shell.Lexer, word string) string {
	last := word
	if i := strings.LastIndexAny(word, `\/`); i >= 0 {
		last = word[i+1:]
	}
	whole := l.Deobfuscate(word)
	whole = whole[strings.LastIndex(whole, "/")+1:]
	clean := func(name string) string {
		return strings.TrimSuffix(pythonLowerName(strings.Trim(name, `"'`)), ".exe")
	}
	a, b := clean(l.Deobfuscate(last)), clean(whole)
	if b < a {
		a, b = b, a
	}
	if osascriptPrograms[a] == nil && osascriptPrograms[b] != nil {
		return b
	}
	return a
}

// mentionsOsascript reports whether osascript or osacompile appears after stripping quote and escape characters.
func mentionsOsascript(text string) bool {
	return matches(osascriptWord, nameQuoting.Replace(text))
}

// expandsBody reports whether an unquoted heredoc body contains an unescaped $ or backtick.
func expandsBody(body string) bool {
	slashes := 0
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c == '\\' {
			slashes++
			continue
		}
		if (c == '$' || c == '`') && slashes%2 == 0 {
			return true
		}
		slashes = 0
	}
	return false
}

// stripLayout replaces AppleScript ¬ continuations, nested (* *) block comments, and --/# line comments with spaces,
// while preserving string literals and |identifiers|.
func stripLayout(program string) string {
	var b strings.Builder
	i := 0
	for {
		loc := appleLayout.FindStringIndex(program[i:])
		if loc == nil {
			break
		}
		start, end := i+loc[0], i+loc[1]
		b.WriteString(program[i:start])
		token := program[start:end]
		i = end
		if token[0] == '"' || token[0] == '|' {
			b.WriteString(token)
			continue
		}
		b.WriteByte(' ')
		depth := 0
		if token == "(*" {
			depth = 1
		}
		for depth > 0 {
			inner := appleBlock.FindStringIndex(program[i:])
			if inner == nil {
				break
			}
			if program[i+inner[0]:i+inner[1]] == "(*" {
				depth++
			} else {
				depth--
			}
			i += inner[1]
		}
		if depth > 0 {
			return b.String()
		}
	}
	b.WriteString(program[i:])
	return b.String()
}

// runsItsArguments reports whether command name executes commands from args in a way the command-word walk cannot follow: shells,
// interpreters, eval/source, launchctl/automator, or wrappers that pass a string to a shell under any option interpretation (su -c, watch,
// ssh, script -c, parallel, tmux). Wrappers that run an argument vector are followed by CommandWords instead.
func runsItsArguments(l shell.Lexer, name, args string) bool {
	switch name {
	case "find":
		return matches(findExec, args)
	case "env":
		return matches(envSplitString, args)
	}
	if isShell(name) || carriers[name] || osascriptLaunchers[name] || interpreterFamily(name) != "" {
		return true
	}
	words, _ := l.Argv(args, 0)
	return slices.ContainsFunc(l.Runs(name, words), func(run shell.Run) bool { return run.Shell })
}

// expands reports whether raw contains a $ or backtick outside single quotes.
func expands(l shell.Lexer, raw string) bool {
	for st := range l.Scan(raw, 0, -1, shell.Options{}) {
		if st.Kind != shell.QuoteMark && st.Quote != '\'' && (raw[st.I] == '$' || raw[st.I] == '`') {
			return true
		}
	}
	return false
}

// maskRedirectTargets blanks output redirection targets that only expand parameters (> "$HOME/x"),
// while preserving targets containing $(...) or backticks.
func maskRedirectTargets(l shell.Lexer, args string) string {
	var steps []shell.Step
	for st := range l.Scan(args, 0, -1, shell.Options{}) {
		steps = append(steps, st)
	}
	unquoted := func(k int, set string) bool {
		return steps[k].Quote == 0 && strings.IndexByte(set, args[steps[k].I]) >= 0
	}
	out := []byte(args)
	for k := 0; k < len(steps); {
		st := steps[k]
		k++
		if st.Quote != 0 || args[st.I] != '>' {
			continue
		}
		for k < len(steps) && unquoted(k, ">|&") {
			k++
		}
		for k < len(steps) && unquoted(k, " \t") {
			k++
		}
		first := k
		for k < len(steps) && !unquoted(k, " \t\n;&|<>()") {
			k++
		}
		if first == k {
			continue
		}
		start, end := steps[first].I, steps[k-1].J
		// Target ends at unquoted (, so include the next byte to detect $(cmd).
		word := args[start:min(end+1, len(args))]
		if !strings.Contains(word, "$(") && !strings.Contains(word, "`") {
			for b := start; b < end; b++ {
				out[b] = ' '
			}
		}
	}
	return string(out)
}

// osascriptProgram parses osascript/osacompile arguments into inline code, opaqueness, JXA usage, and heredoc metadata.
// opaque is true when code comes from a file, stdin, < redirect, -i interactive flag, unreadable heredoc, or unclosed quotes.
func osascriptProgram(l shell.Lexer, args string, values map[string]bool) (code string, opaque, jxa bool, doc *heredocOperator) {
	tokens, ok := shell.SegmentTokens(args, 0)
	if !ok {
		return "", true, false, nil
	}
	// Check input redirection operators on raw args because tokenization strips quoting and splits descriptor prefixes.
	for st := range l.Scan(args, 0, -1, shell.Options{}) {
		if st.Kind == shell.Char && st.Quote == 0 && args[st.I] == '<' && !strings.HasPrefix(args[st.I:], "<<") && (st.I == 0 || args[st.I-1] != '<') {
			opaque = true
			break
		}
	}
	var pieces []string
walk:
	for i := 0; i < len(tokens); {
		token, next := tokens[i], ""
		if i+1 < len(tokens) {
			next = tokens[i+1]
		}
		switch {
		case strings.TrimFunc(token, strs.Space) == "":
			// Skip whitespace-only tokens produced by escaped newlines (real -e ' ' was already consumed with -e).
			i++
		case token == ">" || token == ">>" || token == ">|" || token == ">&" || (strs.Digits(token) || token == "&") && strings.HasPrefix(next, ">"):
			// Skip output redirection operator and target.
			switch {
			case !strings.HasPrefix(token, ">"):
				i++
			case next == "&" || next == "|":
				i += 3
			default:
				i += 2
			}
		case token == "<<<":
			pieces = append(pieces, next)
			i += 2
		case token == "<<":
			if doc != nil {
				// Multiple heredoc bodies.
				opaque = true
			}
			if doc = heredocOperatorIn(l, args); doc == nil {
				// Unrecognized heredoc delimiter.
				opaque = true
			}
			// <<-EOF splits into [<<, -EOF] while <<- EOF splits into [<<, -, EOF].
			if next == "-" {
				i += 3
			} else {
				i += 2
			}
		case token == "<" || token == "<>":
			return strings.Join(pieces, " "), true, jxa, doc
		case token == "-e" || values[token] || strings.HasPrefix(token, "-l") && len(token) > 2:
			if token == "-e" {
				pieces = append(pieces, next)
			}
			language := ""
			if token == "-l" {
				language = next
			} else if strings.HasPrefix(token, "-l") {
				language = token[2:]
			}
			jxa = jxa || language != "" && pythonLowerName(language) != "applescript"
			if len(token) > 2 {
				i++
			} else {
				i += 2
			}
		default:
			switch {
			case strings.HasPrefix(token, "-e") && len(token) > 2:
				pieces = append(pieces, token[2:])
			case !strings.HasPrefix(token, "-") && (len(pieces) > 0 || doc != nil):
				// Operands after -e or a heredoc are arguments passed to the script.
				break walk
			case strings.HasPrefix(token, "-i") || token == "-" || !strings.HasPrefix(token, "-"):
				// -i is interactive, - is stdin, and a bare first operand is a script file.
				return strings.Join(pieces, " "), true, jxa, doc
			}
			i++
		}
	}
	if len(pieces) == 0 && doc == nil {
		// Neither -e nor a heredoc was provided, so the script comes from stdin.
		opaque = true
	}
	return strings.Join(pieces, "\n"), opaque, jxa, doc
}

// heredocOperatorIn returns the first unquoted << heredoc operator in args, or nil if absent or non-plain.
func heredocOperatorIn(l shell.Lexer, args string) *heredocOperator {
	for st := range l.Scan(args, 0, -1, shell.Options{}) {
		i := st.I
		if st.Kind != shell.Char || st.Quote != 0 || !strings.HasPrefix(args[i:], "<<") || strings.HasPrefix(args[i:], "<<<") || i > 0 && args[i-1] == '<' {
			continue
		}
		m, _ := osascriptHeredoc.FindStringMatchStartingAt(args, i)
		if m == nil {
			return nil
		}
		delim, _ := captured(m, "delim")
		quote, _ := captured(m, "q")
		dash, _ := captured(m, "dash")
		return &heredocOperator{delim: delim, quoted: quote != "", stripTabs: dash != ""}
	}
	return nil
}

// heredocBody extracts the heredoc body following the line after byte offset after and returns its start/end byte span.
func heredocBody(text string, after int, delim string, stripTabs bool) (string, int, int) {
	after = min(after, len(text))
	newline := strings.IndexByte(text[after:], '\n')
	if newline < 0 {
		return "", len(text), len(text)
	}
	start := after + newline + 1
	for line := start; line < len(text); {
		end := strings.IndexByte(text[line:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += line
		}
		closer := text[line:end]
		if stripTabs {
			closer = strings.TrimLeft(closer, "\t")
		}
		if closer == delim {
			return text[start:line], start, end
		}
		line = end + 1
	}
	return text[start:], start, len(text)
}
