package redact

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The generic sk- key. A body unit is one character, after a single dot or none, so a body ends on its last character that is no dot
// (sentence punctuation is never taken) and never spans .., which leaves the sk-pro...EFGH a display mask shows alone on a second pass.
// The URL guard excuses word slugs of this one pattern only
const genericSK = `sk-[A-Za-z0-9_-](?:\.?[A-Za-z0-9_-]){9,}`

// Token patterns of known vendors, each starting with a literal prefix, which the cheap test for any of them looks for
var prefixPatterns = []string{
	genericSK,
	// Context7: the generic sk- pattern can't see the sk- glued inside ctx7sk-
	`ctx7sk-[A-Za-z0-9_-]{10,}`,
	`ghp_[A-Za-z0-9]{10,}`, `github_pat_[A-Za-z0-9_]{10,}`, `gho_[A-Za-z0-9]{10,}`, `ghu_[A-Za-z0-9]{10,}`, `ghs_[A-Za-z0-9]{10,}`,
	`ghr_[A-Za-z0-9]{10,}`,
	// Slack app level and bot, app and user tokens. The app token's number is any decimal digit, as Python's \d reads one
	`xapp-\p{Nd}+-[A-Za-z0-9-]{10,}`, `xox[baprs]-[A-Za-z0-9-]{10,}`,
	// Google API keys, OAuth client secrets, OAuth access tokens of users, service accounts and STS, Gemini authorization keys and OAuth
	// refresh tokens
	`AIza[A-Za-z0-9_-]{30,}`, `GOCSPX-[A-Za-z0-9_-]{8,}`, `ya29\.(?:[a-z]\.)?[A-Za-z0-9_-]{20,}`, `AQ\.[A-Za-z0-9_-]{40,}`,
	`1//0[A-Za-z0-9_-]{20,}`,
	`pplx-[A-Za-z0-9]{10,}`, `fal_[A-Za-z0-9_-]{10,}`, `fc-[A-Za-z0-9]{10,}`, `bb_live_[A-Za-z0-9_-]{10,}`, `gAAAA[A-Za-z0-9_=-]{20,}`,
	`AKIA[A-Z0-9]{16}`, `sk_live_[A-Za-z0-9]{10,}`, `sk_test_[A-Za-z0-9]{10,}`, `rk_live_[A-Za-z0-9]{10,}`,
	// SendGrid: SG. with a key id of 22 and a secret of 43, 22 and 10 enough to mask. A bare key id masks too unless it reads as code: a
	// snake case or UPPER_SNAKE name, or a call such as SG.rebound_binding_fields(
	`SG\.(?:[A-Za-z0-9_-]{22,}\.[A-Za-z0-9_-]{10,}|(?![a-z0-9_]{22,}(?![A-Za-z0-9_-]))(?![A-Z0-9_]{22,}(?![A-Za-z0-9_-]))[A-Za-z0-9_-]{22,}(?!\())`,
	`hf_[A-Za-z0-9]{10,}`, `r8_[A-Za-z0-9]{10,}`, `npm_[A-Za-z0-9]{10,}`, `pypi-[A-Za-z0-9_-]{10,}`, `dop_v1_[A-Za-z0-9]{10,}`,
	`doo_v1_[A-Za-z0-9]{10,}`,
	// AgentMail: a body with no _ or -, which tells it from am_example_identifier_123
	`am_(?:org_)?[A-Za-z0-9]{20,}`,
	// ElevenLabs
	`sk_[A-Za-z0-9_]{10,}`,
	// Tavily: short segments, then a long last body
	`tvly-(?:[A-Za-z0-9]{1,8}-){0,3}[A-Za-z0-9]{10,}`,
	`exa_[A-Za-z0-9]{10,}`, `gsk_[A-Za-z0-9]{10,}`, `syt_[A-Za-z0-9]{10,}`, `retaindb_[A-Za-z0-9]{10,}`, `hsk-[A-Za-z0-9]{10,}`,
	`mem0_[A-Za-z0-9]{10,}`, `brv_[A-Za-z0-9]{10,}`, `xai-[A-Za-z0-9]{30,}`, `ntn_[A-Za-z0-9]{10,}`, `fw-[A-Za-z0-9]{30,}`,
	`fw_[A-Za-z0-9]{30,}`, `fpk_[A-Za-z0-9]{30,}`,
	// GitLab token families, runner tokens dotted when routable
	`glpat-[A-Za-z0-9_\-]{10,}`, `gloas-[A-Za-z0-9_\-]{10,}`, `gldt-[A-Za-z0-9_\-]{10,}`, `glrt-[A-Za-z0-9_.\-]{10,}`,
	`glrtr-[A-Za-z0-9_.\-]{10,}`, `glcbt-[A-Za-z0-9_\-]{10,}`, `glptt-[A-Za-z0-9_\-]{10,}`, `glft-[A-Za-z0-9_\-]{10,}`,
	`glimt-[A-Za-z0-9_\-]{10,}`, `glagent-[A-Za-z0-9_\-]{10,}`, `glsoat-[A-Za-z0-9_\-]{10,}`, `glffct-[A-Za-z0-9_\-]{10,}`,
	`glwt-[A-Za-z0-9_\-]{10,}`, `GR1348941[A-Za-z0-9_\-]{10,}`,
	// Grafana service account tokens with their hex checksum, and Grafana Cloud tokens, base64 of a JSON object
	`glsa_[A-Za-z0-9]{10,}(?:_[A-Fa-f0-9]{8})?`, `glc_eyJ[A-Za-z0-9+/]{29,}={0,3}`,
	// Langfuse public keys; its secret keys are sk-lf-, which the generic pattern takes
	`pk-lf-[A-Za-z0-9\-]{8,}`,
}

