package redact

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Streaming reply redaction maintains a monotonically advancing safe prefix boundary (Settled).
// Text past the boundary may still be incomplete or form a secret (in-progress tokens, unclosed labels/quotes,
// open PEM/PGP/PuTTY key blocks, or control-split fragments), so buffering it ensures streamed frames stay prefix-stable.
//
// Settled text is re-redacted incrementally over a bounded lookback window so streaming cost stays linear.
// Lengths below count runes; functions accept and return byte offsets.

const (
	// Max runes before text end or an open value start to search for an open label.
	settleTail = 512
	// Max runes for an open label plus its separators.
	settleLabel = 256
	// Max runes back from text end to search for an open key block (an 8192-bit PEM key is ~6.5 KB).
	settleBlock = 16384
	// Max runes of committed text re-scanned before newly settled text.
	settleLookback = 1024
	// Synthetic opaque probe appended to test whether a trailing fragment can grow into a secret.
	settleProbe = "Q7mZ2xW9rT4kL8vB3nH6pD1sF5gJ0cYa8Kd2LmP4"
	// PEM header prefix buffered from its first character at text end.
	pemBegin = "-----BEGIN"
)

// Probe suffixes tested against trailing fragments (bare and after credential separators '.', ':', '-', '_', '@').
var settleContinuations = []string{settleProbe, "." + settleProbe, ":" + settleProbe, "-" + settleProbe, "_" + settleProbe,
	"@example.com/"}

// Unanchored secret prefixes (JWT, base64 PEM, age key, Discord mfa.), buffered even mid-word.
// mfa. is buffered from its first character because its 84-char body would otherwise stream nearly intact before matching.
var unanchoredLiterals = []string{"eyJ", "LS0tLS1CRUdJTi", "AGE-SECRET-KEY-1", "mfa."}

const (
	// Label keywords indicating a secret value.
	holdKeyword = `(?:key|token|secret|passw(?:or)?d|pass(?:phrase)?|pwd|pw|credentials?|auth[` + pyWord + `]*|cookie|sig[` + pyWord +
		`]*|bearer)`
	// Open value following a label (unclosed quoted string or non-space token).
	holdValue = `(?:\\?"[^"\n]*|\\?'[^'\n]*|` + notBlank + `*)`
	// Open CLI flag value (quoted form may span lines up to closing quote).
	holdFlagValue = `(?:\\?"(?:\\[\s\S]|[^"\\]){0,512}\\?|\\?'(?:'\\''|[^']){0,512}|` + notBlank + `*)`
)

// Label/value patterns buffered until complete: Authorization headers, bearer tokens, CLI flags,
// docker login -p, NAME:/NAME= pairs, connection-string passwords, and Cookie lists.
var openLabels = []string{
	`(?<![` + pyWord + `])(?:proxy-)?authorization` + blank + `*(?::` + blank + `*(?:` + notBlank + `+[ \t]+)?` + notBlank + `*)?`,
	`(?<![` + pyWord + `])bearer` + blank + `*` + notBlank + `*`,
	`(?<![` + pyWord + `-])-{1,2}[` + pyWord + `-]*` + holdKeyword + `[` + pyWord + `-]*(?:` + blank + `*=` + blank + `*|` + blank + `+)` +
		holdFlagValue,
	`(?<![` + pyWord + `-])-p` + blank + `+` + holdFlagValue,
	`(?<![` + pyWord + `.-])\\?["']?[` + pyWord + `.-]*` + holdKeyword + `[` + pyWord + `.-]*\\?["']?` + blank + `*(?:[:=]` + blank + `*` +
		holdValue + `)?`,
	`(?<![` + pyWord + `])(?:password|pwd)[ \t]*=[^\n]*`,
	`(?<![` + pyWord + `])(?:set-)?cookie:[ \t]*(?:[^` + strs.SpaceClass + `;]+;[ \t]*)*` + notBlank + `*`,
}

