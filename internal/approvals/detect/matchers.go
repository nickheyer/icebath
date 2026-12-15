package detect

import (
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Custom linear-time matchers replacing regex rules that would exhibit super-linear backtracking.
// Patterns here do not set MatchTimeout, so regexp2 errors evaluate as non-matching.

// runeText caches rune slices and byte-offset mappings so repeated searches avoid re-decoding UTF-8.
type runeText struct {
	text string
	r    []rune
	// Byte offset of each rune in text, plus len(text) at index len(r).
	at []int
}

// runesOf decodes text into a runeText, treating invalid UTF-8 bytes as individual runes (matching regexp2).
func runesOf(text string) *runeText {
	s := &runeText{text: text, r: make([]rune, 0, len(text)), at: make([]int, 0, len(text)+1)}
	for i, c := range text {
		s.r = append(s.r, c)
		s.at = append(s.at, i)
	}
	s.at = append(s.at, len(text))
	return s
}

// find returns the first match of re starting at or after rune from before rune end (preserving lookbehind into earlier runes).
func (s *runeText) find(re *regexp2.Regexp, from, end int) *regexp2.Match {
	if from > end {
		return nil
	}
	m, _ := re.FindRunesMatchStartingAt(s.r[:end], from)
	return m
}

// index returns the rune index corresponding to byte offset in s.text.
func (s *runeText) index(offset int) int {
	return sort.SearchInts(s.at, offset)
}

// matchEnd returns the rune index immediately after capture c.
func matchEnd(c *regexp2.Capture) int {
	return c.RuneIndex + c.RuneLength
}

// captured returns the text of named capture group name and whether it participated in m.
func captured(m *regexp2.Match, name string) (string, bool) {
	g := m.GroupByName(name)
	if g == nil || len(g.Captures) == 0 {
		return "", false
	}
	return g.String(), true
}

// cutFirst removes the first match of re from text.
func cutFirst(re *regexp2.Regexp, text string) string {
	m, _ := re.FindStringMatch(text)
	if m == nil {
		return text
	}
	start, length := m.ByteRange()
	return text[:start] + text[start+length:]
}

// pastBlanks advances pos past any whitespace recognized by Python's str.isspace.
func pastBlanks(text string, pos int) int {
	for pos < len(text) {
		r, size := utf8.DecodeRuneInString(text[pos:])
		if !strs.Space(r) {
			break
		}
		pos += size
	}
	return pos
}

// blankProse replaces quoted text with spaces byte-for-byte while preserving quote marks and double-quoted substitutions.
func blankProse(l shell.Lexer, text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for st := range l.Scan(text, 0, -1, shell.Options{Quoted: true, NaiveBacktick: true}) {
		if st.Quote == 0 || st.Kind == shell.QuoteMark || st.Kind == shell.Subst {
			b.WriteString(text[st.I:st.J])
		} else {
			b.WriteString(strings.Repeat(" ", st.J-st.I))
		}
	}
	return b.String()
}

// Pipeline sink components: path-qualified/quoted shells and stdin-reading interpreters followed only by output redirects.
var (
	pipeShellToken       = `['"]?` + pipePathPrefix + `(?:` + shells + `)(?:\.exe)?(?=['"\s;&|<>)` + "`" + `]|$)`
	pipeOutputRedirect   = `\s*+(?:[0-9]*+>>?|&>>?)\s*+(?:&[0-9-]|[^\s;&|<>()` + "`" + `]++)`
	pipeInterpreterToken = pipePathPrefix + `(?:python[0-9.]*|node|perl|ruby|php)(?:\.exe)?(?:\s++-)?(?:` + pipeOutputRedirect +
		`)*+(?=\s*+(?:[;&|)` + "`" + `}]|$))`
)

var (
	// Matches a pipe or process substitution feeding a shell or stdin interpreter through groupings and launchers.
	pipeSink = regexp2.MustCompile(dialect(`\G(?:\|&?\s*|>\(\s*)(?:[({]\s*+)*+`+pipeWrappers+`(?:`+pipeShellToken+`|`+pipeInterpreterToken+`)`),
		regexp2.IgnoreCase)
	// Matches a bare or path-qualified shell immediately after a pipe on raw text (so carrier payloads remain detected).
	pipeBareSink = regexp2.MustCompile(dialect(`\G\|\s*(?:[/\w]*/)?(?:`+shells+`)(?:\s|$|-c)`), regexp2.IgnoreCase)
	// Matches non-executing lookup flags mentioning a shell (command -v, sudo -l/--list, excluding -p values like sudo -pl).
	// sudo flag letters come from the shell wrapper table, so -ul (user "l") is not treated as a listing flag.
	pipeLookupOnly = regexp2.MustCompile(dialect(`\G`+pipePathPrefix+`(?:command\s+-[a-zA-Z]*[vV]|sudo\s+(?:-(?-i:[`+
		regexp.QuoteMeta(shell.FlagLetters("sudo"))+`])*l|--list))\b`), regexp2.IgnoreCase)
	// Pipe, |&, or >( operator with trailing whitespace.
	pipeOperator = regexp2.MustCompile(dialect(`\|&?\s*|>\(\s*`), regexp2.None)
	// Pipe operator excluding || logical OR.
	pipeOnlyOperator = regexp2.MustCompile(dialect(`(?<!\|)\|(?!\|)&?\s*|>\(\s*`), regexp2.None)
)

// pipeRemoteToShell reports whether text pipes curl or wget output into a shell or stdin interpreter.
func pipeRemoteToShell(l shell.Lexer, text string) bool {
	rt := runesOf(text)
	fetch := rt.find(fetchWriter, 0, len(rt.r))
	if fetch == nil {
		return false
	}
	from := matchEnd(&fetch.Capture)
	if scanPipe(rt, from, pipeBareSink, pipeOperator, false) {
		return true
	}
	widened := rt
	if !hasCarrier(l, text) {
		widened = runesOf(blankProse(l, text))
	}
	return scanPipe(widened, widened.index(rt.at[from]), pipeSink, pipeOnlyOperator, true)
}

// scanPipe checks whether sink matches at any operator starting from rune offset pos, skipping lookup-only sinks when lookup is true.
func scanPipe(rt *runeText, pos int, sink, operator *regexp2.Regexp, lookup bool) bool {
	n := len(rt.r)
	for op := rt.find(operator, pos, n); op != nil; op = rt.find(operator, pos, n) {
		pos = matchEnd(&op.Capture)
		if rt.find(sink, op.RuneIndex, n) != nil && !(lookup && rt.find(pipeLookupOnly, pos, n) != nil) {
			return true
		}
	}
	return false
}

// devSocketRedirect reports whether text opens a /dev/tcp or /dev/udp socket via shell redirection.
// Operators are detected with quoted prose blanked, while targets are dequoted from the original text.
func devSocketRedirect(l shell.Lexer, text string) bool {
	masked := blankProse(l, text)
	for i := 0; i < len(masked); {
		end := socketRedirect(masked, i)
		if end < 0 {
			i++
			continue
		}
		if _, _, word := l.ReadWord(text, end); devSocket(l.Deobfuscate(word)) {
			return true
		}
		i = end
	}
	return false
}

// socketRedirect returns the offset past a redirection operator at i that can open a socket, or -1 (excluding << heredocs).
func socketRedirect(text string, i int) int {
	next := func(k int) byte {
		if k < len(text) {
			return text[k]
		}
		return 0
	}
	switch text[i] {
	case '&':
		if next(i+1) == '>' {
			if next(i+2) == '>' {
				return i + 3
			}
			return i + 2
		}
	case '<':
		switch next(i + 1) {
		case '>', '&':
			return i + 2
		case '<':
			return -1
		}
		if i > 0 && text[i-1] == '<' {
			return -1
		}
		return i + 1
	case '>':
		switch next(i + 1) {
		case '>', '&', '|':
			return i + 2
		}
		return i + 1
	}
	return -1
}

// devSocket reports whether a dequoted word begins with /dev/tcp/ or /dev/udp/.
func devSocket(word string) bool {
	if len(word) < len("/dev/tcp/") {
		return false
	}
	head := strings.ToLower(word[:len("/dev/tcp/")])
	return head == "/dev/tcp/" || head == "/dev/udp/"
}

// shellRedirect returns the offset past a redirection operator (including leading fd digits) at pos, or -1.
func shellRedirect(text string, pos int) int {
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

// uploadOwners returns merged, sorted byte ranges where upload flags can belong to curl or wget (excluding awk -F, cut -d, sort -t).
// Ranges also cover quoted segments with whitespace that wrappers like eval or ssh can re-parse as commands.
func uploadOwners(l shell.Lexer, command string) (starts, ends []int) {
	var ranges [][2]int
	for ws := range l.CommandWords(command) {
		end := ws.Start + len(l.CommandAt(command, ws.Start))
		for pos := ws.Start; pos < end; {
			if at := shellRedirect(command, pastBlanks(command, pos)); at >= 0 {
				// Redirections do not terminate the command (e.g., ssh host >/dev/null curl ...).
				_, pos, _ = l.ReadWord(command, at)
				continue
			}
			start, wordEnd, word := l.ReadWord(command, pos)
			if start == wordEnd {
				break
			}
			pos = wordEnd
			if mayRunFetcher(l, word) {
				ranges = append(ranges, [2]int{start, end})
				break
			}
			if strings.ContainsFunc(command[start:wordEnd], strs.Space) {
				_, size := utf8.DecodeRuneInString(command[start:])
				ranges = append(ranges, [2]int{start + size, wordEnd})
			}
		}
	}
	slices.SortFunc(ranges, func(a, b [2]int) int {
		if a[0] != b[0] {
			return a[0] - b[0]
		}
		return a[1] - b[1]
	})
	for _, r := range ranges {
		if n := len(ends); n > 0 && r[0] <= ends[n-1] {
			ends[n-1] = max(ends[n-1], r[1])
		} else {
			starts = append(starts, r[0])
			ends = append(ends, r[1])
		}
	}
	return starts, ends
}

// ownedUpload reports whether byte offset at falls inside any range returned by uploadOwners.
func ownedUpload(starts, ends []int, at int) bool {
	i := sort.Search(len(starts), func(i int) bool { return starts[i] > at }) - 1
	return i >= 0 && at < ends[i]
}

// Known fetcher executable names for glob matching.
var fetcherNames = []string{"curl", "wget", "curl.exe", "wget.exe"}

// mayRunFetcher reports whether word can invoke curl or wget (directly, via glob, or via runtime expansion).
func mayRunFetcher(l shell.Lexer, word string) bool {
	last := word
	if i := strings.LastIndexAny(word, `\/`); i >= 0 {
		last = word[i+1:]
	}
	names := []string{shell.Base(l.Deobfuscate(word)), last}
	for _, name := range names {
		if bare := strings.TrimSuffix(strings.ToLower(name), ".exe"); bare == "curl" || bare == "wget" {
			return true
		}
	}
	for _, name := range names {
		if !strings.ContainsAny(name, "*?[") {
			continue
		}
		for _, tool := range fetcherNames {
			if globMatch(tool, strings.ToLower(name)) {
				return true
			}
		}
	}
	unquoted := strings.TrimLeft(word, `'"`)
	if strings.HasPrefix(unquoted, "$") || strings.HasPrefix(unquoted, "`") {
		return true
	}
	return !strings.HasPrefix(unquoted, "-") && !shell.Assignment(word) && strings.ContainsAny(word, "$`")
}

// globMatch matches name against glob using Python fnmatchcase semantics (*, ?, and [...] sets without escapes).
func globMatch(name, glob string) bool {
	p := []rune(glob)
	var b strings.Builder
	b.WriteString(`\A(?s:`)
	star := false
	for i := 0; i < len(p); {
		c := p[i]
		i++
		switch c {
		case '*':
			if !star {
				b.WriteString(`.*`)
			}
			star = true
			continue
		case '?':
			b.WriteString(`.`)
		case '[':
			j := i
			if j < len(p) && p[j] == '!' {
				j++
			}
			if j < len(p) && p[j] == ']' {
				j++
			}
			for j < len(p) && p[j] != ']' {
				j++
			}
			if j >= len(p) {
				b.WriteString(`\[`)
				break
			}
			b.WriteString(globSet(p[i:j]))
			i = j + 1
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
		star = false
	}
	b.WriteString(`)\z`)
	re, err := regexp.Compile(b.String())
	return err == nil && re.MatchString(name)
}

// globSet translates the interior of a [...] fnmatch character set into a Go regexp pattern.
func globSet(set []rune) string {
	var chunks [][]rune
	if !slices.Contains(set, '-') {
		chunks = [][]rune{set}
	} else {
		from, k := 0, 1
		if set[0] == '!' {
			k = 2
		}
		for {
			found := -1
			for x := k; x < len(set); x++ {
				if set[x] == '-' {
					found = x
					break
				}
			}
			if found < 0 {
				break
			}
			chunks = append(chunks, set[from:found])
			from, k = found+1, found+3
		}
		if last := set[from:]; len(last) > 0 {
			chunks = append(chunks, last)
		} else {
			chunks[len(chunks)-1] = append(slices.Clone(chunks[len(chunks)-1]), '-')
		}
		for k := len(chunks) - 1; k > 0; k-- {
			before, after := chunks[k-1], chunks[k]
			if len(before) == 0 || len(after) == 0 || before[len(before)-1] <= after[0] {
				continue
			}
			chunks[k-1] = append(slices.Clone(before[:len(before)-1]), after[1:]...)
			chunks = slices.Delete(chunks, k, k+1)
		}
	}
	plain := make([]string, len(chunks))
	for i, chunk := range chunks {
		plain[i] = string(chunk)
	}
	switch joined := strings.Join(plain, "-"); joined {
	case "":
		return `[^\x00-\x{10FFFF}]`
	case "!":
		return `.`
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, chunk := range chunks {
		if i > 0 {
			b.WriteByte('-')
		}
		for k, c := range chunk {
			if i == 0 && k == 0 && c == '!' {
				b.WriteByte('^')
				continue
			}
			b.WriteString(`\x{`)
			b.WriteString(strconv.FormatInt(int64(c), 16))
			b.WriteByte('}')
		}
	}
	b.WriteByte(']')
	return b.String()
}

// Matches cmd /c or cmd /k invocations.
var cmdScript = regexp2.MustCompile(dialect(`\Acmd(?:\.exe)?\s+/[ck]\b`), regexp2.IgnoreCase|regexp2.Singleline)

// quotedLauncher reports whether command name at start of variant executes quoted text as code: PowerShell/Windows launchers, eval/source
// carriers, shells, or wrappers that pass a string to a shell under any option interpretation.
func quotedLauncher(l shell.Lexer, variant string, start int, name string) bool {
	if psQuotedLaunchers[name] || isShell(name) {
		return true
	}
	return slices.ContainsFunc(l.WrappedText(variant, start), func(w shell.Wrapped) bool { return w.Run.Shell })
}

// quotedTextExecuted reports whether re matches inside a command-position launcher segment that executes quoted text as code
// (e.g., ssh, cmd /c, iex, pwsh, or a pipeline feeding pwsh stdin).
func quotedTextExecuted(l shell.Lexer, variant string, re *regexp2.Regexp) bool {
	previous := -1
	for ws := range l.CommandWords(variant) {
		stage := previous
		previous = ws.Start
		name := strings.TrimSuffix(pythonLowerName(shell.Base(l.Deobfuscate(ws.Word))), ".exe")
		if !quotedLauncher(l, variant[:max(ws.Limit, ws.End)], ws.Start, name) {
			continue
		}
		segment := lowerKeepingFlags(l.CommandAt(variant, ws.Start))
		if name == "cmd" && !matches(cmdScript, segment) {
			continue
		}
		if matches(re, segment) {
			return true
		}
		if stage < 0 || name != "pwsh" && name != "powershell" {
			continue
		}
		before := strings.TrimRightFunc(variant[stage:ws.Start], strs.Space)
		if strings.HasSuffix(before, "|") && !strings.HasSuffix(before, "||") && matches(re, lowerKeepingFlags(before)) {
			return true
		}
	}
	return false
}
