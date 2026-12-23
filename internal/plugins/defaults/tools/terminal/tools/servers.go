package tools

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	lex "github.com/lotekrelay/icebath/v2/internal/approvals/shell"
)

// The long-lived server patterns match a server name anywhere, so a command that only mentions one (`grep -rn uvicorn .`,
// `ls node_modules/vite`, `npm install nodemon`) would be refused too. A command segment is excused when the word it executes is known to
// treat its arguments as data, or when it is a bounded form of a server command. Everything else keeps the anywhere match: an unknown
// wrapper (`runner-a uvicorn`) is still refused, so the closed set is the excuse list, never a launcher list. An excuse can only turn
// a refusal into a run; nothing here refuses a command the patterns do not match.

// The patterns below are compiled on first use.
var (
	// Separators between the segments of one command.
	segmentSplit = lazyRegexp(`[;&|\n]+`)
	// File descriptor redirects (`2>&1`, `&>log`), which are no separators.
	fdRedirect = lazyRegexp(`\d*[<>]&(?:\d+|-)?|&>>?`)
	// A redirect to /dev/null, which writes no file the next segment could run.
	nullRedirect = lazyRegexp(`\d*>>?\s*/dev/null`)
	// The end of a flag glued to a redirect or a closer (`-f>out.txt`, `--follow)`).
	flagEnd = lazyRegexp(`[>)}]`)
	// An environment assignment before a command.
	envAssignment = lazyRegexp(`^[A-Za-z_]\w*=`)
	// A duration argument, as sleep and timeout take one.
	durationWord = lazyRegexp(`^\d+(?:\.\d+)?[smhd]?$`)
	// A Python interpreter's name.
	pythonName = lazyRegexp(`^(?:python[\d.]*|py)$`)
)

// maxExcusable is the segment count past which nothing is excused, which bounds the cost of a pathological command.
const maxExcusable = 2000

// wordSet returns an accessor that builds a lookup set from space-separated words on first use and returns the same set on every call.
func wordSet(words string) func() map[string]bool {
	return sync.OnceValue(func() map[string]bool {
		set := map[string]bool{}
		for _, word := range strings.Fields(words) {
			set[word] = true
		}
		return set
	})
}

// Word sets the excuse checks read, each built on first use, and the folders of system programs.
var (
	logFollowers           = wordSet("tail docker docker-compose podman nerdctl kubectl oc journalctl")
	packagePlainOptions    = wordSet("-q --quiet -y --yes -g --global -v --verbose --no-cache --no-cache-dir --no-input --disable-pip-version-check")
	gitPlainGlobals        = wordSet("--no-pager -P -p --paginate --bare --no-replace-objects --literal-pathspecs")
	keywords               = wordSet("then do else elif if while until !")
	composeValueFlags      = wordSet("-f --file -p --project-name --project-directory --profile --env-file")
	dockerReports          = wordSet("ps port config images version ls inspect")
	packageTools           = wordSet("npm pnpm yarn bun pip pip3 uv poetry pdm pipx brew apt apt-get apk dnf conda cargo gem")
	viteLaunchers          = wordSet("npx bunx pnpx npm pnpm yarn bun exec dlx x")
	packageDataSubcommands = wordSet("install i add update up upgrade remove rm uninstall ls list view info show why outdated audit ci pkg search " +
		"freeze download sync lock")
	dataCommands = wordSet("echo printf cat ls ll dir type grep egrep fgrep rg ag ack head wc stat du df file which whereis whence rm " +
		"rmdir mkdir cp mv ln touch chmod chown cd pushd test [ sed awk sort uniq cut tr jq yq tree basename dirname realpath readlink diff " +
		"cmp tar zip unzip fd find tail tee locate pgrep ps lsof curl wget git export unset column nl base64 xxd od fold paste tac rev comm " +
		"md5sum sha256sum shasum true false done fi esac")
	// Directories whose programs keep their plain name: `./echo` is a local script, `/usr/bin/echo` is echo.
	systemBins = []string{"/bin/", "/sbin/", "/usr/bin/", "/usr/sbin/", "/usr/local/bin/", "/opt/homebrew/bin/"}
)

// hasFlag reports whether args carry one of the short letters (alone or in a cluster such as `-fn` or `-100f`) or one of the long
// options, bare or with a value (`--follow=name`).
func hasFlag(args []string, short string, long ...string) bool {
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "--"):
			name, _, _ := strings.Cut(arg, "=")
			if slices.Contains(long, name) {
				return true
			}
		case strings.HasPrefix(arg, "-") && short != "" && strings.ContainsAny(arg, short):
			return true
		}
	}
	return false
}

