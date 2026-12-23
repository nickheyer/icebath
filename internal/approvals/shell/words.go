package shell

import (
	"cmp"
	"iter"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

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
	// Limit is the ending byte offset reachable by this command (closing substitution delimiter or end of text).
	Limit int
	// Remote reports that the command runs on another machine or in a container (such as via ssh or docker exec).
	Remote bool
	// Command is the start offset for the enclosing simple command before any wrappers, used to locate its redirections and stdin pipe.
	Command int
}

// SpanWords parses words for the command starting at s up to s.Limit (see Lexer.Words).
func (l Lexer) SpanWords(text string, s Span) ([]Word, bool) {
	return l.Words(text[:max(s.Limit, s.End)], s.Start)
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

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

var (
	paramReplacement = lazyRegexp(`\$\{[^}/` + strs.SpaceClass + `]+/[^}/]*/(?P<replacement>[^}]*)\}`)
	paramDefault     = lazyRegexp(`\$\{[^}:}` + strs.SpaceClass + `]+:-(?P<default>[^}]*)\}`)
	shellLiteral     = lazyRegexp(`\A[A-Za-z0-9_./:@%+=,-]+\z`)
	assignment       = lazyRegexp(`\A[A-Za-z_][A-Za-z0-9_]*=[^\n]*\z`)
	echoFlags        = lazyRegexp(`\A-[nEe]+\z`)
	// Brace expansion in command position splits comma-separated literals into words (e.g., {rm,-rf,/} -> rm -rf /).
	braceAlternation = lazyRegexp(`\A\{([A-Za-z0-9_./:%@+=^-]+(?:,[A-Za-z0-9_./:%@+=^-]+)+)\}\z`)
)

// Assignment reports whether word is a complete NAME=value assignment without newlines.
func Assignment(word string) bool {
	return assignment().MatchString(word)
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
		for len(args) > 0 && echoFlags().MatchString(args[0]) {
			args = args[1:]
		}
	case "printf":
	default:
		return "", false
	}
	if len(args) == 1 && shellLiteral().MatchString(args[0]) {
		return args[0], true
	}
	if command == "printf" && len(args) == 2 && args[0] == "%s" && shellLiteral().MatchString(args[1]) {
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
	if m := braceAlternation().FindStringSubmatch(word); m != nil {
		return strings.ReplaceAll(m[1], ",", " ")
	}
	for range 2 {
		before := word
		word = l.replaceSubstitutions(word)
		word = paramReplacement().ReplaceAllString(word, "${replacement}")
		word = l.StripSyntax(paramDefault().ReplaceAllString(word, "${default}"))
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
		for region := range l.regions(text) {
			if !yield(region[0]) {
				return
			}
		}
	}
}

// Regions yields each command start Starts yields with the end of the text its command can reach (see regions).
func (l Lexer) Regions(text string) iter.Seq[[2]int] {
	return l.regions(text)
}

// regions pairs each command start from Starts with its reachable end offset (the enclosing ')' or backtick, or end of text)
// so commands inside `...` never read past the closing backtick.
func (l Lexer) regions(text string) iter.Seq[[2]int] {
	return func(yield func([2]int) bool) {
		starts := [][2]int{{0, len(text)}}
		var walk func(start, end int)
		walk = func(start, end int) {
			l.Enter()
			defer l.Leave()
			skip, redirect := -1, -1
			for st := range l.Scan(text, start, end, Options{Unquoted: true, Quoted: true, StopUnclosed: true, Comments: true}) {
				// Redirection operators '&' and '|' (2>&1, &>file, >|file) do not start a new command.
				after := redirect
				redirect = -1
				if st.Kind == Char && st.Quote == 0 && (text[st.I] == '<' || text[st.I] == '>') {
					redirect = st.J
				}
				if st.Kind == Char && st.Quote == 0 && st.I != skip && redirectAmpersand(text, st.I, after) {
					continue
				}
				switch {
				case st.Kind == Subst:
					inner := st.I + 2
					if text[st.I] == '`' {
						inner = st.I + 1
					}
					innerEnd := end
					if st.J >= 0 {
						innerEnd = st.J - 1
					}
					starts = append(starts, [2]int{inner, innerEnd})
					walk(inner, innerEnd)
				case st.Kind == Char && st.Quote == 0 && st.I != skip:
					// Treat { as a group opener only when standalone so ${IFS} and -{delete,print} stay intact, and never in the word {} (find's
					// and xargs' placeholder), which no shell reads as a group.
					c := text[st.I]
					switch {
					case c == '(' || c == ';' || c == '\n' ||
						c == '{' && !strings.HasPrefix(text[st.J:], "}") &&
							(st.I == 0 || strs.Space(runeBefore(text, st.I)) || strings.ContainsRune("(;&|)", runeBefore(text, st.I))):
						starts = append(starts, [2]int{st.I + 1, end})
					case c == '&' || c == '|':
						next := st.I + 1
						if st.I+1 < end && text[st.I+1] == c {
							skip = st.I + 1
							next++
						}
						starts = append(starts, [2]int{next, end})
					}
				}
			}
		}
		walk(0, len(text))
		seen := map[int]bool{}
		// Reuse whitespace skip results across consecutive blank lines.
		runFrom, runTo := -1, -1
		for k := 0; k < len(starts); k++ {
			start, limit := starts[k][0], starts[k][1]
			if start < runFrom || start > runTo {
				runFrom, runTo = start, skipSpace(text, start)
			}
			start = runTo
			if start >= len(text) || start >= limit || seen[start] || CommentAt(text, start) {
				continue
			}
			seen[start] = true
			if !yield([2]int{start, limit}) {
				return
			}
			if _, end, word := l.ReadWord(text[:limit], start); transitions[word] {
				starts = append(starts, [2]int{end, limit})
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

// Maximum wrappers followed inside one simple command.
const maxWrapperDepth = 16

// CommandWords yields spans for wrapper and executed commands in command position: each command's first word plus wrapped command words
// behind wrappers (sudo, env, timeout, find -exec, xargs, etc.) across all option interpretations. Shell strings passed by wrappers
// (watch, ssh, su -c, env -S) are handled separately by carrier extraction.
func (l Lexer) CommandWords(text string) iter.Seq[Span] {
	return func(yield func(Span) bool) {
		for region := range l.regions(text) {
			pos, limit := region[0], region[1]
			words, _ := l.Words(text[:limit], pos)
			args := Arguments(words)
			k := 0
			for k < len(args) && Assignment(args[k].Raw) {
				k++
			}
			if !l.commandWords(args, k, pos, limit, false, map[int]bool{}, yield, 0) {
				return
			}
		}
	}
}

// commandWords yields args[k] as a command word and recursively unwraps any wrapper command words it launches. remote marks commands
// executed on another host or in a container. Nesting past maxWrapperDepth stops unwrapping and marks the scan incomplete.
func (l Lexer) commandWords(args []Word, k, command, limit int, remote bool, seen map[int]bool, yield func(Span) bool, depth int) bool {
	key := 2 * k
	if remote {
		key++
	}
	if k >= len(args) || seen[key] {
		return true
	}
	if depth > maxWrapperDepth {
		l.Unread("wrappers nested deeper than the analyzer allows")
		return true
	}
	seen[key] = true
	w := args[k]
	if !yield(Span{Start: w.Start, End: w.End, Word: w.Raw, Limit: limit, Remote: remote, Command: command}) {
		return false
	}
	name := l.Deobfuscate(w.Raw)
	if _, ok := WrapperName(name); !ok {
		return true
	}
	for _, run := range l.Runs(name, WordValues(args[k+1:])) {
		if !run.Shell && !l.commandWords(args, k+1+run.At, command, limit, remote || run.Remote, seen, yield, depth+1) {
			return false
		}
	}
	return true
}

// WordValues returns unquoted values for each word, matching shell quote removal.
func WordValues(words []Word) []string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = w.Value
	}
	return out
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

// redirectAmpersand reports whether unquoted '&' or '|' at i belongs to a redirection (2>&1, <&3, &>file, >|file) rather than separating
// commands. redirect is the end offset for an immediately preceding '<' or '>', or -1.
func redirectAmpersand(text string, i, redirect int) bool {
	switch text[i] {
	case '&':
		return redirect == i || strings.HasPrefix(text[i+1:], ">")
	case '|':
		return redirect == i && text[i-1] == '>'
	}
	return false
}

// Segments yields top-level command segments split on unquoted separators and comments. The & and | of a redirection (2>&1, &>file,
// >|file) separate nothing.
func (l Lexer) Segments(text string) iter.Seq[string] {
	return func(yield func(string) bool) {
		start, redirect := 0, -1
		for st := range l.Scan(text, 0, -1, Options{Comments: true}) {
			unquoted := st.Kind == Char && st.Quote == 0
			if unquoted && redirectAmpersand(text, st.I, redirect) {
				redirect = -1
				continue
			}
			redirect = -1
			if unquoted && (text[st.I] == '<' || text[st.I] == '>') {
				redirect = st.J
			}
			if st.Kind == Comment || unquoted && strings.IndexByte(";&|\n", text[st.I]) >= 0 {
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