// holdLabels joins openLabels into a single alternation with prefix and end suffix.
func holdLabels(prefix, end string) string {
	alternatives := make([]string, len(openLabels))
	for i, label := range openLabels {
		alternatives[i] = label + end
	}
	return prefix + `(?:` + strings.Join(alternatives, "|") + `)`
}

var (
	// Open label with a value running to text end.
	openTail = regexp2.MustCompile(pyCase(holdLabels("", `\z`)), regexp2.IgnoreCase)
	// Same open label pattern anchored at search start.
	openTailAt = regexp2.MustCompile(pyCase(holdLabels(`\G`, `\z`)), regexp2.IgnoreCase)
	// Open label prefixes without end anchor (to locate candidate starts).
	openHead = regexp2.MustCompile(pyCase(holdLabels("", "")), regexp2.IgnoreCase)
	// Multiline-value openers (Cookie: or password=) allowing spaces in values.
	lineOpener = regexp2.MustCompile(pyCase(`(?<![`+pyWord+`])(?:(?:set-)?cookie:|(?:password|pwd)[ \t]*=)`), regexp2.IgnoreCase)
	// Partial or full private-key BEGIN header (excludes certificates and public keys).
	pemHold = regexp.MustCompile(`-----BEGIN(?:[A-Z0-9 ]*-{0,4}\z|[A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----)`)
	// Key block END line.
	pemEnd = regexp.MustCompile(`-----END[A-Z0-9 ]*-----`)
	// Open PuTTY Private-Lines header and body lines running to text end.
	ppkOpen = regexp.MustCompile(`\APrivate-Lines:[ \t]*\p{Nd}*[ \t]*` +
		`(?:(?:\r?\n|\\r\\n|\\n)[ \t]*(?:\p{Nd}+[|:\t][ \t]*)?[A-Za-z0-9+/=]*[ \t]*)*\z`)
)

// SettledEnd returns the byte offset in text up to which content cannot form or complete a secret under chat redaction.
func SettledEnd(text string) int {
	return settledEnd(text, chatScrub)
}

// chatScrub redacts text as outbound chat output across all profiles.
func chatScrub(text string) string {
	return Egress("", text, false, false)
}

// Settled incrementally redacts a streaming reply up to the safe boundary (or full text when done).
// While text still begins with scrubbed, only the newly settled region plus a bounded lookback is re-redacted.
// If new text would alter the already-sent prefix, Settled stops at upto until done, then redacts from line start.
func Settled(text, scrubbed string, done bool, scrub func(string) string) (string, int) {
	if scrub == nil {
		scrub = chatScrub
	}
	upto := 0
	if strings.HasPrefix(text, scrubbed) {
		upto = len(scrubbed)
	}
	// Never move the boundary backward past already-committed text.
	settled := len(text)
	if !done {
		settled = max(settledEnd(text, scrub), upto)
	}
	if upto == settled && scrubbed != "" {
		return text, settled
	}
	start := lookbackStart(text, upto)
	if done {
		// Values longer than lookback may span upto; reach back to line start at completion.
		start = min(start, strings.LastIndexByte(text[:upto], '\n')+1)
	}
	if settled <= start {
		return text, settled
	}
	masked := fixpoint(text[start:settled], scrub)
	if !done && !strings.HasPrefix(masked, text[start:upto]) {
		// Wait until completion if new text would retroactively alter the committed prefix.
		return text, upto
	}
	return text[:start] + masked + text[settled:], start + len(masked)
}

