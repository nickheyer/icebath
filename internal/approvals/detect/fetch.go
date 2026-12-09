package detect

import (
	"regexp"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Download then run in one command: a curl or wget writes FILE (-o, -O, --output, >, or -O and --remote-name under the URL's name) and a
// later command of the same text runs FILE. Two linear steps take the place of one back referencing pattern, whose lazy run between the
// target and the run took tens of seconds on 64 KB of curl -o f: the first collects the files each fetch writes, the second checks each
// later command start against them. A download in one call and its run in another is out of reach of a detector that keeps no state

const (
	// Blanks that never cross a line, so the run patterns read one line: command -v bash and bash job.sh on two lines are two commands
	inlineSpace = `[^\S\n]`
	// What may follow a file name the run patterns read
	fetchTerminator = `(?=[\s;&|)` + "`" + `'"]|$)`
	// One file word: no blank, separator, redirect, quote, backtick or parenthesis
	fetchFile = `[^\s;&|<>'"` + "`" + `()]++`
	// Interpreters that run a script file they are given
	scriptInterpreters = `python[0-9.]*+|perl|ruby|node|php|pwsh|powershell|cmd`
	// A command start: after a list or pipe operator or (, past {, !, compound keywords and VAR=value words
	runStart = `[;&|\n(]\s*+(?:(?:[{!]|if|then|do|else|elif|while|until)` + inlineSpace + `++)*+(?:\w++=\S*+` + inlineSpace + `++)*+`
)

var (
	// The commands that download a file
	fetchWriter = regexp2.MustCompile(dialect(`\b(?:curl|wget)\b`), regexp2.IgnoreCase)
	// The command that writes a heredoc body to a file
	catWriter = regexp2.MustCompile(dialect(`\bcat\b`), regexp2.None)
	// The file a fetch writes: -o, -O, --output, --output-document or a redirect, its name in group 1
	fetchTarget = regexp2.MustCompile(dialect(`(?:\s-[a-z]*o\s*+|\s--output(?:-document)?(?:=|\s++)|>[>|]?\s*+)['"]?(`+fetchFile+`)`), regexp2.IgnoreCase)
	// curl -O and --remote-name save under the URL's own name: an option cluster in group 1, or the long option
	curlRemoteName = regexp2.MustCompile(dialect(`\s(?:-([A-Za-z]++)|--remote-name(?:-all)?)(?=\s|$)`), regexp2.None)
	// A URL a fetch names
	fetchURL = regexp2.MustCompile(dialect(`(?<![a-z0-9+.-])[a-z][a-z0-9+.-]*+://[^\s;&|<>'"`+"`"+`()]++`), regexp2.IgnoreCase)
	// The arguments of a run up to the end of its command. The & of 2>&1 is a redirection, not a list operator
	runArgs = regexp2.MustCompile(dialect(`\G(?:[^\n;&|)`+"`"+`]|(?<=[<>])&)*+`), regexp2.None)
	// A redirection with its target, which is not an operand
	runRedirect = regexp2.MustCompile(dialect(`\d*+[<>]++&?+\s*+[^\s<>]*+`), regexp2.None)
	// A stdin redirect and its file in group 1
	runStdin = regexp2.MustCompile(dialect(`(?<![<\S])0?<(?![<(&])\s*+([^\s<>]++)`), regexp2.None)
	// command -v and -V only look the name up: && command -v tool after installing tool runs nothing
	lookupOnly = regexp2.MustCompile(dialect(`\bcommand(?:\s+-[a-uw-zA-UW-Z]+)*\s+-[a-zA-Z]*[vV]`), regexp2.IgnoreCase)
	// PowerShell running FILE's content through Invoke-Expression or a script block made of it (iex (gc f -Raw), Get-Content f | iex,
	// [scriptblock]::Create((gc f -Raw))), or dot sourcing or calling FILE inside a -Command string (pwsh -c ". ./f.ps1"). The file is in
	// the one group of iex, block, piped and sourced that took part. Printing it (Write-Output (gc f)) runs nothing
	psReadRun = regexp2.MustCompile(dialect(`\b(?:iex|invoke-expression)\b(?:`+inlineSpace+`++-command\b)?(?:[($'"]|`+inlineSpace+`)*+`+psRead("iex")+
		`|\[scriptblock\]::create\((?:[($'"]|`+inlineSpace+`)*+`+psRead("block")+
		`|`+psRead("piped")+`['"]?(?:`+inlineSpace+`++-\w++)*+`+inlineSpace+`*+\|`+inlineSpace+`*+(?:iex|invoke-expression)\b`+
		`|(?<=["'{;(])`+inlineSpace+`*+[.&]`+inlineSpace+`++['"]?(?P<sourced>`+fetchFile+`)`), regexp2.IgnoreCase)
	// The groups of psReadRun that hold the file
	psReadGroups = []string{"iex", "block", "piped", "sourced"}
)

// A PowerShell read of a file, the file in the named group
func psRead(group string) string {
	return `\b(?:gc|get-content|cat|type)(?:` + inlineSpace + `++-\w++)*+` + inlineSpace + `++['"]?(?P<` + group + `>` + fetchFile + `)`
}

// Flags of syntax check runs, which parse FILE without running it when every flag is one: bash -n f, sh -xn f, node --check f, ruby -wc f,
// php -l f. perl -c is none, as it runs BEGIN and use blocks
var (
	shellCheckFlag = regexp.MustCompile(`\A-[vx]*n[nvx]*\z`)
	checkOnlyFlags = map[string]*regexp.Regexp{
		"node": regexp.MustCompile(`\A(?:-c|--check)\z`),
		"ruby": regexp.MustCompile(`\A-w?c[cw]*\z`),
		"php":  regexp.MustCompile(`\A-l\z`),
	}
	// PowerShell options whose next word is their value: -ExecutionPolicy, -WindowStyle, -WorkingDirectory, -ConfigurationName
	psValueFlag = regexp2.MustCompile(dialect(`\A-(?:ep|ex\w*|w\w*|config\w*)\z`), regexp2.IgnoreCase)
)

// Finds the run of a file the same text wrote: downloaded by curl or wget, or written by cat when the writer says so
type downloadThenRun struct {
	writer *regexp2.Regexp
	// A command start that runs FILE: through a shell or an interpreter as its operand, with source, . or call, as ./FILE or the path
	run *regexp2.Regexp
	// A command start that runs FILE's content: $(cat f), $(< f), a cat backtick or <(cat f), bare or after eval, source or a program, or
	// cat f | sh
	read *regexp2.Regexp
	// The syntax check flag of each tool that has one
	checks map[string]*regexp.Regexp
	// The shells of the run patterns
	shellTools map[string]bool
}

var (
	// The dangerous rule: a run of a file curl or wget downloaded earlier in the text
	fetchThenRun = newDownloadThenRun(shells, fetchWriter)
	// A run of a file a cat heredoc wrote earlier in the text, which keeps the heredoc's body on the scan
	catThenRun = newDownloadThenRun(shells, catWriter)
)

// The matcher for runs through the shells named by the alternation shellNames of files the writer pattern's command writes. Launchers
// (path qualified, with valued options such as sudo -u USER or timeout 60), script interpreters and shell < FILE run FILE, and so does a
// command line a shell, PowerShell, cmd or su is given (bash -c 'bash job.sh', cmd /c "call j.bat")
func newDownloadThenRun(shellNames string, writer *regexp2.Regexp) *downloadThenRun {
	lines := launcherChain(inlineSpace)
	carrier := `(?:['"]?` + pipePathPrefix + `(?:` + shellNames + `|pwsh|powershell|cmd|su)(?:\.exe)?['"]?(?:` + inlineSpace + `++[^\s'";&|)` + "`" +
		`]++)*?` + inlineSpace + `++[-/](?:[a-z]*c|command)` + inlineSpace + `++['"]` + inlineSpace + `*+` + lines + `)?`
	run := runStart + lines + carrier + `(?:(?P<prog>['"]?` + pipePathPrefix + `(?P<tool>` + shellNames + `|` + scriptInterpreters + `)(?:\.exe)?['"]?)` +
		inlineSpace + `++(?P<flags>(?:-\S++` + inlineSpace + `++)*+)(?:<` + inlineSpace + `*+)?|(?:source|\.|call)` + inlineSpace + `++)?` +
		`['"]?(?:\./)?(?P<file>` + fetchFile + `)` + fetchTerminator
	tool := func(group string) string {
		return `['"]?` + pipePathPrefix + `(?P<` + group + `>` + shellNames + `|` + scriptInterpreters + `)(?:\.exe)?['"]?`
	}
	content := `(?:\$\(\s*+(?:cat\s++|<\s*+)|` + "`" + `\s*+cat\s++|<\(\s*+cat\s++)['"]?(?:\./)?(?P<file>` + fetchFile + `)`
	read := runStart + lines + carrier + `(?:(?:(?:eval|source|\.|` + tool("rtool") + `(?P<rflags>(?:` + inlineSpace + `++(?![$` + "`" + `<'"])[^\s;&|)` +
		"`" + `]++)*?))` + inlineSpace + `++)?['"]?` + content + `|cat` + inlineSpace + `++['"]?(?:\./)?(?P<piped>` + fetchFile + `)['"]?` + inlineSpace +
		`*+\|(?!\|)&?\s*+` + lines + tool("ptool") + fetchTerminator + `(?P<pargs>(?:` + inlineSpace + `++[^\s;&|)` + "`" + `]++)*+))`
	d := &downloadThenRun{
		writer:     writer,
		run:        regexp2.MustCompile(dialect(run), regexp2.IgnoreCase),
		read:       regexp2.MustCompile(dialect(read), regexp2.IgnoreCase),
		checks:     map[string]*regexp.Regexp{},
		shellTools: map[string]bool{},
	}
	for _, name := range strings.Split(shellNames, "|") {
		d.shellTools[name] = true
		d.checks[name] = shellCheckFlag
	}
	for name, flag := range checkOnlyFlags {
		d.checks[name] = flag
	}
	return d
}

// Files a text writes, each with the rune where its write ends
type writes map[string]int

// Whether the file was written before rune start
func (w writes) before(name string, start int) bool {
	end, ok := w[name]
	return ok && start >= end
}

// Last part of a path, its trailing slashes taken off: a cd between the write and the run (> /tmp/j; cd /tmp; sh j) still matches
func fileBase(path string) string {
	path = strings.TrimRight(path, "/")
	return path[strings.LastIndex(path, "/")+1:]
}

// Whether the text runs a file it wrote earlier. The lexer is the rule matcher's argument, and this matcher reads the text by pattern alone
func (d *downloadThenRun) search(_ shell.Lexer, text string) bool {
	rt := runesOf(text)
	n := len(rt.r)
	targets := writes{}
	add := func(name string, end int) {
		if _, ok := targets[name]; !ok {
			targets[name] = end
		}
	}
	for pos := 0; ; {
		fetch := rt.find(d.writer, pos, n)
		if fetch == nil {
			break
		}
		from := matchEnd(&fetch.Capture)
		end := n
		if k := strings.IndexAny(text[rt.at[from]:], "\n;&|"); k >= 0 {
			end = rt.index(rt.at[from] + k)
		}
		for m := rt.find(fetchTarget, from, end); m != nil; m, _ = fetchTarget.FindNextMatch(m) {
			add(fileBase(m.GroupByNumber(1).String()), matchEnd(&m.Capture))
		}
		if strings.ToLower(fetch.String()) == "curl" && remoteName(rt, from, end) {
			for m := rt.find(fetchURL, from, end); m != nil; m, _ = fetchURL.FindNextMatch(m) {
				name, _, _ := strings.Cut(m.String(), "?")
				name, _, _ = strings.Cut(name, "#")
				if name = fileBase(name); name != "" {
					add(name, end)
				}
			}
		}
		// One scan per fetch segment, never one per fetch word
		pos = end
	}
	if len(targets) == 0 {
		return false
	}
	first := n
	for _, end := range targets {
		first = min(first, end)
	}
	for m := rt.find(d.run, first, n); m != nil; m, _ = d.run.FindNextMatch(m) {
		// A path qualified program word can itself be the download: ./node.exe --version
		prog, _ := captured(m, "prog")
		prog = strings.Trim(prog, `'"`)
		ran := strings.Contains(prog, "/") && targets.before(fileBase(prog), m.RuneIndex)
		file, _ := captured(m, "file")
		ran = ran || targets.before(fileBase(file), m.RuneIndex) && !d.syntaxCheckOnly(m)
		if tool, _ := captured(m, "tool"); !ran && tool != "" {
			ran = d.operandRan(rt, m, targets)
		}
		if ran && !matches(lookupOnly, m.String()) {
			return true
		}
	}
	for m := rt.find(d.read, first, n); m != nil; m, _ = d.read.FindNextMatch(m) {
		name, _ := captured(m, "file")
		if name == "" {
			name, _ = captured(m, "piped")
		}
		if targets.before(fileBase(name), m.RuneIndex) && d.runsContent(m) {
			return true
		}
	}
	for m := rt.find(psReadRun, first, n); m != nil; m, _ = psReadRun.FindNextMatch(m) {
		for _, group := range psReadGroups {
			if name, ok := captured(m, group); ok {
				if targets.before(fileBase(strings.ReplaceAll(name, `\`, "/")), m.RuneIndex) {
					return true
				}
				break
			}
		}
	}
	return false
}

// Whether the fetch segment between the runes from and end has curl save under the URL's name: -O in a short option cluster, or
// --remote-name or --remote-name-all
func remoteName(rt *runeText, from, end int) bool {
	for m := rt.find(curlRemoteName, from, end); m != nil; m, _ = curlRemoteName.FindNextMatch(m) {
		cluster := m.GroupByNumber(1)
		if cluster == nil || len(cluster.Captures) == 0 || strings.Contains(cluster.String(), "O") {
			return true
		}
	}
	return false
}

// Whether every flag of the run is its tool's syntax check flag, so the run only parses FILE
func (d *downloadThenRun) syntaxCheckOnly(m *regexp2.Match) bool {
	tool, _ := captured(m, "tool")
	check := d.checks[strings.ToLower(tool)]
	flags, _ := captured(m, "flags")
	if check == nil || flags == "" {
		return false
	}
	words := strings.FieldsFunc(flags, strs.Space)
	if len(words) == 0 {
		return false
	}
	for _, flag := range words {
		if !check.MatchString(flag) {
			return false
		}
	}
	return true
}

// The options of a tool's words and the words from its operand on. An option's value is not an operand: bash -euo pipefail, python3 -W
// ignore, powershell -ExecutionPolicy Bypass. cmd's switches are /x words, and call only names the batch file after it
func (d *downloadThenRun) splitArgs(tool string, words []string) (flags, rest []string) {
	option := func(word string) bool { return strings.HasPrefix(word, "-") }
	valued := func(string) bool { return false }
	switch {
	case d.shellTools[tool]:
		option = func(word string) bool { return strings.HasPrefix(word, "-") || strings.HasPrefix(word, "+") }
		valued = shellValueFlag
	case tool == "cmd":
		option = func(word string) bool { return strings.HasPrefix(word, "/") || strings.ToLower(word) == "call" }
	case strings.HasPrefix(tool, "python"):
		valued = func(word string) bool { return word == "-W" || word == "-X" }
	case tool == "node":
		valued = func(word string) bool { return word == "-r" || word == "--require" || word == "--import" }
	case tool == "ruby":
		valued = func(word string) bool { return word == "-r" || word == "-I" }
	case tool == "pwsh" || tool == "powershell":
		valued = func(word string) bool { return matches(psValueFlag, word) }
	}
	i := 0
	for i < len(words) && option(words[i]) {
		flags = append(flags, words[i])
		if valued(words[i]) {
			i += 2
		} else {
			i++
		}
	}
	return flags, words[min(i, len(words)):]
}

// Whether a shell option takes the next word as its value: a - or + and letters ending in o or O (-o, -euo, +O)
func shellValueFlag(word string) bool {
	if len(word) < 2 || word[0] != '-' && word[0] != '+' || word[len(word)-1] != 'o' && word[len(word)-1] != 'O' {
		return false
	}
	for _, c := range word[1 : len(word)-1] {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z') {
			return false
		}
	}
	return true
}

// Whether every one of the flags, at least one, is the tool's syntax check flag
func (d *downloadThenRun) checkOnly(tool string, flags []string) bool {
	check := d.checks[tool]
	if check == nil || len(flags) == 0 {
		return false
	}
	for _, flag := range flags {
		if !check.MatchString(flag) {
			return false
		}
	}
	return true
}

// Whether the run's real operand is a file written before it: bash -o pipefail job.sh, powershell -ExecutionPolicy Bypass -File .\j.ps1,
// or the file of a < redirect when the run has no operand
func (d *downloadThenRun) operandRan(rt *runeText, m *regexp2.Match, targets writes) bool {
	tool, _ := captured(m, "tool")
	tool = strings.ToLower(tool)
	args := ""
	if a := rt.find(runArgs, matchEnd(&m.GroupByName("prog").Capture), len(rt.r)); a != nil {
		args = a.String()
	}
	cleaned, _ := runRedirect.Replace(args, " ", -1, -1)
	flags, rest := d.splitArgs(tool, strings.FieldsFunc(cleaned, strs.Space))
	operand, found := "", len(rest) > 0
	if found {
		operand = rest[0]
	} else if stdin, _ := runStdin.FindStringMatch(args); stdin != nil {
		operand, found = stdin.GroupByNumber(1).String(), true
	}
	if !found || d.checkOnly(tool, flags) {
		return false
	}
	return targets.before(fileBase(strings.ReplaceAll(strings.Trim(operand, `'"`), `\`, "/")), m.RuneIndex)
}

// Whether a read of FILE's content runs it: bash -n <(cat f), cat f | bash -n and cat f | python3 -m json.tool don't. A substitution
// handed to another program's script as an argument (bash other.sh "$(cat f)") runs nothing, and a piped program reads its code from
// stdin unless a script or -c or -m operand comes first, or a flag is - or a shell's -s
func (d *downloadThenRun) runsContent(m *regexp2.Match) bool {
	tool, _ := captured(m, "rtool")
	if tool == "" {
		tool, _ = captured(m, "ptool")
	}
	tool = strings.ToLower(tool)
	raw, _ := captured(m, "rflags")
	if raw == "" {
		raw, _ = captured(m, "pargs")
	}
	// Redirections such as > run.log and 2>&1 are not operands
	cleaned, _ := runRedirect.Replace(raw, " ", -1, -1)
	flags, rest := d.splitArgs(tool, strings.FieldsFunc(cleaned, strs.Space))
	if d.checkOnly(tool, flags) {
		return false
	}
	if _, piped := captured(m, "piped"); !piped {
		return len(rest) == 0
	}
	if len(rest) == 0 {
		return true
	}
	for _, flag := range flags {
		if flag == "-" || d.shellTools[tool] && stdinScript(flag) {
			return true
		}
	}
	return false
}

// Whether a shell flag cluster holds s, which reads the script from stdin
func stdinScript(flag string) bool {
	if len(flag) < 2 || flag[0] != '-' {
		return false
	}
	for _, c := range flag[1:] {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z') {
			return false
		}
	}
	return strings.Contains(flag[1:], "s")
}

// Copies of the command the detection passes read, in order: heredoc bodies cat writes out dropped, provably inert bodies dropped, and the
// command itself. The hardline and deny floors (floors) always read the command as well, so they read every body: what can run a file
// written earlier in the text has no end (mv then run, a variable, make, git hooks, a bin folder, rc files), so recognizing runs can't keep
// a body off the floors. The dangerous prompt, where a miss costs one prompt, reads the command only when a body cat writes runs later in
// it (cat > job.sh <<'EOF' ... bash job.sh: the body is code, not data). The dropped copies still show a command after the terminator that
// a quote in a body hid
func heredocSources(l shell.Lexer, command string, floors bool) []string {
	data := terminal.DropDataHeredocs(command)
	sources := []string{data}
	if code := terminal.DropInertHeredocs(command); code != data {
		sources = append(sources, code)
	}
	if (floors || data != command && catThenRun.search(l, data)) && !slices.Contains(sources, command) {
		sources = append(sources, command)
	}
	return sources
}