// Query and form parameters whose values are credentials: opaque tokens, OAuth codes and signatures no vendor prefix tells
var sensitiveParams = map[string]bool{
	"access_token": true, "refresh_token": true, "id_token": true, "token": true, "api_key": true, "apikey": true, "client_secret": true,
	"password": true, "auth": true, "jwt": true, "session": true, "secret": true, "key": true, "code": true, "signature": true,
	"x-amz-signature": true, "x-goog-signature": true, "sig": true, "usertoken": true,
}

// Options every prefix matcher is compiled with: the syntax of Go's regexp, which the patterns registrants add are written in, and only
// named groups capturing, so an added pattern's own groups never shift the matcher's
const prefixOptions = regexp2.RE2 | regexp2.ExplicitCapture

// Group of the prefix matchers that an added pattern's branch captures, which tells its matches from those of a carried pattern
const addedGroup = "icebathAdded"

// Bounds of a match of an added pattern that is masked: from shortestAdded to longestAdded bytes and holding no blank, so no pattern
// a registrant adds hides whole lines
const (
	shortestAdded = 8
	longestAdded  = 512
)

// Google OAuth prefixes, distinct enough to mask glued to an identifier even when base64url separators break every long run of the body
var oauthHeads = []string{"GOCSPX-", "ya29.", "1//0"}

// The prefix matcher in force: the carried patterns, then those registrants added
type prefixes struct {
	patterns []string
	// How many of the patterns registrants added, the last ones
	added int
	// The literal each pattern's matches start with, by pattern: the cheap test for a token and the label a nonreusable mask keeps
	literals []string
	// A token not glued to an identifier, and the same anchored at both ends
	plain, whole *regexp2.Regexp
	// A token glued to an identifier by - or _ too, as the masking pass reads one
	glued *regexp2.Regexp
	// Every pattern but the generic sk- one, glued, and each of them alone anchored where a scan stands, by its first character
	strict *regexp2.Regexp
	alone  map[rune][]*regexp2.Regexp
}

// The matcher Refresh of the host last put in force, nil until it first does
var inForceMatcher atomic.Pointer[prefixes]

// The matcher of the carried patterns alone, in force until the host first refreshes
var carriedMatcher = func() *prefixes {
	p, err := buildPrefixes(prefixPatterns, 0)
	if err != nil {
		panic("redact: the carried token patterns do not compile: " + err.Error())
	}
	return p
}()

// The prefix matcher in force, read at each call so a refresh reaches every pass at once
func inForce() *prefixes {
	if p := inForceMatcher.Load(); p != nil {
		return p
	}
	return carriedMatcher
}

