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

// Shells lists POSIX shells that execute supplied scripts.
var Shells = strs.Set("sh", "bash", "dash", "ksh", "zsh")

// DataSinks lists executables that treat arguments as passive data rather than executed commands.
var DataSinks = strs.Set("grep", "egrep", "fgrep", "rg", "ag", "ack", "journalctl", "sqlite3", "psql")

// Base returns the final slash-separated component of path.
func Base(path string) string {
	return path[strings.LastIndex(path, "/")+1:]
}

// Span locates a word in a command string by byte offsets.
type Span struct {
	Start, End int
	Word       string
}

// Edit represents a replacement for text[Start:End].
type Edit struct {
	Start, End int
	Text       string
}

// Splice applies sorted, non-overlapping edits to text in a single pass.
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
	// Brace expansion in command position splits comma-separated literals into words (e.g., {rm,-rf,/} -> rm -rf /).
	braceAlternation = regexp.MustCompile(`\A\{([A-Za-z0-9_./:%@+=^-]+(?:,[A-Za-z0-9_./:%@+=^-]+)+)\}\z`)
)

// Assignment reports whether word is a complete NAME=value assignment without newlines.
func Assignment(word string) bool {
	return assignment.MatchString(word)
}

// Assigns reports whether word begins with a valid NAME= prefix.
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

// JoinContinuations removes unescaped backslash-newline continuations (odd backslash runs before \n or \r\n).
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

// skipSpace returns the offset of the first non-whitespace rune at or after pos.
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

// ReadWord reads one shell word starting at pos without executing expansions.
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

// literalOutput extracts static output from trivial echo or printf substitutions, charging one step per character.
func (l Lexer) literalOutput(script string) (string, bool) {
	if l.b != nil {
		l.spend(utf8.RuneCountInString(script))
	}
	tokens, _ := strs.Shell(script)
	if len(tokens) == 0 {
		return "", false
	}
	command, args := lowerName(tokens[0]), tokens[1:]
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

// replaceSubstitutions expands trivial echo and printf command substitutions within word.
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

// StripSyntax removes quotes and unescapes backslash escapes in word.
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

// Deobfuscate resolves quoting, escapes, brace alternations, and simple echo/printf/parameter expansions in word.
// Results are memoized per detection call so repeated lookups cost one step.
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

// Shell keywords and operators after which a new command begins.
var transitions = strs.Set("if", "then", "else", "elif", "do", "while", "until", "!", "coproc")

// Starts yields unique byte offsets where commands begin, including inside substitutions, subshells, and groups.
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
					// Treat { as a group opener only when standalone so ${IFS} and -{delete,print} stay intact.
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
		// Reuse whitespace skip results across consecutive blank lines.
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

// Mark inserts marker before every command start after the first, skipping starts within the sorted non-overlapping skip spans.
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

// redirection returns the offset past a redirection operator at pos, or -1 if none is present.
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

// Wrappers that execute a subsequent command.
var walkWrappers = strs.Set("sudo", "env", "exec", "nohup", "setsid", "time", "command", "builtin", "nice", "timeout", "stdbuf", "ionice",
	"chrt", "taskset", "chroot")

// Wrapper options that take the next word as a value.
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

// Wrapper options that query or look up a command instead of executing an operand.
var walkQueries = map[string]map[string]bool{
	"command": strs.Set("-v", "-V"),
	"chrt":    strs.Set("-p", "--pid"),
	"ionice":  strs.Set("-p", "--pid", "--pgid", "--uid"),
	"taskset": strs.Set("-p", "--pid"),
	"sudo":    strs.Set("-l", "--list", "-v", "--validate", "-K", "--remove-timestamp"),
}

// Number of positional arguments consumed by each wrapper before the target command.
var walkPositionals = map[string]int{"chroot": 1, "chrt": 1, "taskset": 1, "timeout": 1}

// sudoQuery reports whether a sudo option is a non-executing query flag (e.g., -nl is --list, while -ul passes user l).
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

// CommandWords yields spans of wrappers and executed commands in command position.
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
				name := lowerName(Base(plain))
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
					// env -S payloads are handled by EnvSplit rather than inline command-word walking.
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

// CommandAt returns the command starting at start up to the next unquoted separator, comment, ), or backtick.
// Redirection operators such as 2>&1 and >| remain part of the command.
func (l Lexer) CommandAt(text string, start int) string {
	end := len(text)
	// End offset of an unquoted, unescaped < or > seen in the previous step.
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

// Segments yields top-level command segments split on unquoted separators and comments.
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