// gitRunsCommand reports git forms that execute a command named in their arguments. Options before the subcommand are git's own
// (`-c alias.x=!cmd`); after it they belong to the subcommand (`switch -c name`).
func gitRunsCommand(args []string) bool {
	plain := gitPlainGlobals()
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		switch {
		case args[i] == "-C":
			i += 2
		case plain[args[i]]:
			i++
		default:
			// `-c alias.x=!cmd`, or an option this walk cannot place.
			return true
		}
	}
	subcommand, rest := "", []string(nil)
	if i < len(args) {
		subcommand, rest = args[i], args[i+1:]
	}
	switch subcommand {
	case "bisect", "difftool", "mergetool", "filter-branch":
		return true
	case "submodule":
		return slices.Contains(rest, "foreach")
	case "rebase":
		return hasFlag(rest, "x") || slices.ContainsFunc(rest, func(a string) bool { return strings.HasPrefix(a, "--exec") })
	case "grep":
		return slices.ContainsFunc(rest, func(a string) bool {
			return strings.HasPrefix(a, "-O") || strings.HasPrefix(a, "--open-files-in-pager")
		})
	}
	return false
}

// dataException reports whether args make data command word stop being data: an argument makes it run a command or never exit.
func dataException(word string, args []string) bool {
	switch word {
	case "find":
		return slices.ContainsFunc(args, func(a string) bool { return a == "-exec" || a == "-execdir" || a == "-ok" || a == "-okdir" })
	case "tail":
		// `--f...` can only abbreviate `--follow` among tail's long options.
		return hasFlag(args, "fF") || slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--f") })
	case "git":
		return gitRunsCommand(args)
	case "fd":
		return hasFlag(args, "xX", "--exec", "--exec-batch")
	case "rg":
		return hasFlag(args, "", "--pre", "--hostname-bin")
	case "ag":
		return hasFlag(args, "", "--pager")
	case "sort":
		return hasFlag(args, "", "--compress-program")
	case "tar":
		return slices.Contains(args, "-I") || hasFlag(args, "", "--to-command", "--checkpoint-action", "--use-compress-program")
	}
	return false
}

// baseName returns the part of a path after its last slash.
func baseName(word string) string {
	return word[strings.LastIndexByte(word, '/')+1:]
}

// program is one command a segment may execute: the word it executes, lowercased, with a system folder dropped, and its arguments.
type program struct {
	word string
	args []string
}

// segmentRead collects unique commands a segment may execute via the approvals reader, bounded by the whole-line lexer.
type segmentRead struct {
	l        lex.Lexer
	programs []program
	// Command words and argument lists already inspected
	seen map[string]bool
	// True when a command could not be resolved so the segment falls back to anywhere matching
	lost bool
	// True when the segment runs a detacher directly or as a wrapper
	detached bool
}

// detachers detach a command from the terminal (nohup, setsid) or disown a running shell job, keyed by approvals-reader wrapper name.
var detachers = []string{"nohup", "setsid", "disown"}

// detacher reports whether word resolves to a detacher under any path or spelling recognized by the approvals reader.
func detacher(word string) bool {
	name, _ := lex.WrapperName(word)
	return slices.Contains(detachers, name)
}

// openSubstitutions turns each command and process substitution opener into a segment separator, so the command it embeds starts a
// segment. No opener overlaps another or forms again from a replacement, so replacing them one after another matches a single pass.
func openSubstitutions(command string) string {
	for _, opener := range []string{"$(", "<(", ">("} {
		command = strings.ReplaceAll(command, opener, ";")
	}
	return command
}

// detaches reports whether an unquoted command invokes a detacher directly, inside a substitution, or behind wrappers and shell strings.
// Falls back to scanning raw tokens if the approvals reader exceeds its limits.
func detaches(unquoted string) bool {
	s := splitSegments(openSubstitutions(unquoted))
	l := lex.New(unquoted)
	for _, text := range s.texts {
		read := segmentRead{l: l, seen: map[string]bool{}}
		err := l.Run(func() { read.tokens(strings.Fields(strings.TrimRight(text, ")} \t\r"))) })
		if read.detached {
			return true
		}
		if err != nil || read.lost || l.Incomplete() != "" {
			return slices.ContainsFunc(s.texts, func(text string) bool {
				return slices.ContainsFunc(strings.Fields(text), func(token string) bool { return detacher(strings.Trim(token, "(){}")) })
			})
		}
	}
	return false
}

