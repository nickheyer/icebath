package detect

import (
	"regexp"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Two-step linear detector for download-then-execute commands (curl/wget writing a file that is later executed).
// Separates target collection from execution matching to avoid quadratic backtracking on large commands.

const (
	// Horizontal whitespace so run patterns match within a single line.
	inlineSpace = `[^\S\n]`
	// Valid delimiters immediately following a filename token.
	fetchTerminator = `(?=[\s;&|)` + "`" + `'"]|$)`
	// Single filename token without whitespace, operators, quotes, or parens.
	fetchFile = `[^\s;&|<>'"` + "`" + `()]++`
	// Script interpreters that execute a file operand.
	scriptInterpreters = `python[0-9.]*+|perl|ruby|node|php|pwsh|powershell|cmd`
	// Command start prefix: after separator/paren, compound keywords, and VAR=value assignments.
	runStart = `[;&|\n(]\s*+(?:(?:[{!]|if|then|do|else|elif|while|until)` + inlineSpace + `++)*+(?:\w++=\S*+` + inlineSpace + `++)*+`
)

var (
	// Download commands.
	fetchWriter = regexp2.MustCompile(dialect(`\b(?:curl|wget)\b`), regexp2.IgnoreCase)
	// Command writing a heredoc body to a file.
	catWriter = regexp2.MustCompile(dialect(`\bcat\b`), regexp2.None)
	// Downloaded output path via -o, -O, --output, --output-document, or redirection (group 1).
	fetchTarget = regexp2.MustCompile(dialect(`(?:\s-[a-z]*o\s*+|\s--output(?:-document)?(?:=|\s++)|>[>|]?\s*+)['"]?(`+fetchFile+`)`), regexp2.IgnoreCase)
	// curl -O / --remote-name flags saving under the URL filename.
	curlRemoteName = regexp2.MustCompile(dialect(`\s(?:-([A-Za-z]++)|--remote-name(?:-all)?)(?=\s|$)`), regexp2.None)
	// URL operand in a download command.
	fetchURL = regexp2.MustCompile(dialect(`(?<![a-z0-9+.-])[a-z][a-z0-9+.-]*+://[^\s;&|<>'"`+"`"+`()]++`), regexp2.IgnoreCase)
	// Run arguments up to the segment terminator, preserving & inside redirections like 2>&1.
	runArgs = regexp2.MustCompile(dialect(`\G(?:[^\n;&|)`+"`"+`]|(?<=[<>])&)*+`), regexp2.None)
	// Redirection operator and target to strip before inspecting operands.
	runRedirect = regexp2.MustCompile(dialect(`\d*+[<>]++&?+\s*+[^\s<>]*+`), regexp2.None)
	// Stdin redirection and filename (group 1).
	runStdin = regexp2.MustCompile(dialect(`(?<![<\S])0?<(?![<(&])\s*+([^\s<>]++)`), regexp2.None)
	// command -v / -V lookups do not execute the target.
	lookupOnly = regexp2.MustCompile(dialect(`\bcommand(?:\s+-[a-uw-zA-UW-Z]+)*\s+-[a-zA-Z]*[vV]`), regexp2.IgnoreCase)
	// PowerShell file-content execution via Invoke-Expression, [scriptblock]::Create, pipeline to iex, or dot-sourcing/call.
	psReadRun = regexp2.MustCompile(dialect(`\b(?:iex|invoke-expression)\b(?:`+inlineSpace+`++-command\b)?(?:[($'"]|`+inlineSpace+`)*+`+psRead("iex")+
		`|\[scriptblock\]::create\((?:[($'"]|`+inlineSpace+`)*+`+psRead("block")+
		`|`+psRead("piped")+`['"]?(?:`+inlineSpace+`++-\w++)*+`+inlineSpace+`*+\|`+inlineSpace+`*+(?:iex|invoke-expression)\b`+
		`|(?<=["'{;(])`+inlineSpace+`*+[.&]`+inlineSpace+`++['"]?(?P<sourced>`+fetchFile+`)`), regexp2.IgnoreCase)
	// Named capture groups in psReadRun holding the file path.
	psReadGroups = []string{"iex", "block", "piped", "sourced"}
)

// psRead builds a PowerShell file-read regex capturing the filename into group.
func psRead(group string) string {
	return `\b(?:gc|get-content|cat|type)(?:` + inlineSpace + `++-\w++)*+` + inlineSpace + `++['"]?(?P<` + group + `>` + fetchFile + `)`
}

// Syntax-check-only flags per interpreter (perl -c is excluded because it runs BEGIN/use blocks). A shell's -n is read by shell.Calls.
var checkOnlyFlags = map[string]*regexp.Regexp{
	"node": regexp.MustCompile(`\A(?:-c|--check)\z`),
	"ruby": regexp.MustCompile(`\A-w?c[cw]*\z`),
	"php":  regexp.MustCompile(`\A-l\z`),
}

// downloadThenRun detects when a file written earlier in the same command is executed.
type downloadThenRun struct {
	writer *regexp2.Regexp
	// Matches direct execution via shell, interpreter, source/., call, or path.
	run *regexp2.Regexp
	// Matches indirect execution of file contents via $(cat f), $(< f), <(cat f), or cat f | sh.
	read *regexp2.Regexp
	// Syntax-check flag patterns by tool name.
	checks map[string]*regexp.Regexp
	// Known POSIX shell names.
	shellTools map[string]bool
}

var (
	// Dangerous rule for executing a file downloaded earlier by curl or wget.
	fetchThenRun = newDownloadThenRun(shells, fetchWriter)
	// Detects when a file written earlier by a cat heredoc is executed so the heredoc body is included in scans.
	catThenRun = newDownloadThenRun(shells, catWriter)
)

// newDownloadThenRun compiles patterns matching commands that execute files written by writer across launchers and carriers.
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
	for name := range shell.Shells {
		d.shellTools[name] = true
	}
	for name, flag := range checkOnlyFlags {
		d.checks[name] = flag
	}
	return d
}

