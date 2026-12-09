package shell

import (
	"cmp"
	"iter"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Executables that are POSIX shells, which run a script handed to them
var Shells = strs.Set("sh", "bash", "dash", "ksh", "zsh")

// Executables whose arguments are data, read but not run
var DataSinks = strs.Set("grep", "egrep", "fgrep", "rg", "ag", "ack", "journalctl", "sqlite3", "psql")

// Everything after the last slash
func Base(path string) string {
	return path[strings.LastIndex(path, "/")+1:]
}

// One word of a text and where it sits
type Span struct {
	Start, End int
	Word       string
}

// Text put in place of text[Start:End]
type Edit struct {
	Start, End int
	Text       string
}

// Text with sorted edits that don't overlap applied in one pass
func Splice(text string, edits []Edit) string {
	var b strings.Builder
	previous := 0
	for _, e := range edits {
		b.WriteString(text[previous:e.Start])
		b.WriteString(e.Text)
		previous = e.End
	}
	b.WriteString(text[previous:])
	return b.String()
}

var (
	paramReplacement = regexp.MustCompile(`\$\{[^}/` + strs.SpaceClass + `]+/[^}/]*/(?P<replacement>[^}]*)\}`)
	paramDefault     = regexp.MustCompile(`\$\{[^}:}` + strs.SpaceClass + `]+:-(?P<default>[^}]*)\}`)
	shellLiteral     = regexp.MustCompile(`\A[A-Za-z0-9_./:@%+=,-]+\z`)
	assignment       = regexp.MustCompile(`\A[A-Za-z_][A-Za-z0-9_]*=[^\n]*\z`)
	echoFlags        = regexp.MustCompile(`\A-[nEe]+\z`)
	// A brace word in command position runs its comma-separated alternatives as words of their own: `{rm,-rf,/}` runs as `rm -rf /`.
	// No quotes, $ or nesting inside
	braceAlternation = regexp.MustCompile(`\A\{([A-Za-z0-9_./:%@+=^-]+(?:,[A-Za-z0-9_./:%@+=^-]+)+)\}\z`)
)

// Whether the whole word is NAME=value, the value without a newline
func Assignment(word string) bool {
	return assignment.MatchString(word)
}

// Whether the word starts with NAME=
func Assigns(word string) bool {
	for i := 0; i < len(word); i++ {
		c := word[i]
		switch {
		case c == '=':
			return i > 0
		case c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return false
}

// Text with each backslash-newline the shell joins removed: a run of backslashes before \n or \r\n loses its last backslash and the line
// break when the run is odd, and stays whole when it is even, as the last backslash is then itself escaped
func JoinContinuations(text string) string {
	if !strings.Contains(text, "\\\n") && !strings.Contains(text, "\\\r\n") {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		if text[i] != '\\' {
			b.WriteByte(text[i])
			i++
			continue
		}
		j := i
		for j < len(text) && text[j] == '\\' {
			j++
		}
		brk := 0
		switch {
		case strings.HasPrefix(text[j:], "\n"):
			brk = 1
		case strings.HasPrefix(text[j:], "\r\n"):
			brk = 2
		}
		if (j-i)%2 == 1 && brk > 0 {
			b.WriteString(text[i : j-1])
			i = j + brk
			continue
		}
		b.WriteString(text[i:j])
		i = j
	}
	return b.String()
}

// Offset of the first character from pos that is no whitespace as Python's str.isspace reads it
func skipSpace(text string, pos int) int {
	for pos < len(text) {
		r, size := runeAt(text, pos)
		if !strs.Space(r) {
			break
		}
		pos += size
	}
	return pos
}

// One shell word from pos, read without running its expansions
func (l Lexer) ReadWord(text string, pos int) (start, end int, word string) {
	start = skipSpace(text, pos)
	end = start
	for st := range l.Scan(text, start, -1, Options{Unquoted: true, Brace: true}) {
		if st.Kind == Char && st.Quote == 0 {
			if r, _ := runeAt(text, st.I); strs.Space(r) || strings.ContainsRune(";&|<>()", r) {
				break
			}
		}
		end = st.J
	}
	return start, end, text[start:end]
}

// What a tiny echo or printf of one literal would print, without running it. Reading the script costs a step per character
func (l Lexer) literalOutput(script string) (string, bool) {
	if l.b != nil {
		l.spend(utf8.RuneCountInString(script))
	}
	tokens, _ := strs.Shell(script)
	if len(tokens) == 0 {
		return "", false
	}
	command, args := strings.ToLower(tokens[0]), tokens[1:]
	switch command {
	case "echo":
		for len(args) > 0 && echoFlags.MatchString(args[0]) {
			args = args[1:]
		}
	case "printf":
	default:
		return "", false
	}
	if len(args) == 1 && shellLiteral.MatchString(args[0]) {
		return args[0], true
	}
	if command == "printf" && len(args) == 2 && args[0] == "%s" && shellLiteral.MatchString(args[1]) {
		return args[1], true
	}
	return "", false
}

// Word with its literal echo and printf substitutions replaced by what they print
func (l Lexer) replaceSubstitutions(word string) string {
	if !strings.Contains(word, "$(") && !strings.Contains(word, "`") {
		return word
	}
	var b strings.Builder
	for i := 0; i < len(word); {
		opener, end := 0, -1
		switch {
		case strings.HasPrefix(word[i:], "$("):
			opener, end = 2, l.parenEnd(word, i)
		case word[i] == '`':
			opener, end = 1, l.backtickEnd(word, i)
		}
		replacement, ok := "", false
		if end >= 0 {
			replacement, ok = l.literalOutput(word[i+opener : end-1])
		}
		if !ok {
			_, size := runeAt(word, i)
			replacement, end = word[i:i+size], i+size
		}
		b.WriteString(replacement)
		i = end
	}
	return b.String()
}

// Word with its quotes dropped and its escapes taken as the characters they escape
func (l Lexer) StripSyntax(word string) string {
	var b strings.Builder
	for st := range l.Scan(word, 0, -1, Options{}) {
		switch st.Kind {
		case Escape:
			b.WriteString(word[st.I+1 : st.J])
		case QuoteMark:
		default:
			b.WriteString(word[st.I:st.J])
		}
	}
	return b.String()
}

// Word as the shell would hand it to the command, approximated without running anything: a brace word of alternatives becomes them
// joined by spaces, and otherwise its quoting, escaping, literal echo and printf substitutions and ${name/x/y} and ${name:-y} expansions
// collapse. Remembered for the detection call, so a repeat costs one step
func (l Lexer) Deobfuscate(word string) string {
	if l.b == nil {
		return l.deobfuscate(word)
	}
	plain, ok := l.b.plain[word]
	if !ok {
		plain = l.deobfuscate(word)
		l.b.plain[word] = plain
	}
	l.spend(1)
	return plain
}

func (l Lexer) deobfuscate(word string) string {
	if m := braceAlternation.FindStringSubmatch(word); m != nil {
		return strings.ReplaceAll(m[1], ",", " ")
	}
	for range 2 {
		before := word
		word = l.replaceSubstitutions(word)
		word = paramReplacement.ReplaceAllString(word, "${replacement}")
		word = l.StripSyntax(paramDefault.ReplaceAllString(word, "${default}"))
		if word == before {
			break
		}
	}
	return word
}

// Words after which another command starts
var transitions = strs.Set("if", "then", "else", "elif", "do", "while", "until", "!", "coproc")

// Offsets where a command starts, quote aware, inside substitutions, subshells and groups too, each once. The walk over substitutions
// runs on the first pull; the starts after it come one at a time, a transition word adding the start after it as it is read
func (l Lexer) Starts(text string) iter.Seq[int] {
	return func(yield func(int) bool) {
		starts := []int{0}
		var walk func(start, end int)
		walk = func(start, end int) {
			l.Enter()
			defer l.Leave()
			skip := -1
			for st := range l.Scan(text, start, end, Options{Unquoted: true, Quoted: true, StopUnclosed: true, Comments: true}) {
				switch {
				case st.Kind == Subst:
					inner := st.I + 2
					if text[st.I] == '`' {
						inner = st.I + 1
					}
					starts = append(starts, inner)
					innerEnd := end
					if st.J >= 0 {
						innerEnd = st.J - 1
					}
					walk(inner, innerEnd)
				case st.Kind == Char && st.Quote == 0 && st.I != skip:
					// A { opens a group only as a word of its own: ${IFS} is an expansion and -{delete,print} a brace word, and a start
					// marked inside either would split the word the rules need whole
					c := text[st.I]
					switch {
					case c == '(' || c == ';' || c == '\n' ||
						c == '{' && (st.I == 0 || strs.Space(runeBefore(text, st.I)) || strings.ContainsRune("(;&|)", runeBefore(text, st.I))):
						starts = append(starts, st.I+1)
					case c == '&' || c == '|':
						next := st.I + 1
						if st.I+1 < end && text[st.I+1] == c {
							skip = st.I + 1
							next++
						}
						starts = append(starts, next)
					}
				}
			}
		}
		walk(0, len(text))
		seen := map[int]bool{}
		// Each newline of a blank run is a start that skips to the same word: a start inside the run the last skip covered reuses it
		runFrom, runTo := -1, -1
		for k := 0; k < len(starts); k++ {
			start := starts[k]
			if start < runFrom || start > runTo {
				runFrom, runTo = start, skipSpace(text, start)
			}
			start = runTo
			if start >= len(text) || seen[start] || CommentAt(text, start) {
				continue
			}
			seen[start] = true
			if !yield(start) {
				return
			}
			if _, end, word := l.ReadWord(text, start); transitions[word] {
				starts = append(starts, end)
			}
		}
	}
}

// Text with marker put before every command start after the first, so rules anchored at a line start see group openers too. A start
// inside one of the skip spans, sorted [start, end) pairs that don't overlap, gets no marker
func (l Lexer) Mark(text, marker string, skip [][2]int) string {
	var edits []Edit
	for at := range l.Starts(text) {
		if at <= 0 {
			continue
		}
		if k := sort.Search(len(skip), func(k int) bool { return skip[k][0] > at }) - 1; k >= 0 && at < skip[k][1] {
			continue
		}
		edits = append(edits, Edit{at, at, marker})
	}
	if len(edits) == 0 {
		return text
	}
	slices.SortFunc(edits, func(a, b Edit) int { return cmp.Compare(a.Start, b.Start) })
	return Splice(text, edits)
}

// End of a redirection operator at pos, -1 when none is there
func redirection(text string, pos int) int {
	k := pos
	for k < len(text) && text[k] >= '0' && text[k] <= '9' {
		k++
	}
	rest := text[k:]
	for _, op := range []string{">>", "<<", "<>", ">&", "<&", ">|"} {
		if strings.HasPrefix(rest, op) {
			return k + 2
		}
	}
	if strings.HasPrefix(rest, "<") || strings.HasPrefix(rest, ">") {
		return k + 1
	}
	return -1
}

// Wrappers that run the command after them
var walkWrappers = strs.Set("sudo", "env", "exec", "nohup", "setsid", "time", "command", "builtin", "nice", "timeout", "stdbuf", "ionice",
	"chrt", "taskset", "chroot")

// Wrapper options whose value is the next word, case-sensitive: an option's value is data, never a command position
var walkValued = map[string]map[string]bool{
	"chroot":  strs.Set("--groups", "--userspec"),
	"sudo":    strs.Set("-c", "--close-from", "-g", "--group", "-h", "--host", "-p", "--prompt", "-u", "--user"),
	"env":     strs.Set("-a", "--argv0", "-C", "--chdir", "-S", "--split-string", "-u", "--unset"),
	"exec":    strs.Set("-a"),
	"nice":    strs.Set("-n", "--adjustment"),
	"time":    strs.Set("-f", "--format", "-o", "--output"),
	"timeout": strs.Set("-k", "--kill-after", "-s", "--signal"),
	"stdbuf":  strs.Set("-e", "--error", "-i", "--input", "-o", "--output"),
	"ionice":  strs.Set("-c", "--class", "-n", "--classdata"),
}

// Wrapper options that look a command up or query a process rather than run what follows. sudo's list, validate and remove-timestamp
// modes take no command (`sudo -k cmd` does run cmd)
var walkQueries = map[string]map[string]bool{
	"command": strs.Set("-v", "-V"),
	"chrt":    strs.Set("-p", "--pid"),
	"ionice":  strs.Set("-p", "--pid", "--pgid", "--uid"),
	"taskset": strs.Set("-p", "--pid"),
	"sudo":    strs.Set("-l", "--list", "-v", "--validate", "-K", "--remove-timestamp"),
}

// Positional arguments a wrapper takes before the command it runs
var walkPositionals = map[string]int{"chroot": 1, "chrt": 1, "taskset": 1, "timeout": 1}

// Whether a sudo option takes no command: a query mode itself, or a short bundle holding one as a flag of its own. In `sudo -nl` the l is
// --list, while in `sudo -ul` it is the user -u names and the command runs
func sudoQuery(option string) bool {
	queries := walkQueries["sudo"]
	if strings.HasPrefix(option, "--") {
		return queries[option]
	}
	flags, owner, _ := ShortBundle("sudo", option)
	if queries[owner] {
		return true
	}
	for _, flag := range flags {
		if queries["-"+string(flag)] {
			return true
		}
	}
	return false
}

// Words in command position, each one a wrapper or the command it runs
func (l Lexer) CommandWords(text string) iter.Seq[Span] {
	return func(yield func(Span) bool) {
		for pos := range l.Starts(text) {
			wrapper, operands, options, skipArg := "", 0, true, false
			for pos < len(text) {
				if at := redirection(text, skipSpace(text, pos)); at >= 0 {
					_, pos, _ = l.ReadWord(text, at)
					continue
				}
				start, end, word := l.ReadWord(text, pos)
				if start == end {
					break
				}
				pos = end
				plain := l.Deobfuscate(word)
				name := strings.ToLower(Base(plain))
				if skipArg {
					skipArg = false
					continue
				}
				if wrapper != "" && options && plain == "--" {
					options = false
					continue
				}
				if wrapper != "" && options && strings.HasPrefix(plain, "-") {
					option, _, _ := strings.Cut(plain, "=")
					// The split string and the words after it are one command, read by the env -S projection; they start none here
					if wrapper == "env" && (option == "--split-string" || strings.HasPrefix(plain, "-S")) {
						break
					}
					if walkQueries[wrapper][option] || wrapper == "command" && !strings.HasPrefix(option, "--") && strings.ContainsAny(option[1:], "vV") ||
						wrapper == "sudo" && sudoQuery(option) {
						break
					}
					skipArg = !strings.Contains(plain, "=") && walkValued[wrapper][option]
					continue
				}
				if operands > 0 {
					operands--
					continue
				}
				if Assignment(word) {
					continue
				}
				if !yield(Span{start, end, word}) {
					return
				}
				if !walkWrappers[name] {
					break
				}
				wrapper, options, operands = name, true, walkPositionals[name]
			}
		}
	}
}

// The command starting at start, up to what ends it, its quoted bytes kept. The & or | of a 2>&1, <&3, >| or &> redirection is part of
// the command; after a quoted or escaped < or >, which is a literal, they end it
func (l Lexer) CommandAt(text string, start int) string {
	end := len(text)
	// End of an unquoted, unescaped < or > that the step before read
	redirect := -1
	for st := range l.Scan(text, start, -1, Options{Unquoted: true, Quoted: true, Brace: true, Comments: true}) {
		if st.Kind == Char && st.Quote == 0 {
			c := text[st.I]
			if c == '&' && (redirect == st.I || strings.HasPrefix(text[st.J:], ">")) || c == '|' && redirect == st.I && text[st.I-1] == '>' {
				continue
			}
		}
		redirect = -1
		if st.Kind == Char && st.Quote == 0 && (text[st.I] == '<' || text[st.I] == '>') {
			redirect = st.J
		}
		if st.Kind == Comment || st.Kind == Char && st.Quote == 0 && strings.IndexByte(";&|\n)`", text[st.I]) >= 0 {
			end = st.I
			break
		}
	}
	return strings.TrimFunc(text[start:end], strs.Space)
}

// Top level commands of the text, in order, comments left out
func (l Lexer) Segments(text string) iter.Seq[string] {
	return func(yield func(string) bool) {
		start := 0
		for st := range l.Scan(text, 0, -1, Options{Comments: true}) {
			if st.Kind == Comment || st.Kind == Char && st.Quote == 0 && strings.IndexByte(";&|\n", text[st.I]) >= 0 {
				if start < st.I && !yield(text[start:st.I]) {
					return
				}
				start = st.J
			}
		}
		if start < len(text) {
			yield(text[start:])
		}
	}
}