// tokens reads the command a token list runs, past group openers, keywords and environment assignments (see word), and reports whether
// the list holds a command.
func (s *segmentRead) tokens(tokens []string) bool {
	keyword, assignment := keywords(), envAssignment()
	for i, token := range tokens {
		word := strings.ToLower(strings.TrimLeft(token, "({"))
		if slices.ContainsFunc(systemBins, func(dir string) bool { return strings.HasPrefix(word, dir) }) && !strings.Contains(word, "..") {
			word = baseName(word)
		}
		// An empty word is a spaced group opener: `( grep vite x )`.
		if word == "" || keyword[word] || assignment.MatchString(token) {
			continue
		}
		s.word(word, tokens[i+1:])
		return true
	}
	return false
}

// word records commands that word may execute with args: delegated inner commands (see handsOn) or word itself otherwise.
// Deduplicates identical command/argument pairs across multiple option interpretations.
func (s *segmentRead) word(word string, args []string) {
	s.l.Enter()
	defer s.l.Leave()
	s.l.Charge(len(args) + 1)
	key := strings.Join(append([]string{word}, args...), "\x00")
	if s.lost || s.seen[key] {
		return
	}
	s.seen[key] = true
	s.detached = s.detached || detacher(word)
	if !s.handsOn(word, args) {
		s.programs = append(s.programs, program{word, args})
	}
}

