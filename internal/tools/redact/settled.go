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

// A reply streamed to a chat is masked while it still arrives, and a pattern can only be trusted on text it has seen whole. So what goes
// out before the reply ends stops at a settled boundary. Past it the text could still be a secret or complete one: the token being typed,
// an Authorization, Bearer or password: label whose value has not come, an open quote after such a label, a private key block without
// its END line, a PuTTY Private-Lines body, or a piece of a key the next line may go on with. Holding that back keeps the frames prefix
// stable, so a part of a key is never shown and then masked, and no cut parts a label from its value. The boundary never moves back
// within a message: settled text has gone out, and a frame without it would not start with the frame before.
//
// The settled text is masked in place as it grows. Each tick masks again only the newly settled text and a bounded lookback before it,
// so a long reply costs masking work in step with its length. The lengths below count characters, as the scans read them; the functions
// take and give byte offsets.

const (
	// Characters back from the end, or from where an open value starts, that a label can start in
	settleTail = 512
	// Characters of the longest label, with its separators, that an open value can follow
	settleLabel = 256
	// Characters back from the end that an open key block can start in: an 8192 bit PEM key is about 6.5 KB
	settleBlock = 16384
	// Characters of settled text masked again before each newly settled piece, at most
	settleLookback = 1024
	// Opaque body a still arriving token is probed with, which a pass masks only when what came before makes it a key
	settleProbe = "Q7mZ2xW9rT4kL8vB3nH6pD1sF5gJ0cYa8Kd2LmP4"
	// The text a PEM header opens with, held from its first character at the end of the text
	pemBegin = "-----BEGIN"
)

// What a still arriving token is probed with: the opaque body alone, and after each separator that joins one into a credential, as in
// id.secret, bot:token and user@host
var settleContinuations = []string{settleProbe, "." + settleProbe, ":" + settleProbe, "-" + settleProbe, "_" + settleProbe,
	"@example.com/"}

// Literal starts of secrets the prefix patterns don't carry: a JWT, a base64 PEM key, an age key and a Discord mfa. token. Their passes
// mask them glued to a word too, so they hold wherever they stand in a token. mfa. holds from its first character, or its 84 character
// body could go out almost whole before the pass that knows the complete token sees it
var unanchoredLiterals = []string{"eyJ", "LS0tLS1CRUdJTi", "AGE-SECRET-KEY-1", "mfa."}

const (
	// Words of a label whose value is a secret
	holdKeyword = `(?:key|token|secret|passw(?:or)?d|pass(?:phrase)?|pwd|pw|credentials?|auth[` + pyWord + `]*|cookie|sig[` + pyWord +
		`]*|bearer)`
	// A value still open after its label: a quoted one up to its own quote, or a token
	holdValue = `(?:\\?"[^"\n]*|\\?'[^'\n]*|` + notBlank + `*)`
	// The value of a command line flag, whose quoted form may run over lines up to its closing quote, as the flag pass reads it
	holdFlagValue = `(?:\\?"(?:\\[\s\S]|[^"\\]){0,512}\\?|\\?'(?:'\\''|[^']){0,512}|` + notBlank + `*)`
)

// Labels whose value may still be arriving, each with the value as far as it has come: an Authorization or Proxy-Authorization header
// with its scheme and credential, a bearer token, a command line flag and its value, the -p of docker login, a NAME: or NAME= pair, a
// connection string password, which a later host= or user= masks, and a cookie list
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

// The labels as one alternation after prefix, each followed by end
func holdLabels(prefix, end string) string {
	alternatives := make([]string, len(openLabels))
	for i, label := range openLabels {
		alternatives[i] = label + end
	}
	return prefix + `(?:` + strings.Join(alternatives, "|") + `)`
}