// writes maps each written filename to the rune offset where its write finishes.
type writes map[string]int

// before reports whether name was written by rune offset start or earlier.
func (w writes) before(name string, start int) bool {
	end, ok := w[name]
	return ok && start >= end
}

// fileBase returns the basename of path after stripping trailing slashes.
func fileBase(path string) string {
	path = strings.TrimRight(path, "/")
	return path[strings.LastIndex(path, "/")+1:]
}

// search reports whether text executes any file written earlier in the same command.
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
		// Advance past the entire fetch segment in one step.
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
		// A path-qualified executable can itself be the downloaded binary (e.g., ./node.exe --version).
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

// remoteName reports whether curl has -O or --remote-name in the segment [from, end).
func remoteName(rt *runeText, from, end int) bool {
	for m := rt.find(curlRemoteName, from, end); m != nil; m, _ = curlRemoteName.FindNextMatch(m) {
		cluster := m.GroupByNumber(1)
		if cluster == nil || len(cluster.Captures) == 0 || strings.Contains(cluster.String(), "O") {
			return true
		}
	}
	return false
}

// syntaxCheckOnly reports whether all matched flags are syntax-check-only flags for the tool. Shells qualify only when no option
// interpretation executes the file (for example bash -n).
func (d *downloadThenRun) syntaxCheckOnly(m *regexp2.Match) bool {
	tool, _ := captured(m, "tool")
	tool = toolName(tool)
	flags, _ := captured(m, "flags")
	words := strings.FieldsFunc(flags, strs.Space)
	if d.shellTools[tool] {
		file, _ := captured(m, "file")
		runs, stdin, _ := readRuns(tool, append(words, file))
		return len(words) > 0 && !stdin && !slices.Contains(runs, file)
	}
	check := d.checks[tool]
	if check == nil || len(words) == 0 {
		return false
	}
	for _, flag := range words {
		if !check.MatchString(flag) {
			return false
		}
	}
	return true
}

// toolName returns the name a matched tool is read under: the shell shell.ShellName reads it as, or the lowercased name.
func toolName(tool string) string {
	if base, ok := shell.ShellName(tool); ok {
		return base
	}
	return strings.ToLower(tool)
}

// readRuns extracts script operands, inline command strings, and stdin-execution flags across all executing option interpretations for
// shell, PowerShell, and cmd invocations. Returns ok=false for other tools.
func readRuns(tool string, words []string) (runs []string, stdin, ok bool) {
	if shell.CmdName(tool) {
		// cmd runs the program at the front of its /c, /k or /r line (after call), and reads commands from standard input without one.
		lines := shell.CmdRuns(words)
		for _, line := range lines {
			if parts, err := shell.SplitPunct(line, "", false); err == nil && len(parts) > 0 {
				if strings.EqualFold(parts[0], "call") && len(parts) > 1 {
					parts = parts[1:]
				}
				runs = append(runs, parts[0])
			}
		}
		return runs, len(lines) == 0, true
	}
	if _, ps := shell.PowerShellName(tool); ps {
		for _, run := range shell.PowerShellRuns(tool, words) {
			value := run.Value(words)
			switch {
			case (run.Kind == "file" || run.Kind == "command") && len(value) > 0:
				runs = append(runs, value[0])
			case run.Kind == "command":
				stdin = true
			}
		}
		return runs, stdin, true
	}
	if _, isShell := shell.ShellName(tool); !isShell {
		return nil, false, false
	}
	for _, call := range shell.Calls(tool, words) {
		if call.NoExec {
			continue
		}
		if call.Has {
			runs = append(runs, call.Code)
		}
		if script, ok := call.Script(words); ok {
			runs = append(runs, script)
		}
		stdin = stdin || call.ReadsStdin(words)
	}
	return runs, stdin, true
}