// handsOn recursively inspects commands delegated by wrappers (sudo, env, timeout, etc.), shell -c strings, or cmd lines via the
// approvals reader, returning true if word delegated to inner commands. Non-system paths, wrappers without a target command, and shells
// reading files or stdin do not delegate. Wrappers constructing commands at runtime mark the segment lost.
func (s *segmentRead) handsOn(word string, args []string) bool {
	if strings.ContainsAny(word, `/\`) {
		return false
	}
	var texts [][]string
	switch _, isShell := lex.ShellName(word); {
	case isShell:
		for _, call := range s.l.Calls(word, args) {
			if !call.Command || !call.Has {
				return false
			}
			texts = append(texts, strings.Fields(call.Code))
		}
	case lex.CmdName(word):
		for _, line := range lex.CmdRuns(args) {
			texts = append(texts, strings.Fields(line))
		}
	default:
		if _, wrapper := lex.WrapperName(word); !wrapper {
			return false
		}
		for _, run := range s.l.Runs(word, args) {
			switch {
			case run.Unknown != "":
				s.lost = true
				return true
			case run.Shell:
				texts = append(texts, strings.Fields(run.Code))
			default:
				texts = append(texts, run.Argv(args))
			}
		}
	}
	handed := false
	for _, tokens := range texts {
		if s.tokens(tokens) {
			handed = true
		}
	}
	return handed
}

// viteOneShot reports `vite build` or `vite optimize` with vite itself as the command (`nodemon --exec vite build` is not) and no watch
// flag, since a watched build never exits.
func viteOneShot(words []string) bool {
	launchers, assignment := viteLaunchers(), envAssignment()
	for i := 0; i+1 < len(words); i++ {
		if words[i][strings.LastIndexAny(words[i], `/\`)+1:] != "vite" || words[i+1] != "build" && words[i+1] != "optimize" {
			continue
		}
		for _, w := range words[:i] {
			if !launchers[w] && !strings.HasPrefix(w, "-") && !assignment.MatchString(w) {
				return false
			}
		}
		return !hasFlag(words, "w", "--watch")
	}
	return false
}

// boundedServer reports a server command that exits by itself: a one-shot build or a configuration check.
func boundedServer(word string, args, tokens []string) bool {
	if baseName(word) == "gunicorn" {
		return slices.Contains(args, "--check-config")
	}
	lower := make([]string, len(tokens))
	for i, token := range tokens {
		lower[i] = strings.ToLower(token)
	}
	return viteOneShot(lower)
}

// skipOptions returns the index of the first argument past leading options, a value flag of compose taking its value too.
func skipOptions(args []string) int {
	valued := composeValueFlags()
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		if valued[args[i]] {
			i += 2
		} else {
			i++
		}
	}
	return i
}

// detachedComposeUp reports `docker compose [options] up -d`, which returns once the containers started.
func detachedComposeUp(word string, args []string) bool {
	if word != "docker" || len(args) == 0 || args[0] != "compose" {
		return false
	}
	// What follows a bare `--` belongs to another program, so a `-d` there does not count.
	own := args[1:]
	if at := slices.Index(args, "--"); at >= 1 {
		own = args[1:at]
	}
	i := skipOptions(own)
	if i >= len(own) || own[i] != "up" {
		return false
	}
	return slices.ContainsFunc(own[i:], func(a string) bool { return a == "-d" || a == "--detach" })
}

// dataCommand reports whether word only reads, writes or lists what its arguments name.
func dataCommand(word string, args []string) bool {
	switch {
	case word == "command":
		return len(args) > 0 && (args[0] == "-v" || args[0] == "-V")
	case word == "uv" && len(args) > 0 && args[0] == "pip",
		pythonName().MatchString(baseName(word)) && len(args) > 1 && args[0] == "-m" && args[1] == "pip":
		args = args[slices.Index(args, "pip")+1:]
	case !packageTools()[word]:
		return dataCommands()[word] && !dataException(word, args)
	}
	// Only options known to take no value may precede the subcommand: after any other, a "subcommand" may be that option's value
	// (`npm --prefix install run dev`).
	plain := packagePlainOptions()
	i := 0
	for i < len(args) && plain[args[i]] {
		i++
	}
	return i < len(args) && packageDataSubcommands()[args[i]]
}

// followsLogs reports a log follower anywhere in a segment, behind any wrapper (`command tail -f app.log`, `docker compose logs -f`). It
// names no server, so it is found by its own shape.
func followsLogs(tokens []string) bool {
	followers, end := logFollowers(), flagEnd()
	seen := map[string]bool{}
	for i, token := range tokens {
		name := strings.ToLower(baseName(strings.TrimLeft(token, "({")))
		if !followers[name] || seen[name] {
			continue
		}
		// A name's first occurrence has every later one's arguments after it.
		seen[name] = true
		rest := make([]string, 0, len(tokens)-i-1)
		for _, arg := range tokens[i+1:] {
			rest = append(rest, end.Split(arg, 2)[0])
		}
		switch {
		case name == "tail":
			if dataException("tail", rest) {
				return true
			}
		case name == "journalctl":
			if hasFlag(rest, "f", "--follow") {
				return true
			}
		default:
			// Before `logs`, `-f` is compose's file option.
			if at := slices.Index(rest, "logs"); at >= 0 && hasFlag(rest[at+1:], "f", "--follow") {
				return true
			}
		}
	}
	return false
}

// returnsPromptly reports commands that are no data commands but end by themselves: a timed sleep, a docker report.
func returnsPromptly(word string, args []string) bool {
	switch word {
	case "sleep":
		duration := durationWord()
		return len(args) > 0 && !slices.ContainsFunc(args, func(a string) bool { return !duration.MatchString(a) })
	case "docker":
		own := args
		if len(args) > 0 && args[0] == "compose" {
			own = args[1:]
		}
		i := skipOptions(own)
		return i < len(own) && dockerReports()[own[i]]
	}
	return false
}

// parsedSegment holds a segment with all executed commands resolved.
type parsedSegment struct {
	programs []program
	tokens   []string
}

// every reports whether the segment executes at least one command and every command it may execute satisfies f.
func (p *parsedSegment) every(f func(program) bool) bool {
	return p != nil && len(p.programs) > 0 && !slices.ContainsFunc(p.programs, func(c program) bool { return !f(c) })
}

// parseSegment parses an excusable segment, returning nil to fall back to anywhere matching when it contains substitutions
// (`echo $(npm run dev)`), unbalanced `)` from a case arm (`dev ) npm run dev ;;`), or exceeds the whole-line lexer bounds in l.
// A trailing `)` or `}` only closes a subshell or command group.
func parseSegment(l lex.Lexer, segment string) *parsedSegment {
	body := strings.TrimRight(segment, ")} \t\r")
	if slices.ContainsFunc(substitutions, func(marker string) bool { return strings.Contains(segment, marker) }) ||
		strings.Count(body, ")") > strings.Count(body, "(") {
		return nil
	}
	tokens := strings.Fields(body)
	read := segmentRead{l: l, seen: map[string]bool{}}
	if err := l.Run(func() { read.tokens(tokens) }); err != nil || read.lost || l.Incomplete() != "" {
		return nil
	}
	return &parsedSegment{programs: read.programs, tokens: tokens}
}

// namesServer reports whether text names a long-lived server or watcher anywhere.
func namesServer(text string) bool {
	return slices.ContainsFunc(longLived(), func(pattern *regexp.Regexp) bool { return pattern.MatchString(text) })
}

// serverSegments holds the segments of one command and what surrounds each, each table built in one pass so a long command costs linear
// time.
type serverSegments struct {
	texts      []string
	separators []string
	parsed     []*parsedSegment
	data       []bool
	// Per segment: its output reaches something that is no data command and may run it (`echo npm run dev | tee x | sh`).
	toRunner []bool
	// Per segment: it, or a tee it is piped into, writes its text to a file.
	writes []bool
	// Per segment: every later segment is empty, a data command, or returns promptly.
	harmless []bool
}

// blankRedirect replaces a file descriptor redirect: `2>&1` writes nothing, while `&>file` and `>&file` still write a file.
func blankRedirect(text string) string {
	if strings.HasPrefix(text, "&>") || strings.HasSuffix(text, "&") {
		return " > "
	}
	return " "
}

// withoutNullRedirects blanks redirects to /dev/null that end at a word end, a `)` or a `}`.
func withoutNullRedirects(text string) string {
	var b strings.Builder
	last := 0
	for _, loc := range nullRedirect().FindAllStringIndex(text, -1) {
		if end := loc[1]; end < len(text) && !strings.ContainsRune(" \t\n\r\v\f)}", rune(text[end])) {
			continue
		}
		b.WriteString(text[last:loc[0]])
		b.WriteByte(' ')
		last = loc[1]
	}
	b.WriteString(text[last:])
	return b.String()
}

// splitSegments splits an unquoted command into its segments and the separators between them.
func splitSegments(unquoted string) *serverSegments {
	command := fdRedirect().ReplaceAllStringFunc(unquoted, blankRedirect)
	s := &serverSegments{}
	last := 0
	for _, loc := range segmentSplit().FindAllStringIndex(command, -1) {
		s.texts = append(s.texts, command[last:loc[0]])
		s.separators = append(s.separators, command[loc[0]:loc[1]])
		last = loc[1]
	}
	s.texts = append(s.texts, command[last:])
	return s
}

// piped reports whether segment index pipes its output into the next one.
func (s *serverSegments) piped(index int) bool {
	return index < len(s.separators) && strings.Contains(s.separators[index], "|") && !strings.Contains(s.separators[index], "||")
}

// build fills the per-segment tables, from the last segment back.
func (s *serverSegments) build() {
	n := len(s.texts)
	s.parsed, s.data = make([]*parsedSegment, n), make([]bool, n)
	l := lex.New(strings.Join(s.texts, " "))
	for i, text := range s.texts {
		s.parsed[i] = parseSegment(l, text)
		s.data[i] = s.parsed[i].every(func(c program) bool { return dataCommand(c.word, c.args) })
	}
	s.toRunner, s.writes, s.harmless = make([]bool, n), make([]bool, n), make([]bool, n)
	for i, text := range s.texts {
		s.writes[i] = strings.Contains(withoutNullRedirects(text), ">") ||
			s.parsed[i] != nil && slices.ContainsFunc(s.parsed[i].programs, func(c program) bool { return c.word == "tee" })
	}
	s.harmless[n-1] = true
	for i := n - 2; i >= 0; i-- {
		s.toRunner[i] = s.piped(i) && (!s.data[i+1] || s.toRunner[i+1])
		s.writes[i] = s.writes[i] || s.piped(i) && s.writes[i+1]
		next := s.parsed[i+1]
		s.harmless[i] = s.harmless[i+1] && (strings.TrimSpace(s.texts[i+1]) == "" || s.data[i+1] ||
			next.every(func(c program) bool { return returnsPromptly(c.word, c.args) }))
	}
}

// excused reports whether segment index, which names a server, is excused from the long-lived refusal.
func (s *serverSegments) excused(index int) bool {
	seg := s.parsed[index]
	switch {
	case seg == nil:
		return false
	case seg.every(func(c program) bool { return boundedServer(c.word, c.args, seg.tokens) }):
		return true
	case seg.every(func(c program) bool { return detachedComposeUp(c.word, c.args) }):
		// It returns at once, which helps only if nothing after it holds the call open (`up -d && docker compose logs -f`).
		return s.harmless[index]
	case !s.data[index] || s.toRunner[index]:
		return false
	}
	// Text written to a file can be run by what follows (`echo npm run dev > x.sh; sh x.sh`).
	return !s.writes[index] || s.harmless[index]
}

// startsServer reports whether an unquoted foreground command appears to start a long-lived server or watcher.
func startsServer(unquoted string) bool {
	// The whole-string check comes first: nearly every command names no server at all.
	if !namesServer(unquoted) {
		return false
	}
	s := splitSegments(unquoted)
	if len(s.texts) > maxExcusable {
		return true
	}
	// An excused mention must not carry a log follower through with it, whichever comes first.
	if slices.ContainsFunc(s.texts, func(text string) bool { return followsLogs(strings.Fields(text)) }) {
		return true
	}
	s.build()
	for i, text := range s.texts {
		if namesServer(text) && !s.excused(i) {
			return true
		}
	}
	return false
}
