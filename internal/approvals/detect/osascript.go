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

// osascript drives applications the agent never opened, whose documents and the files Finder reaches belong to the operator: closing
// without saving, quitting, deleting or running a shell from AppleScript can destroy work a session can't make again. The check fails
// closed rather than parse AppleScript

const (
	// A visible program holds a verb that can discard or change the operator's work, or the program is JavaScript for Automation
	OsascriptRisky = "AppleScript can close or quit apps without saving, delete or move files, send keystrokes, or run shell commands (osascript)"
	// The program isn't on the command line: a script file, stdin, a pipe, an expansion or a carrier
	OsascriptOpaque = "osascript program comes from a script file, pipe, carrier or expansion and cannot be reviewed"
)

// Descriptions the smart reviewer never decides: a person answers them, and the answer covers that one command only
var ManualOnly = strs.Set(OsascriptRisky, OsascriptOpaque)

var (
	// Verbs that can discard unsaved work, change files, make input up or reach a shell. Word based, string literals and comments
	// included, so a dialog that only asks "Quit without saving?" prompts too: one prompt is cheaper than a lost document
	osascriptVerbs = regexp2.MustCompile(dialect(`\b(?:close|quit|delete|erase|trash|move|write|save|revert|empty|keystroke|click|restart|eject|kill)\b`+
		`|\bset\s+(?:the\s+)?(?:(?:every|first|second|third|fourth|fifth|sixth|seventh|eighth|ninth|tenth`+
		`|last|front|back|middle|some|-?\d+(?:st|nd|rd|th))\s+)?`+
		`(?:contents|text|value|data|paragraphs?|words?|characters?|attribute\s+runs?)\b`+
		`|\bshut\s*down\b|\blog\s*out\b|\bkey\s*code\b|\bperform\s+action\b|\bdon.?t\s+save\b`+
		`|\bdo\s+(?:shell\s+)?script\b|\b(?:run|load|store)\s+script\b|\bdo\s+javascript\b|\bexecute\b`+
		`|\bopen\s+for\s+access\b|\bset\s+eof\b|\breplacing\b|\bsaving\s+no\b|\bwithout\s+saving\b`+
		`|«`), regexp2.IgnoreCase)
	// osascript or osacompile as a word of its own: a longer name such as test_osascript_bridge.py or osascript-notes names a file
	osascriptWord = regexp2.MustCompile(dialect(`(?<![\w.-])osa(?:script|compile)(?![\w-]|\.(?!exe\b)\w)`), regexp2.IgnoreCase)
	// A heredoc operator and its delimiter word, quoted or not
	osascriptHeredoc = regexp2.MustCompile(dialect(`\G<<(?P<dash>-?)[ \t]*(?P<q>['"]?)(?P<delim>[^\s'"<>;&|()]+)(?P=q)(?=[\s;&|<>)]|$)`), regexp2.None)
	// What an option of find or env needs to run a program its arguments name
	findExec       = regexp2.MustCompile(dialect(`(?:^|\s)-(?:exec|execdir|ok|okdir)\b`), regexp2.None)
	envSplitString = regexp2.MustCompile(dialect(`(?:^|\s)(?:-\w*S|--split-string)`), regexp2.None)
	// Outside a block comment: a string literal, a |identifier|, a block comment opener, a line comment or the ¬ continuation
	appleLayout = regexp.MustCompile(`(?s)"(?:\\.|[^"\\])*"?|\|[^|]*\|?|\(\*|--[^\n]*|#[^\n]*|¬`)
	// Inside a block comment only nesting counts
	appleBlock = regexp.MustCompile(`\(\*|\*\)`)
	// A backslash and line break, which the shell joins
	continuedLine = regexp.MustCompile(`\\\r?\n`)
	// Quote and escape characters, which the shell reads away from a program name
	nameQuoting = strings.NewReplacer(`"`, "", `'`, "", `\`, "")
	// Commands that run a program their arguments name. When their command names osascript anywhere, quoted text included, the
	// AppleScript can't be read from this command line
	osascriptCarriers = strs.Set("sh", "bash", "zsh", "ksh", "dash", "fish", "csh", "tcsh", "ash", "eval", "source", ".", "xargs", "parallel",
		"ssh", "doas", "su", "watch", "script", "launchctl", "caffeinate", "arch", "sandbox-exec", "unbuffer", "perl", "ruby", "php", "node",
		"nodejs", "automator")
	// The programs that read AppleScript from -e and -l, each with its options that take a value, so a value is never read as a script file:
	// osascript runs the program, osacompile builds an applet from it
	osascriptPrograms = map[string]map[string]bool{
		"osascript":  strs.Set("-l", "-s"),
		"osacompile": strs.Set("-l", "-o", "-r", "-t", "-c"),
	}
)

// A heredoc operator of an osascript command: its delimiter, whether the delimiter is quoted, which keeps the body from expanding, and
// whether it is <<-, which lets the terminator line open with tabs
type heredocOperator struct {
	delim     string
	quoted    bool
	stripTabs bool
}

// Descriptions that apply to the text, sorted, none when every osascript run is a visible read only program. The dangerous scan hands
// it the raw command NFKC folded and without NUL characters. The text is read four ways: as written, with $'...' decoded ($'\157sascript'
// runs osascript), and each of the two with backslash line breaks joined, as the shell reads osa\<newline>script. A quoted heredoc body
// keeps its bytes, so a joined reading could make a terminator up; a reading only adds findings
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

// Adds the descriptions one reading of the text gives to found. A heredoc body is read with its osascript command, and the command words
// inside it are data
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
				// The program is chosen at run time: X=osascript; $X
				found[OsascriptOpaque] = true
			case mentionsOsascript(args) && runsItsArguments(name, args):
				// sh -c "osascript ...", xargs osascript
				found[OsascriptOpaque] = true
			}
			continue
		}
		code, opaque, jxa, doc := osascriptProgram(l, args, values)
		if doc != nil {
			var body string
			body, bodyStart, bodyEnd = heredocBody(text, ws.Start+len(segment), doc.delim, doc.stripTabs)
			// An unquoted delimiter expands the body. Quote characters there are literal (don't opens no quote), so only a backslash
			// keeps a $ or a backtick from expanding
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

// Executable name of a command word: /usr/bin/osascript, o\sascript and osa""script all read osascript. The word is split on / and \
// before it is read as the shell reads it, which drops unquoted backslashes so C:\...\x.exe would fuse into one word, and the word read
// whole is split on / too, which catches an escape inside the name. A program name wins, else the smaller one
func programName(l shell.Lexer, word string) string {
	last := word
	if i := strings.LastIndexAny(word, `\/`); i >= 0 {
		last = word[i+1:]
	}
	whole := l.Deobfuscate(word)
	whole = whole[strings.LastIndex(whole, "/")+1:]
	clean := func(name string) string {
		return strings.TrimSuffix(strings.ToLower(strings.Trim(name, `"'`)), ".exe")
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

// Whether osascript or osacompile appears as a word once quote and escape characters are dropped (osa""script)
func mentionsOsascript(text string) bool {
	return matches(osascriptWord, nameQuoting.Replace(text))
}

// Whether an unquoted heredoc body holds a $ or a backtick no backslash escapes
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

// The program with AppleScript layout turned into spaces: ¬ continuations, nested (* *) comments and -- or # line comments. String
// literals and |identifiers| are kept and stepped over, so a -- or (* inside them can't swallow the code after them. A block comment that
// never closes runs to the end, as AppleScript reads it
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

// Whether the command name runs a program its arguments name: find with -exec, -execdir, -ok or -okdir, env with -S or --split-string, a
// carrier, or an interpreter
func runsItsArguments(name, args string) bool {
	switch name {
	case "find":
		return matches(findExec, args)
	case "env":
		return matches(envSplitString, args)
	}
	return osascriptCarriers[name] || interpreterFamily(name) != ""
}

// Whether raw holds a $ or a backtick the shell expands: one outside single quotes
func expands(l shell.Lexer, raw string) bool {
	for st := range l.Scan(raw, 0, -1, shell.Options{}) {
		if st.Kind != shell.QuoteMark && st.Quote != '\'' && (raw[st.I] == '$' || raw[st.I] == '`') {
			return true
		}
	}
	return false
}

// The arguments with each output redirect target that only expands parameters (> "$HOME/x") blanked: where the output goes doesn't change
// the program. A target holding $(...) or a backtick runs a command and stays, as does everything quoted (a > inside -e '...')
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
		// The target ends at an unquoted (, so the $( of >$(cmd) shows only with the byte after it
		word := args[start:min(end+1, len(args))]
		if !strings.Contains(word, "$(") && !strings.Contains(word, "`") {
			for b := start; b < end; b++ {
				out[b] = ' '
			}
		}
	}
	return string(out)
}