// settledEnd computes the safe byte boundary in text using scrub to probe trailing fragments.
func settledEnd(text string, scrub func(string) string) int {
	n := len(text)
	if n == 0 {
		return 0
	}
	end := n
	tokenStart := strings.LastIndexAny(text, " \t\r\n") + 1
	if tokenStart < n {
		probe := probeStart(text, tokenStart)
		if probe < 0 || tokenMayBeSecret(text[lineFrom(text, probe):probe], text[probe:], scrub) ||
			probe > tokenStart && longTokenHead(text, tokenStart, scrub) {
			end = tokenStart
		}
	}
	tail := openTailStart(text, n)
	if tail >= 0 {
		end = min(end, tail)
	}
	blockLo := runesBack(text, n, settleBlock)
	if ppk := strings.LastIndex(text[blockLo:], "Private-Lines:"); ppk >= 0 && ppkOpen.MatchString(text[blockLo+ppk:]) {
		end = min(end, blockLo+ppk)
	}
	if run := controlRun(text, runesBack(text, n, settleTail)); run >= 0 && run < end {
		if scrub(text[run:]+settleProbe) != scrub(text[run:])+settleProbe {
			end = run
		}
	}
	// Iterate to a fixed point so the committed prefix neither ends inside an open label nor splits a key block.
	for {
		prev := end
		start := tail
		if end != n {
			start = openTailStart(text, end)
		}
		if start >= 0 && start < end {
			end = start
		}
		if begin := openKeyBlock(text, blockLo, end); begin >= 0 {
			end = min(end, begin)
		}
		if end == prev {
			return end
		}
	}
}

// tokenMayBeSecret reports whether a trailing token after context matches a secret prefix,
// is currently redacted by scrub, or becomes redacted when a continuation probe is appended.
// Checks both raw text and its escape-stripped shadow.
func tokenMayBeSecret(context, token string, scrub func(string) string) bool {
	if slices.ContainsFunc(unanchoredLiterals, func(lit string) bool { return strings.Contains(token, lit) }) || hexIDTail(token) {
		return true
	}
	prefixed := inForce().literals
	literals := slices.Concat(prefixed, unanchoredLiterals)
	views := []string{token}
	if strings.ContainsFunc(token, func(r rune) bool { return control(r) || r == 0x9b }) {
		if shadowed := shade(token).text; shadowed != token {
			views = append(views, shadowed)
		}
	}
	for _, view := range views {
		if anchoredLiteral(view, prefixed) || endsInLiteral(view, literals) {
			return true
		}
	}
	whole := context + token
	base := scrub(whole)
	if base != whole && !strings.HasSuffix(base, token) {
		return true
	}
	for _, c := range settleContinuations {
		if scrub(whole+c) != base+c {
			return true
		}
	}
	return false
}

// hexIDTail reports whether token ends with an 8-32 lowercase hex ID that could be the prefix of a Zhipu key.
func hexIDTail(token string) bool {
	run := len(token) - len(strings.TrimRight(token, "0123456789abcdef"))
	if run < 8 || run > 32 {
		return false
	}
	if run == len(token) {
		return true
	}
	c := token[len(token)-run-1]
	return !(asciiAlnum(c) || c == '_' || c == '.' || c == '-')
}

// anchoredLiteral reports whether view contains a prefix literal not preceded by an ASCII alphanumeric character.
func anchoredLiteral(view string, literals []string) bool {
	for _, lit := range literals {
		if lit == "" {
			continue
		}
		for from := 0; ; {
			i := strings.Index(view[from:], lit)
			if i < 0 {
				break
			}
			at := from + i
			if at == 0 || !asciiAlnum(view[at-1]) {
				return true
			}
			from = at + 1
		}
	}
	return false
}

// endsInLiteral reports whether view ends with a non-digit prefix of any secret literal at a non-alphanumeric boundary.
// Pure digits are excluded so refresh token masks like "1//0..." stay prefix-stable.
func endsInLiteral(view string, literals []string) bool {
	longest := 0
	for _, lit := range literals {
		longest = max(longest, utf8.RuneCountInString(lit))
	}
	for i := runesBack(view, len(view), longest); i < len(view); {
		suffix := view[i:]
		_, size := utf8.DecodeRuneInString(suffix)
		if !strs.Digits(suffix) && (i == 0 || !pyAlnum(charBefore(view, i))) &&
			slices.ContainsFunc(literals, func(lit string) bool { return lit != "" && strings.HasPrefix(lit, suffix) }) {
			return true
		}
		i += size
	}
	return false
}