var (
	// An open label whose value runs to the end of the text
	openTail = regexp2.MustCompile(pyCase(holdLabels("", `\z`)), regexp2.IgnoreCase)
	// The same, matched only where the search starts
	openTailAt = regexp2.MustCompile(pyCase(holdLabels(`\G`, `\z`)), regexp2.IgnoreCase)
	// The labels alone, wherever they end: where an open label can start
	openHead = regexp2.MustCompile(pyCase(holdLabels("", "")), regexp2.IgnoreCase)
	// A Cookie: list or a connection string password=, whose values run over blanks, so the last token of a line does not anchor them
	lineOpener = regexp2.MustCompile(pyCase(`(?<![`+pyWord+`])(?:(?:set-)?cookie:|(?:password|pwd)[ \t]*=)`), regexp2.IgnoreCase)
	// A BEGIN header still being written, or a whole one of a block the key pass masks, a PEM or PGP private key. A certificate or a
	// public key header holds nothing
	pemHold = regexp.MustCompile(`-----BEGIN(?:[A-Z0-9 ]*-{0,4}\z|[A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----)`)
	// An END line of a block
	pemEnd = regexp.MustCompile(`-----END[A-Z0-9 ]*-----`)
	// A PuTTY key's Private-Lines: header and its body lines up to the end of the text, the body still arriving: lines end in CRLF, LF or
	// an escaped \n or \r\n and may carry a line number gutter
	ppkOpen = regexp.MustCompile(`\APrivate-Lines:[ \t]*\p{Nd}*[ \t]*` +
		`(?:(?:\r?\n|\\r\\n|\\n)[ \t]*(?:\p{Nd}+[|:\t][ \t]*)?[A-Za-z0-9+/=]*[ \t]*)*\z`)
)

// Byte offset in text where the part that can no longer become part of a secret ends, judged by the scrub of text sent to a chat for no
// one profile: every secret shape, the values held for every profile and phone numbers masked
func SettledEnd(text string) int {
	return settledEnd(text, chatScrub)
}

// Text sent to a chat for no one profile, masked: what SettledEnd probes with
func chatScrub(text string) string {
	return Egress("", text, false, false)
}

// Text of a reply streamed to a chat with its settled part masked by scrub, and the byte offset in it where that part ends; all of the
// text is settled once done. scrubbed is the settled part this gave back the last time: while text still starts with it, only the newly
// settled text and a bounded lookback before it are masked again, to a fixed point of scrub. The end never moves back, and a newly
// settled piece that would change how the text already sent masks is held, with all after it, until the reply ends and is masked from
// the start of its line. scrub also judges whether a still arriving token can become a secret; nil judges and masks as SettledEnd does
func Settled(text, scrubbed string, done bool, scrub func(string) string) (string, int) {
	if scrub == nil {
		scrub = chatScrub
	}
	upto := 0
	if strings.HasPrefix(text, scrubbed) {
		upto = len(scrubbed)
	}
	// Once settled, text stays settled: a hold that fires on a later character (https://a may start am_) holds only what follows
	settled := len(text)
	if !done {
		settled = max(settledEnd(text, scrub), upto)
	}
	if upto == settled && scrubbed != "" {
		return text, settled
	}
	start := lookbackStart(text, upto)
	if done {
		// A value longer than the lookback may stand across upto: the masking reaches back to the start of its line
		start = min(start, strings.LastIndexByte(text[:upto], '\n')+1)
	}
	if settled <= start {
		return text, settled
	}
	masked := fixpoint(text[start:settled], scrub)
	if !done && !strings.HasPrefix(masked, text[start:upto]) {
		// The new text changes how the text already sent masks. That text can't be rewritten, and nothing may follow it, as the new text
		// masks right only beside the changed form: it waits until the reply ends and is masked whole
		return text, upto
	}
	return text[:start] + masked + text[settled:], start + len(masked)
}

// Byte offset in text where the part that can no longer become part of a secret ends, scrub judging the still arriving token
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
	// To a fixed point: the settled text must not end in an open label itself (Authorization: Bearer with its value held by another
	// rule), and no boundary may cut a key block. A label settled apart from its value is masked alone, the scheme word becoming ***, and
	// its value masks no more after that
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

// Whether the still arriving token after context is a secret or could grow into one: it holds the literal start of a secret or ends in
// the beginning of one, scrub masks it already, or scrub masks it once a continuation is added. The literal starts are judged on the raw
// token and on its shadow, the text the masking passes match on: they drop escape sequences and control characters first, so
// \x1b[32mAKIA, and its head \x1b[32mAK, starts a key there although m stands before it raw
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

// Whether the token ends in the 32 hex id of a Zhipu key still arriving, 8 to 32 lower case hex characters standing apart from any name
// they could be part of: no probe completes it until its .secret part does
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

// Whether a literal of the prefix patterns stands in the view where no letter or digit comes before it. The prefix patterns match only
// such a literal, so am_ inside stream_accepted never starts a key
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