// The program an osascript or osacompile argument tail gives, read from its words as the shell hands them over, so '-l' JavaScript and
// -e'...' count as their plain spellings. values holds the program's options that take a value. code joins every -e argument and here
// string. opaque holds when part of the program isn't on this command line: a script file operand, - or no -e (stdin), a < redirect, -i
// (interactive), a heredoc whose delimiter can't be read, or quoting that doesn't close. jxa holds for any -l language other than
// AppleScript. doc is the heredoc operator, nil when there is none
func osascriptProgram(l shell.Lexer, args string, values map[string]bool) (code string, opaque, jxa bool, doc *heredocOperator) {
	tokens, ok := shell.SegmentTokens(args, 0)
	if !ok {
		return "", true, false, nil
	}
	// The words lose quoting and split a descriptor off its operator, so the input operators are read from the raw text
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
			// An escaped line break is a word of its own here. Option values were taken with their option, so a real -e ' ' never gets here
			i++
		case token == ">" || token == ">>" || token == ">|" || token == ">&" || (strs.Digits(token) || token == "&") && strings.HasPrefix(next, ">"):
			// An output redirect split into its operator and target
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
				// Two bodies
				opaque = true
			}
			if doc = heredocOperatorIn(l, args); doc == nil {
				// A delimiter this reader can't spell
				opaque = true
			}
			// <<-EOF is split into <<, -EOF and <<- EOF into <<, -, EOF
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
			jxa = jxa || language != "" && strings.ToLower(language) != "applescript"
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
				// After -e or a heredoc the operands are the program's own arguments
				break walk
			case strings.HasPrefix(token, "-i") || token == "-" || !strings.HasPrefix(token, "-"):
				// -i reads an interactive session, a first operand is a script file and - is stdin
				return strings.Join(pieces, " "), true, jxa, doc
			}
			i++
		}
	}
	if len(pieces) == 0 && doc == nil {
		// No -e and no heredoc: the program comes from stdin
		opaque = true
	}
	return strings.Join(pieces, "\n"), opaque, jxa, doc
}

// The first unquoted << heredoc operator of the arguments, read from the raw text as the words can't tell <<-EOF from << -EOF; nil when
// there is none or its delimiter isn't a plain word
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

// The body of the heredoc that starts on the line after byte offset after, and its byte span in the text. The body ends at a line that is
// exactly the delimiter, leading tabs allowed only for <<-, as the shell reads it; a body that never ends runs to the end of the text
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
