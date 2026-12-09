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

// The matchers stand in for rules a regular expression can't read in linear time. Those that search one text from many positions read it
// in runes: regexp2 decodes a string again for every search it starts, and a match found in runes knows only rune indices. A regexp2 search
// errs only past a MatchTimeout, which no pattern of this package sets, so an error reads as no match

// A text decoded to runes once, with the byte offset of each rune and of the end
type runeText struct {
	text string
	r    []rune
	// Byte offset in text of each rune, and len(text) past the last
	at []int
}

// The text in runes, a byte that is not UTF-8 one rune of its own, as regexp2 reads it
func runesOf(text string) *runeText {
	s := &runeText{text: text, r: make([]rune, 0, len(text)), at: make([]int, 0, len(text)+1)}
	for i, c := range text {
		s.r = append(s.r, c)
		s.at = append(s.at, i)
	}
	s.at = append(s.at, len(text))
	return s
}

// First match of the pattern that starts at or after rune from, in the runes before rune end, which the pattern reads as the end of the
// text, as Python's search with a pos and an endpos does; nil for none. A lookbehind still sees the runes before from
func (s *runeText) find(re *regexp2.Regexp, from, end int) *regexp2.Match {
	if from > end {
		return nil
	}
	m, _ := re.FindRunesMatchStartingAt(s.r[:end], from)
	return m
}

// Rune index of a byte offset that starts a rune or ends the text
func (s *runeText) index(offset int) int {
	return sort.SearchInts(s.at, offset)
}

// Rune index just past a capture
func matchEnd(c *regexp2.Capture) int {
	return c.RuneIndex + c.RuneLength
}

// Text of the named group of a match, and whether the group took part in the match
func captured(m *regexp2.Match, name string) (string, bool) {
	g := m.GroupByName(name)
	if g == nil || len(g.Captures) == 0 {
		return "", false
	}
	return g.String(), true
}

// Text with the first match of the pattern taken out, as re.sub with count=1 and an empty replacement does
func cutFirst(re *regexp2.Regexp, text string) string {
	m, _ := re.FindStringMatch(text)
	if m == nil {
		return text
	}
	start, length := m.ByteRange()
	return text[:start] + text[start+length:]
}

// Offset of the first rune at or after pos that is not whitespace as Python's str.isspace reads it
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

// Text with the inside of every quoted stretch blanked byte for byte: quote marks, unquoted text and the substitutions inside double quotes
// stay as they are, so an offset into it is the same offset into the text and a rule that matches anywhere can't match quoted prose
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

// Pieces of the pipe sink: a shell, path qualified, quoted or .exe, and a stdin reading interpreter with no script or with -, either one
// followed by output redirects only. The lookaheads keep shred, shellcheck, bash-helper and python3 -m json.tool out
var (
	pipeShellToken       = `['"]?` + pipePathPrefix + `(?:` + pipeShells + `)(?:\.exe)?(?=['"\s;&|<>)` + "`" + `]|$)`
	pipeOutputRedirect   = `\s*+(?:[0-9]*+>>?|&>>?)\s*+(?:&[0-9-]|[^\s;&|<>()` + "`" + `]++)`
	pipeInterpreterToken = pipePathPrefix + `(?:python[0-9.]*|node|perl|ruby|php)(?:\.exe)?(?:\s++-)?(?:` + pipeOutputRedirect +
		`)*+(?=\s*+(?:[;&|)` + "`" + `}]|$))`
)

var (
	// A pipe or process substitution into a shell or a stdin interpreter, through group openers and launcher words, matched at the operator
	pipeSink = regexp2.MustCompile(dialect(`\G(?:\|&?\s*|>\(\s*)(?:[({]\s*+)*+`+pipeWrappers+`(?:`+pipeShellToken+`|`+pipeInterpreterToken+`)`),
		regexp2.IgnoreCase)
	// The bare or slash qualified shell right after a pipe, read on the raw text, so a quoted payload any carrier runs stays flagged
	pipeBareSink = regexp2.MustCompile(dialect(`\G\|\s*(?:[/\w]*/)?(?:`+shells+`)(?:\s|$|-c)`), regexp2.IgnoreCase)
	// Lookups that name a shell without running it: command -v, sudo -l with l a flag of its own. In sudo -pl the l is the value of -p
	pipeLookupOnly = regexp2.MustCompile(dialect(`\G`+pipePathPrefix+`(?:command\s+-[a-zA-Z]*[vV]|sudo\s+(?:-(?-i:[^\W\dugUCDhpRrtT])*l|--list))\b`),
		regexp2.IgnoreCase)
	// A pipe, |& or >( with the blanks after it
	pipeOperator = regexp2.MustCompile(dialect(`\|&?\s*|>\(\s*`), regexp2.None)
	// The operators of the widened sink, where || is an or-list and no pipe
	pipeOnlyOperator = regexp2.MustCompile(dialect(`(?<!\|)\|(?!\|)&?\s*|>\(\s*`), regexp2.None)
)