// Puts the prefix matcher in force with the patterns registrants added after the carried ones, and gives why each added pattern it could
// not take is refused, a sentence, by its index in added, empty for one it took. A pattern equal to one already in force is taken once
func joinPrefixes(added []string) []string {
	refused := make([]string, len(added))
	patterns := slices.Clone(prefixPatterns)
	for i, expr := range added {
		if refused[i] = joinable(expr); refused[i] == "" && !slices.Contains(patterns, expr) {
			patterns = append(patterns, expr)
		}
	}
	p, err := buildPrefixes(patterns, len(patterns)-len(prefixPatterns))
	if err != nil {
		// Each pattern stays whole when joined, so only their sum failed: each added one is tried beside the carried ones and those kept
		// before it, and only one the sum can't take is refused, naming why, so one registrant's pattern never turns off another's
		patterns = slices.Clone(prefixPatterns)
		for i, expr := range added {
			if refused[i] != "" || slices.Contains(patterns, expr) {
				continue
			}
			with := append(slices.Clone(patterns), expr)
			if _, err := buildPrefixes(with, len(with)-len(prefixPatterns)); err != nil {
				refused[i] = "It does not compile beside the other patterns: " + err.Error() + "."
				continue
			}
			patterns = with
		}
		if p, err = buildPrefixes(patterns, len(patterns)-len(prefixPatterns)); err != nil {
			p = carriedMatcher
		}
	}
	inForceMatcher.Store(p)
	return refused
}

// Group a pattern is followed by when it is tried joined, which is there in the compiled sum only when the pattern ended where it was
// written to: an unclosed class, a comment or a free spacing comment would take it in
const joinedEnd = "icebathJoinedEnd"

// Why a pattern can't join the token matcher, a sentence, empty when it can. It must compile as the registrant wrote it, and stay whole
// when joined: end where it is written to, so a class, a comment or the free spacing an inline flag turns on never takes in what follows
// it in the sum, and capture no group, whose name or number another pattern of the sum could share, which would join their captures,
// back references and conditions. It must start every match with two literal characters or more, which the cheap test looks for, keep
// its alternatives inside a group after that start, and repeat no group that itself repeats without bound, which a backtracking matcher
// can take time far out of step with the text on
func joinable(expr string) string {
	alone, err := regexp2.Compile(expr, prefixOptions)
	if err != nil {
		return "It is not a regular expression the token matcher reads: " + err.Error() + "."
	}
	if names := alone.GetGroupNames(); len(names) > 1 {
		return fmt.Sprintf("It captures a group, %s, which another pattern's group or reference could share once they are joined.", names[1])
	}
	joined, err := regexp2.Compile(`(?:`+expr+`)`+trailingGuard(expr)+`(?<`+joinedEnd+`>)`, prefixOptions)
	if err != nil || !slices.Contains(joined.GetGroupNames(), joinedEnd) {
		return "It does not end where it is written to once joined: a class, a comment or free spacing in it takes in what follows it."
	}
	alternation, nested := patternShape(expr)
	switch {
	case alternation:
		return "Its alternatives are not all inside a group after its fixed start, so its matches need not start with it."
	case nested:
		return "It repeats a group that itself repeats without bound, which can take time far out of step with the text."
	case utf8.RuneCountInString(literal(expr)) < 2:
		return "Its matches don't all start with the same 2 characters or more, which icebath looks for first."
	}
	return ""
}

// The matcher of the patterns, the last added of them those registrants added
func buildPrefixes(patterns []string, added int) (*prefixes, error) {
	p := &prefixes{patterns: patterns, added: added, alone: map[rune][]*regexp2.Regexp{}}
	carried := len(patterns) - added
	var branches, strict []string
	for i, pattern := range patterns {
		p.literals = append(p.literals, literal(pattern))
		branch := `(?:` + pattern + `)`
		if i >= carried {
			branch = `(?<` + addedGroup + `>` + branch + `)`
		}
		branches = append(branches, branch+trailingGuard(pattern))
		if pattern != genericSK {
			strict = append(strict, pattern)
		}
	}
	var err error
	body := `(?<![A-Za-z0-9_-])(?:` + strings.Join(branches, "|") + `)`
	if p.plain, err = regexp2.Compile(body, prefixOptions); err != nil {
		return nil, err
	}
	if p.whole, err = regexp2.Compile(`\A`+body+`\z`, prefixOptions); err != nil {
		return nil, err
	}
	if p.glued, err = regexp2.Compile(gluedBody(patterns, carried), prefixOptions); err != nil {
		return nil, err
	}
	strictCarried := carried
	if slices.Contains(patterns[:carried], genericSK) {
		strictCarried--
	}
	if p.strict, err = regexp2.Compile(gluedBody(strict, strictCarried), prefixOptions); err != nil {
		return nil, err
	}
	for i, pattern := range strict {
		carriedOne := 0
		if i < strictCarried {
			carriedOne = 1
		}
		lone, err := regexp2.Compile(`\G`+gluedBody([]string{pattern}, carriedOne), prefixOptions)
		if err != nil {
			return nil, err
		}
		first, _ := utf8.DecodeRuneInString(pattern)
		p.alone[first] = append(p.alone[first], lone)
	}
	return p, nil
}