// Whether the view ends in the beginning of a literal, that beginning standing at the start of the view or after a character that is
// no letter or digit. A bare number is no such beginning: it may start 1//0, but the refresh token mask keeps 1//0 and the characters
// after it in sight, so showing the digits first leaks nothing and the frames stay prefix stable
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

// Start of the first key block at byte lo or after whose END line does not end by byte end, or of a header still being written at the
// end of the text, else -1: a cut inside a block leaves both halves raw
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
	// The END line's own dashes are header characters, so its last dashes never read as a BEGIN being written
	for k := min(len(pemBegin), len(text)); k > 0; k-- {
		if strings.HasPrefix(pemBegin, text[len(text)-k:]) && (k == len(text) || !pemHeaderByte(text[len(text)-k-1])) {
			return len(text) - k
		}
	}
	return -1
}

// Whether the byte is one a PEM header line is written in: capital letters, digits and dashes
func pemHeaderByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

// Where the trailing token starting at byte tokenStart is probed from. A token longer than any secret, such as a rule of dots or a long
// path, is probed from a character that no key body holds, within settleTail characters of the end, so a key still arriving is seen
// whole; -1 when there is none, an opaque blob held whole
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

// Whether the head of a token longer than settleTail characters is a secret or could grow into one. Such a token is probed near its end,
// which no longer sees how it began, so an eyJ JWT or an sk- key with a long body would settle raw: its first settleTail characters, with
// the line before them, are judged as a token still arriving, which keeps the cost bounded
func longTokenHead(text string, tokenStart int, scrub func(string) string) bool {
	head := text[tokenStart:runesAhead(text, tokenStart, settleTail)]
	return tokenMayBeSecret(text[lineFrom(text, tokenStart):tokenStart], head, scrub)
}

// Start of the earliest open label and value that runs to byte end, else -1. Labels are looked for within settleTail characters of end,
// and within settleTail characters before each place an open value can start; a candidate there is found by the labels alone and taken
// only when it runs to end, so the cost of a tick does not grow with the length of the value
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

// Where the open region that ends at byte end can start: its trailing token, the last separator inside that token (?token= or --key=,
// a value's own trailing base64 padding not counted), the last double and the last single quote on its line, each kind on its own so a
// later apostrophe never hides the opening quote of a value, and the last Cookie: list or password= on its line. An open value has no
// fixed length, as an STS SessionToken runs to 1 or 2 KB, so its label is looked for just before one of these, never in a fixed window
// before the end that the value outgrows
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

// Start of the last Cookie: list or connection string password= between bytes lo and end, else -1: their values run over blanks, so
// the trailing token does not anchor them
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

// Start of the run of token characters at the end of the text that a control or zero width character ends, at byte lo or after, else
// -1: the masking passes join a token such characters split, so the next character may still make the run a key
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

// Where masking starts again before byte upto: the start of its line, at most settleLookback characters back, as patterns anchored at a
// line start, YAML keys and connection strings among them, need it; past that the start of the word there. A candidate that spans lines
// never reaches back this far, as settledEnd holds it until it is complete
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

// Text masked by scrub until it no longer changes, four passes at most. A pass masks its own output again (Bearer abcd...wxyz becomes
// Bearer ***), and settled text is masked again beside later text and once the reply ends, so only a fixed point goes out, which those
// passes leave as it is. Each pass only adds masks, so the passes end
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

// Start of the line holding byte at, at most settleTail characters back
func lineFrom(text string, at int) int {
	from := runesBack(text, at, settleTail)
	if newline := strings.LastIndexByte(text[from:at], '\n'); newline >= 0 {
		return from + newline + 1
	}
	return from
}

// First match of re in text[:hi] that starts at byte lo or after, as Python's search with pos and endpos finds it, else -1. The one
// character before lo stays in sight of a lookbehind, which is as far back as the patterns of the hold look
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

// Byte offset of the character k characters before byte i of the text, or 0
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

// Byte offset of the character k characters after byte i of the text, or len(text)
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

// Character of the text that ends at byte i, which is past the start
func charBefore(text string, i int) rune {
	r, _ := utf8.DecodeLastRuneInString(text[:i])
	return r
}

// Whether the byte is an ASCII letter or digit
func asciiAlnum(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

// Whether a character is a letter or a number, as Python's str.isalnum reads one
func pyAlnum(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}