// Whether the text pipes what curl or wget fetched into a shell or a stdin interpreter. The first fetch is found once and a sink is tried
// only at each operator after it, so the scan stays linear. The bare sink reads the raw text, as every carrier's quoted payload is code;
// the widened sink reads the text with quoted prose blanked, unless a shell carrier runs quoted text as code
func pipeRemoteToShell(text string) bool {
	l := shell.Lexer{}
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

// Whether the sink matches at one of the operators from rune pos on, a sink that is only a lookup passed over when lookup is set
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

// Whether a redirect operator of the text opens a /dev/tcp or /dev/udp target: a reverse shell. The operators are found with quoted prose
// blanked, so prose that quotes a redirect stays quiet, and each operand is read from the real text and dequoted, so a quoted target
// such as > "/dev/tcp/h/1" or > /"dev"/tcp/h/1 still counts
func devSocketRedirect(text string) bool {
	l := shell.Lexer{}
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

// End of the redirect operator bash opens a socket target for at offset i, -1 when none starts there: &> and &>>, <>, >>, >&, <&, >|, a
// lone < that is no heredoc and >. Leading descriptor digits are not read, as only the end of the operator matters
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

// Whether a dequoted word names bash's network socket files
func devSocket(word string) bool {
	if len(word) < len("/dev/tcp/") {
		return false
	}
	head := strings.ToLower(word[:len("/dev/tcp/")])
	return head == "/dev/tcp/" || head == "/dev/udp/"
}

// End of the shell redirection operator at pos, its descriptor digits included, -1 when none is there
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

// Merged byte ranges, starts ascending, where an upload flag of the command may belong to curl or wget. awk -F, cut -d and sort -t share
// the flag letters but take a delimiter and upload nothing. A range runs from a word that may run curl or wget (xargs curl, ssh host curl,
// $CURL) to the end of its simple command, and covers the inside of a quoted word holding a blank, which another program may parse again as
// a command (eval "curl -d ...", ssh host "curl ..."). The command is read once, so many delimiter flags cost one parse
func uploadOwners(command string) (starts, ends []int) {
	l := shell.Lexer{}
	var ranges [][2]int
	for ws := range l.CommandWords(command) {
		end := ws.Start + len(l.CommandAt(command, ws.Start))
		for pos := ws.Start; pos < end; {
			if at := shellRedirect(command, pastBlanks(command, pos)); at >= 0 {
				// ssh host >/dev/null curl ...: a redirection doesn't end the command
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

// Whether the upload flag at byte offset at lies in one of the ranges uploadOwners gives
func ownedUpload(starts, ends []int, at int) bool {
	i := sort.Search(len(starts), func(i int) bool { return starts[i] > at }) - 1
	return i >= 0 && at < ends[i]
}

// Names a fetcher's program word may have, for the glob check
var fetcherNames = []string{"curl", "wget", "curl.exe", "wget.exe"}

// Whether a command word may run curl or wget: curl or wget themselves (curl.exe, C:\tools\curl.exe), a glob that may match one of them
// (/usr/bin/cur[l], wge*), or a name holding an expansion the shell resolves at run time ($CURL, "$(which curl)", /usr/bin/$CURL,
// c${suffix}). An option (-d) or an assignment (x="$A") can't name the command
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

// Whether name matches the glob as Python's fnmatch.fnmatchcase reads it: * matches any run of characters and ? any one, slashes and line
// breaks included; [...] is a set, ! first negates it and ] right after the opener or the ! is a member; an unclosed [ is itself; nothing
// escapes. The glob is translated into a regular expression as fnmatch translates it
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

// The regular expression of the inside of one glob set, as fnmatch translates it: a hyphen between two members makes a range, a range whose
// ends are reversed is dropped, other hyphens are members. A set left empty never matches, and a negated empty set matches any character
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
			b.WriteString(`\x{` + strconv.FormatInt(int64(c), 16) + `}`)
		}
	}
	b.WriteByte(']')
	return b.String()
}

// The opening of a cmd script: cmd /c or cmd /k
var cmdScript = regexp2.MustCompile(dialect(`\Acmd(?:\.exe)?\s+/[ck]\b`), regexp2.IgnoreCase|regexp2.Singleline)

// Whether a launcher at command position runs the quoted text the pattern matches as code (ssh, cmd /c, iex, a shell carrier, pwsh): the
// match must sit in that launcher's own command, or in the stage piped into a PowerShell reading stdin (echo "..." | pwsh -). A launcher
// word elsewhere (echo ssh "...", pwsh -v && echo "...") leaves the quoted text prose
func quotedTextExecuted(l shell.Lexer, variant string, re *regexp2.Regexp) bool {
	previous := -1
	for ws := range l.CommandWords(variant) {
		stage := previous
		previous = ws.Start
		name := strings.TrimSuffix(strings.ToLower(shell.Base(l.Deobfuscate(ws.Word))), ".exe")
		if !psQuotedLaunchers[name] {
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