// Alternation of the patterns for the masking pass, which also takes a token glued to an identifier by - or _ (backup-sk-..., x-ghp_...)
// that the plain matcher refuses so scikit-learn stays whole; the glued identifier test then keeps such a match whose body is not opaque.
// The branches are grouped by their literal first character, as admitting - and _ before a token makes every separator a candidate: a
// group is tried only where its character stands. Groups never share a first character, so the order of matches is unchanged. The first
// carried of the patterns are carried, the rest added
func gluedBody(patterns []string, carried int) string {
	var firsts []string
	groups := map[string][]string{}
	var lone []string
	for i, pattern := range patterns {
		rest := pattern
		first := ""
		if splittable(pattern) {
			_, size := utf8.DecodeRuneInString(pattern)
			first, rest = pattern[:size], pattern[size:]
		}
		branch := `(?:` + rest + `)`
		if i >= carried {
			branch = `(?<` + addedGroup + `>` + branch + `)`
		}
		branch += trailingGuard(pattern)
		if first == "" {
			lone = append(lone, branch)
			continue
		}
		if _, ok := groups[first]; !ok {
			firsts = append(firsts, first)
		}
		groups[first] = append(groups[first], branch)
	}
	var alternatives []string
	for _, first := range firsts {
		alternatives = append(alternatives, regexp2.Escape(first)+`(?:`+strings.Join(groups[first], "|")+`)`)
	}
	return `(?<![A-Za-z0-9])(?:` + strings.Join(append(alternatives, lone...), "|") + `)`
}

// Whether a pattern opens on one literal character that the rest of it does not quantify, which its branch of the glued matcher can be
// grouped under. A pattern that opens on an escape or a group stands alone
func splittable(pattern string) bool {
	if pattern == "" || strings.ContainsRune(`[(\.?*+|{^$`, rune(pattern[0])) {
		return false
	}
	_, size := utf8.DecodeRuneInString(pattern)
	return size >= len(pattern) || !strings.ContainsRune(`?*+{`, rune(pattern[size]))
}

// Leading literal characters of a pattern, up to its first metacharacter, without the last of them when a quantifier follows it, so every
// match of the pattern holds what it gives
func literal(pattern string) string {
	i := strings.IndexAny(pattern, `[(\.?*+|{^$`)
	if i < 0 {
		return pattern
	}
	if strings.ContainsRune(`?*{`, rune(pattern[i])) && i > 0 {
		_, size := utf8.DecodeLastRuneInString(pattern[:i])
		return pattern[:i-size]
	}
	return pattern[:i]
}

// Text of the last character class of a pattern, escapes read, or "" for none. For a carried pattern, literal prefix then body class then
// quantifier, it is the body class
func lastClass(pattern string) string {
	last := ""
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '\\':
			i += 2
			continue
		case '[':
			j := i + 1
			if j < len(pattern) && pattern[j] == '^' {
				j++
			}
			// A ] that opens a class is a literal of it
			if j < len(pattern) && pattern[j] == ']' {
				j++
			}
			for j < len(pattern) && pattern[j] != ']' {
				if pattern[j] == '\\' {
					j += 2
				} else {
					j++
				}
			}
			last = pattern[i:min(j+1, len(pattern))]
			i = j + 1
			continue
		}
		i++
	}
	return last
}