// splitArgs separates leading flags (and their option values) from positional operands for interpreters not handled by readRuns.
func (d *downloadThenRun) splitArgs(tool string, words []string) (flags, rest []string) {
	option := func(word string) bool { return strings.HasPrefix(word, "-") }
	valued := func(string) bool { return false }
	switch {
	case strings.HasPrefix(tool, "python"):
		valued = func(word string) bool { return word == "-W" || word == "-X" }
	case tool == "node":
		valued = func(word string) bool { return word == "-r" || word == "--require" || word == "--import" }
	case tool == "ruby":
		valued = func(word string) bool { return word == "-r" || word == "-I" }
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

// checkOnly reports whether flags is non-empty and consists solely of syntax-check flags for tool.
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

// operandRan reports whether the run's target operand or stdin redirect matches a previously written file.
func (d *downloadThenRun) operandRan(rt *runeText, m *regexp2.Match, targets writes) bool {
	tool, _ := captured(m, "tool")
	tool = toolName(tool)
	args := ""
	if a := rt.find(runArgs, matchEnd(&m.GroupByName("prog").Capture), len(rt.r)); a != nil {
		args = a.String()
	}
	cleaned, _ := runRedirect.Replace(args, " ", -1, -1)
	words := strings.FieldsFunc(cleaned, strs.Space)
	redirected := ""
	if stdin, _ := runStdin.FindStringMatch(args); stdin != nil {
		redirected = stdin.GroupByNumber(1).String()
	}
	written := func(operand string) bool {
		return targets.before(fileBase(strings.ReplaceAll(strings.Trim(operand, `'"`), `\`, "/")), m.RuneIndex)
	}
	if runs, stdin, ok := readRuns(tool, words); ok {
		return slices.ContainsFunc(runs, written) || stdin && redirected != "" && written(redirected)
	}
	flags, rest := d.splitArgs(tool, words)
	operand, found := "", len(rest) > 0
	if found {
		operand = rest[0]
	} else if redirected != "" {
		operand, found = redirected, true
	}
	if !found || d.checkOnly(tool, flags) {
		return false
	}
	return written(operand)
}

// runsContent reports whether a matched substitution or pipeline executes the read file's content.
func (d *downloadThenRun) runsContent(m *regexp2.Match) bool {
	tool, _ := captured(m, "rtool")
	if tool == "" {
		tool, _ = captured(m, "ptool")
	}
	tool = toolName(tool)
	raw, _ := captured(m, "rflags")
	if raw == "" {
		raw, _ = captured(m, "pargs")
	}
	// Strip redirections such as > run.log and 2>&1 before checking operands.
	cleaned, _ := runRedirect.Replace(raw, " ", -1, -1)
	words := strings.FieldsFunc(cleaned, strs.Space)
	_, piped := captured(m, "piped")
	// Content to inspect appears either as the positional word after flags or piped on stdin.
	const content = "\x00content"
	if !piped {
		words = append(words, content)
	}
	if runs, stdin, ok := readRuns(tool, words); ok {
		return piped && stdin || slices.Contains(runs, content)
	}
	flags, rest := d.splitArgs(tool, words)
	if d.checkOnly(tool, flags) {
		return false
	}
	if !piped {
		return len(rest) == 1
	}
	return len(rest) == 0 || slices.Contains(flags, "-")
}

// heredocSources returns command copies for detection passes: with data heredocs dropped, with inert heredocs dropped,
// and (for floors or when a cat heredoc file is executed later) the full raw command.
func heredocSources(l shell.Lexer, command string, floors bool) []string {
	data := shell.DropDataHeredocs(command)
	sources := []string{data}
	if code := shell.DropInertHeredocs(command); code != data {
		sources = append(sources, code)
	}
	if (floors || data != command && catThenRun.search(l, data)) && !slices.Contains(sources, command) {
		sources = append(sources, command)
	}
	return sources
}