// openKeyBlock returns the start offset of the first unclosed key block at or after lo,
// or of a trailing partial "-----BEGIN" header, or -1 if none.
func openKeyBlock(text string, lo, end int) int {
	for from := lo; from < len(text); {
		found := pemHold.FindStringIndex(text[from:])
		if found == nil {
			break
		}
		start, stop := from+found[0], from+found[1]
		if start >= end {
			break
		}
		if closing := pemEnd.FindStringIndex(text[stop:]); closing == nil || stop+closing[1] > end {
			return start
		}
		from = stop
	}
	// Skip END dashes so they are not misread as a new BEGIN prefix.
	for k := min(len(pemBegin), len(text)); k > 0; k-- {
		if strings.HasPrefix(pemBegin, text[len(text)-k:]) && (k == len(text) || !pemHeaderByte(text[len(text)-k-1])) {
			return len(text) - k
		}
	}
	return -1
}

// pemHeaderByte reports whether c is valid in a PEM armor header (uppercase ASCII, digit, or '-').
func pemHeaderByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

// probeStart finds a non-token boundary within settleTail runes of text end from which to probe long tokens,
// or returns -1 if an opaque tail exceeds settleTail.
func probeStart(text string, tokenStart int) int {
	from := runesBack(text, len(text), settleTail)
	if from <= tokenStart {
		return tokenStart
	}
	for i := from; i < len(text); i++ {
		if c := text[i]; !asciiAlnum(c) && c != '_' && c != '-' {
			return i
		}
	}
	return -1
}

// longTokenHead probes the leading settleTail runes of an overlong trailing token so prefixes like eyJ or sk- are still caught.
func longTokenHead(text string, tokenStart int, scrub func(string) string) bool {
	head := text[tokenStart:runesAhead(text, tokenStart, settleTail)]
	return tokenMayBeSecret(text[lineFrom(text, tokenStart):tokenStart], head, scrub)
}

// openTailStart returns the earliest byte offset of an open label/value running to byte end, or -1.
// Searches within settleTail runes of end and before each anchor in openAnchors so long values stay O(1) per tick.
func openTailStart(text string, end int) int {
	tailLo := runesBack(text, end, settleTail)
	best := searchIn(openTail, text, tailLo, end)
	for _, anchor := range openAnchors(text, end) {
		lo, hi := runesBack(text, anchor, settleTail), min(runesAhead(text, anchor, 1), tailLo)
		for lo < hi {
			head := searchIn(openHead, text, lo, min(end, runesAhead(text, hi, settleLabel)))
			if head < 0 || head >= hi {
				break
			}
			if searchIn(openTailAt, text, head, end) >= 0 {
				if best < 0 || head < best {
					best = head
				}
				break
			}
			lo = runesAhead(text, head, 1)
		}
	}
	return best
}

// openAnchors returns candidate offsets where an open value ending at byte end could start:
// trailing token start, last '=' or ':', last '"' and '\” on the line, and last multiline lineOpener.
func openAnchors(text string, end int) []int {
	lineStart := strings.LastIndexByte(text[:end], '\n') + 1
	tokenStart := strings.LastIndexAny(text[:end], " \t\r\n") + 1
	anchors := []int{tokenStart}
	add := func(at int) {
		if at >= 0 && !slices.Contains(anchors, at) {
			anchors = append(anchors, at)
		}
	}
	sep := -1
	if eq := strings.LastIndexByte(strings.TrimRight(text[tokenStart:end], "="), '='); eq >= 0 {
		sep = tokenStart + eq
	}
	if colon := strings.LastIndexByte(text[tokenStart:end], ':'); colon >= 0 {
		sep = max(sep, tokenStart+colon)
	}
	add(sep)
	for _, quote := range []byte{'"', '\''} {
		if at := strings.LastIndexByte(text[lineStart:end], quote); at >= 0 {
			add(lineStart + at)
		}
	}
	add(lastLineOpener(text, lineStart, end))
	return anchors
}