// Lookahead that ends a pattern's branch: a following letter or digit always ends the match short of a token, and _ or - only when the
// body class of the pattern takes them, so ghp_<token>_ still masks. A pattern without a class, or whose last class doesn't compile, such
// as one inside a comment, gets the shared guard
func trailingGuard(pattern string) string {
	const shared = `(?![A-Za-z0-9_-])`
	class := lastClass(pattern)
	if class == "" {
		return shared
	}
	re, err := regexp2.Compile(`\A`+class+`\z`, regexp2.RE2)
	if err != nil {
		return shared
	}
	seps := ""
	for _, c := range []string{"_", "-"} {
		if ok, _ := re.MatchString(c); ok {
			seps += c
		}
	}
	return `(?![A-Za-z0-9` + seps + `])`
}

// Whether the pattern has an alternation outside every group, which escapes the literal prefix (in ab|.* the prefix binds the first
// branch only), and whether it repeats without bound a group that holds an unbounded repeat, (a+)+ or (a{2,})+, the shape of
// catastrophic backtracking. Structural only: overlapping branches such as (a|aa)+ are not seen
func patternShape(pattern string) (alternation, nested bool) {
	unbounded := []bool{false}
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '\\':
			i++
		case c == '[':
			i = classEnd(pattern, i)
		case c == '(':
			unbounded = append(unbounded, false)
		case c == ')':
			inner := false
			if len(unbounded) > 1 {
				inner = unbounded[len(unbounded)-1]
				unbounded = unbounded[:len(unbounded)-1]
			}
			if inner && unboundedAt(pattern, i+1) {
				nested = true
			}
			unbounded[len(unbounded)-1] = unbounded[len(unbounded)-1] || inner
		case c == '|' && len(unbounded) == 1:
			alternation = true
		case unboundedAt(pattern, i):
			unbounded[len(unbounded)-1] = true
			if c == '{' {
				i = strings.IndexByte(pattern[i:], '}') + i
			}
		}
	}
	return alternation, nested
}

// Index of the ] that closes the class opening at byte i, a ] that opens it being a literal, or len(pattern) when none closes it
func classEnd(pattern string, i int) int {
	if i+1 < len(pattern) && pattern[i+1] == ']' {
		i += 2
	} else {
		i++
	}
	for i < len(pattern) && pattern[i] != ']' {
		if pattern[i] == '\\' {
			i += 2
		} else {
			i++
		}
	}
	return i
}

// Whether an open ended quantifier, *, + or {m,}, starts at byte j
func unboundedAt(pattern string, j int) bool {
	if j >= len(pattern) {
		return false
	}
	switch pattern[j] {
	case '*', '+':
		return true
	case '{':
		k := strings.IndexByte(pattern[j:], '}')
		if k < 0 {
			return false
		}
		body := pattern[j+1 : j+k]
		digits := strings.TrimSuffix(body, ",")
		return digits != body && strs.Digits(digits)
	}
	return false
}

// Whether a literal of a pattern in force is in the text, the cheap test before the matchers run: every match holds its pattern's literal
func (p *prefixes) has(text string) bool {
	return slices.ContainsFunc(p.literals, func(lit string) bool { return strings.Contains(text, lit) })
}

// Literal of the first pattern in force whose literal the token starts with, the vendor label a nonreusable mask keeps, or "" for none
func (p *prefixes) label(token string) string {
	for _, lit := range p.literals {
		if lit != "" && strings.HasPrefix(token, lit) {
			return lit
		}
	}
	return ""
}

// Whether a match counts: one of a carried pattern always does, one of an added pattern when it is a length a secret has and holds no
// blank
func (p *prefixes) fits(m *regexp2.Match, s *runes) bool {
	if p.added == 0 {
		return true
	}
	if g := m.GroupByName(addedGroup); g == nil || len(g.Captures) == 0 {
		return true
	}
	start, end := s.span(&m.Capture)
	token := s.text[start:end]
	return len(token) >= shortestAdded && len(token) <= longestAdded && !strings.ContainsFunc(token, unicode.IsSpace)
}

// First match of a matcher of p at or after rune from that counts
func (p *prefixes) next(re *regexp2.Regexp, s *runes, from int) *regexp2.Match {
	for {
		m := s.find(re, from)
		if m == nil || p.fits(m, s) {
			return m
		}
		from = m.RuneIndex + 1
	}
}