// lastLineOpener returns the start offset of the last Cookie: or password= opener in text[lo:end], or -1.
func lastLineOpener(text string, lo, end int) int {
	if !strings.ContainsAny(text[lo:end], ":=") {
		return -1
	}
	base := runesBack(text, lo, 1)
	last := -1
	m, _ := lineOpener.FindStringMatchStartingAt(text[base:end], lo-base)
	for ; m != nil; m, _ = lineOpener.FindNextMatch(m) {
		start, _ := m.ByteRange()
		last = base + start
	}
	return last
}

// controlRun returns the start offset (at or after lo) of a trailing token/control run ending in a control character, or -1.
func controlRun(text string, lo int) int {
	last, size := utf8.DecodeLastRuneInString(text)
	if size == 0 || !control(last) {
		return -1
	}
	start := len(text) - size
	for start > lo {
		r, width := utf8.DecodeLastRuneInString(text[:start])
		if !control(r) && !(r < utf8.RuneSelf && (asciiAlnum(byte(r)) || strings.ContainsRune("_./-", r))) {
			break
		}
		start -= width
	}
	return start
}

// lookbackStart returns the re-redaction start offset before upto (line start up to settleLookback runes, or word start).
func lookbackStart(text string, upto int) int {
	lo := runesBack(text, upto, settleLookback)
	if newline := strings.LastIndexByte(text[lo:upto], '\n'); newline >= 0 {
		return lo + newline + 1
	}
	if lo == 0 {
		return 0
	}
	return strings.LastIndexAny(text[:lo], " \t") + 1
}

// fixpoint applies scrub iteratively (up to 4 passes) until output stabilizes.
func fixpoint(text string, scrub func(string) string) string {
	for range 4 {
		again := scrub(text)
		if again == text {
			break
		}
		text = again
	}
	return text
}

// lineFrom returns the start of the line containing byte at, capped at settleTail runes back.
func lineFrom(text string, at int) int {
	from := runesBack(text, at, settleTail)
	if newline := strings.LastIndexByte(text[from:at], '\n'); newline >= 0 {
		return from + newline + 1
	}
	return from
}

// searchIn finds the first match offset of re in text[lo:hi] while keeping one rune before lo visible to lookbehinds, or -1.
func searchIn(re *regexp2.Regexp, text string, lo, hi int) int {
	if lo > hi {
		return -1
	}
	base := runesBack(text, lo, 1)
	m, _ := re.FindStringMatchStartingAt(text[base:hi], lo-base)
	if m == nil {
		return -1
	}
	start, _ := m.ByteRange()
	return base + start
}

// runesBack returns the byte offset k runes before byte i in text, or 0.
func runesBack(text string, i, k int) int {
	if i <= k {
		return 0
	}
	for ; k > 0 && i > 0; k-- {
		_, size := utf8.DecodeLastRuneInString(text[:i])
		i -= size
	}
	return i
}

// runesAhead returns the byte offset k runes after byte i in text, or len(text).
func runesAhead(text string, i, k int) int {
	if len(text)-i <= k {
		return len(text)
	}
	for ; k > 0 && i < len(text); k-- {
		_, size := utf8.DecodeRuneInString(text[i:])
		i += size
	}
	return i
}

// charBefore returns the rune ending at byte i in text.
func charBefore(text string, i int) rune {
	r, _ := utf8.DecodeLastRuneInString(text[:i])
	return r
}

// asciiAlnum reports whether c is an ASCII letter or digit.
func asciiAlnum(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

// pyAlnum reports whether r is a Unicode letter or number (matching Python str.isalnum).
func pyAlnum(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}