// Whether the runes are one token of a pattern in force, as a fullmatch of the plain matcher
func (p *prefixes) token(r []rune) bool {
	s := runeText(r)
	m := s.find(p.whole, 0)
	return m != nil && p.fits(m, s)
}

// Whether a match of the glued matcher in s at rune start is glued to an identifier by - or _ and its token, the body, is not opaque, so
// backup-sk-learn stays whole while backup-sk-<key> masks. Google OAuth prefixes mask glued whatever their body
func gluedIdentifier(s []rune, start int, token string) bool {
	if start == 0 || s[start-1] != '-' && s[start-1] != '_' {
		return false
	}
	return !slices.ContainsFunc(oauthHeads, func(head string) bool { return strings.HasPrefix(token, head) }) && !opaqueRun(token)
}

// Whether a token holds a run of sixteen letters and digits or more that mixes them, or mixes cases: a real key body does, while
// sk-prod-deployment-01 and fc-feature-flags-v2 do not
func opaqueRun(token string) bool {
	for i := 0; i < len(token); {
		j := i
		classes := map[byte]bool{}
	run:
		for ; j < len(token); j++ {
			switch c := token[j]; {
			case c >= 'a' && c <= 'z':
				classes['a'] = true
			case c >= 'A' && c <= 'Z':
				classes['A'] = true
			case c >= '0' && c <= '9':
				classes['0'] = true
			default:
				break run
			}
		}
		if j-i >= 16 && len(classes) >= 2 {
			return true
		}
		i = j + 1
	}
	return false
}

// Vendor tokens of the text masked with the mask given, those split by noise first, then every contiguous one, a glued one whose body is
// opaque included. A text with no literal of a pattern in force is given back as it is
func prefixPass(text string, with func(string) string) string {
	p := inForce()
	if !p.has(text) {
		return text
	}
	return maskPrefixes(maskSplit(text, with, p), with, p)
}

// Byte spans of the tokens in the text that a pattern in force matches, carried or added, not glued to an identifier, left to right and
// never overlapping. A match of an added pattern counts whatever its length and characters, as a refusal masks nothing
func Prefixed(text string) [][2]int {
	p := inForce()
	if !p.has(text) {
		return nil
	}
	s := textRunes(text)
	var out [][2]int
	for m := s.find(p.plain, 0); m != nil; m = s.find(p.plain, m.RuneIndex+max(m.RuneLength, 1)) {
		start, end := s.span(&m.Capture)
		out = append(out, [2]int{start, end})
	}
	return out
}

// Byte offsets, ascending, where a strict token starts in the text, a pattern in force but the generic sk- one, glued to an identifier
// or not, and the furthest byte offset a strict token that starts there ends at: the first pattern to match at a start may be a shorter
// one, so every pattern of the same first character is tried there alone. A match of an added pattern counts whatever its length and
// characters, as a refusal masks nothing
func Strict(text string) (starts, ends []int) {
	p := inForce()
	if !p.has(text) {
		return nil, nil
	}
	s := textRunes(text)
	for m := s.find(p.strict, 0); m != nil; m = s.find(p.strict, m.RuneIndex+1) {
		end := m.RuneIndex + m.RuneLength
		for _, lone := range p.alone[s.r[m.RuneIndex]] {
			if other := s.find(lone, m.RuneIndex); other != nil && other.RuneIndex == m.RuneIndex {
				end = max(end, other.RuneIndex+other.RuneLength)
			}
		}
		starts = append(starts, s.at[m.RuneIndex])
		ends = append(ends, s.at[end])
	}
	return starts, ends
}

// The whole of a token is the generic sk- pattern
var genericToken = regexp.MustCompile(`^(?:` + genericSK + `)$`)

// Whether the whole of a token is a generic sk- key, the one pattern the URL guard excuses word slugs of
func Generic(token string) bool {
	return genericToken.MatchString(token)
}

// A query or form body of k=v pairs joined by & with the value of each credential parameter replaced by ***, every other pair as it is
func Query(query string) string {
	if query == "" {
		return query
	}
	pairs := strings.Split(query, "&")
	for i, pair := range pairs {
		if key, _, ok := strings.Cut(pair, "="); ok && sensitiveParams[strings.ToLower(key)] {
			pairs[i] = key + "=***"
		}
	}
	return strings.Join(pairs, "&")
}
