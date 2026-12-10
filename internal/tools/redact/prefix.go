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

// Generic sk- key pattern: requires non-dot characters after dots so sentence punctuation and ".." display masks stay intact.
// Word slugs of this pattern are exempted by the URL guard.
const genericSK = `sk-[A-Za-z0-9_-](?:\.?[A-Za-z0-9_-]){9,}`

// Built-in vendor token regexes, each beginning with a literal prefix used as a fast prefilter.
var prefixPatterns = []string{
	genericSK,
	// Context7: prefix ctx7sk- prevents generic sk- from matching inside it.
	`ctx7sk-[A-Za-z0-9_-]{10,}`,
	`ghp_[A-Za-z0-9]{10,}`, `github_pat_[A-Za-z0-9_]{10,}`, `gho_[A-Za-z0-9]{10,}`, `ghu_[A-Za-z0-9]{10,}`, `ghs_[A-Za-z0-9]{10,}`,
	`ghr_[A-Za-z0-9]{10,}`,
	// Slack app-level, bot, app, and user tokens; \p{Nd} matches any decimal digit like Python \d.
	`xapp-\p{Nd}+-[A-Za-z0-9-]{10,}`, `xox[baprs]-[A-Za-z0-9-]{10,}`,
	// Google API keys, OAuth client secrets, user/service-account/STS access tokens, Gemini keys, and OAuth refresh tokens.
	`AIza[A-Za-z0-9_-]{30,}`, `GOCSPX-[A-Za-z0-9_-]{8,}`, `ya29\.(?:[a-z]\.)?[A-Za-z0-9_-]{20,}`, `AQ\.[A-Za-z0-9_-]{40,}`,
	`1//0[A-Za-z0-9_-]{20,}`,
	`pplx-[A-Za-z0-9]{10,}`, `fal_[A-Za-z0-9_-]{10,}`, `fc-[A-Za-z0-9]{10,}`, `bb_live_[A-Za-z0-9_-]{10,}`, `gAAAA[A-Za-z0-9_=-]{20,}`,
	`AKIA[A-Z0-9]{16}`, `sk_live_[A-Za-z0-9]{10,}`, `sk_test_[A-Za-z0-9]{10,}`, `rk_live_[A-Za-z0-9]{10,}`,
	// SendGrid: SG.<22+ id>.<10+ secret> or bare SG.<22+ id>, excluding snake_case/UPPER_SNAKE identifiers and calls like SG.foo(.
	`SG\.(?:[A-Za-z0-9_-]{22,}\.[A-Za-z0-9_-]{10,}|(?![a-z0-9_]{22,}(?![A-Za-z0-9_-]))(?![A-Z0-9_]{22,}(?![A-Za-z0-9_-]))[A-Za-z0-9_-]{22,}(?!\())`,
	`hf_[A-Za-z0-9]{10,}`, `r8_[A-Za-z0-9]{10,}`, `npm_[A-Za-z0-9]{10,}`, `pypi-[A-Za-z0-9_-]{10,}`, `dop_v1_[A-Za-z0-9]{10,}`,
	`doo_v1_[A-Za-z0-9]{10,}`,
	// AgentMail: alphanumeric body without '_' or '-' to exclude identifiers like am_example_identifier_123.
	`am_(?:org_)?[A-Za-z0-9]{20,}`,
	// ElevenLabs
	`sk_[A-Za-z0-9_]{10,}`,
	// Tavily: up to 3 short segments followed by a long body.
	`tvly-(?:[A-Za-z0-9]{1,8}-){0,3}[A-Za-z0-9]{10,}`,
	`exa_[A-Za-z0-9]{10,}`, `gsk_[A-Za-z0-9]{10,}`, `syt_[A-Za-z0-9]{10,}`, `retaindb_[A-Za-z0-9]{10,}`, `hsk-[A-Za-z0-9]{10,}`,
	`mem0_[A-Za-z0-9]{10,}`, `brv_[A-Za-z0-9]{10,}`, `xai-[A-Za-z0-9]{30,}`, `ntn_[A-Za-z0-9]{10,}`, `fw-[A-Za-z0-9]{30,}`,
	`fw_[A-Za-z0-9]{30,}`, `fpk_[A-Za-z0-9]{30,}`,
	// GitLab token families (runner tokens allow dots when routable).
	`glpat-[A-Za-z0-9_\-]{10,}`, `gloas-[A-Za-z0-9_\-]{10,}`, `gldt-[A-Za-z0-9_\-]{10,}`, `glrt-[A-Za-z0-9_.\-]{10,}`,
	`glrtr-[A-Za-z0-9_.\-]{10,}`, `glcbt-[A-Za-z0-9_\-]{10,}`, `glptt-[A-Za-z0-9_\-]{10,}`, `glft-[A-Za-z0-9_\-]{10,}`,
	`glimt-[A-Za-z0-9_\-]{10,}`, `glagent-[A-Za-z0-9_\-]{10,}`, `glsoat-[A-Za-z0-9_\-]{10,}`, `glffct-[A-Za-z0-9_\-]{10,}`,
	`glwt-[A-Za-z0-9_\-]{10,}`, `GR1348941[A-Za-z0-9_\-]{10,}`,
	// Grafana service account tokens (optional hex checksum) and Grafana Cloud tokens (base64 JSON).
	`glsa_[A-Za-z0-9]{10,}(?:_[A-Fa-f0-9]{8})?`, `glc_eyJ[A-Za-z0-9+/]{29,}={0,3}`,
	// Langfuse public keys (secret keys use sk-lf-, handled by genericSK).
	`pk-lf-[A-Za-z0-9\-]{8,}`,
}

// Query and form parameter names for opaque credentials, OAuth codes, or signatures.
var sensitiveParams = map[string]bool{
	"access_token": true, "refresh_token": true, "id_token": true, "token": true, "api_key": true, "apikey": true, "client_secret": true,
	"password": true, "auth": true, "jwt": true, "session": true, "secret": true, "key": true, "code": true, "signature": true,
	"x-amz-signature": true, "x-goog-signature": true, "sig": true, "usertoken": true,
}

// Compile options for all prefix matchers: Go RE2 syntax with ExplicitCapture so added patterns cannot shift group indices.
const prefixOptions = regexp2.RE2 | regexp2.ExplicitCapture

// Capture group wrapping extension-added branches in prefix matchers to distinguish them from built-in patterns.
const addedGroup = "icebathAdded"

// Length bounds and whitespace check for masked matches of extension-added patterns to prevent hiding entire lines.
const (
	shortestAdded = 8
	longestAdded  = 512
)

// Google OAuth prefixes distinct enough to mask even when glued to identifiers.
var oauthHeads = []string{"GOCSPX-", "ya29.", "1//0"}

// Compiled prefix matcher combining built-in and extension-added token patterns.
type prefixes struct {
	patterns []string
	// Count of trailing patterns added by extensions.
	added int
	// Leading literal prefix per pattern for fast prefiltering and nonreusable redaction labels.
	literals []string
	// Non-glued token matchers (unanchored and full-string).
	plain, whole *regexp2.Regexp
	// Token matcher allowing '-' or '_' before the token (filtered by gluedIdentifier).
	glued *regexp2.Regexp
	// Glued matcher excluding genericSK, plus per-first-rune anchored matchers for Strict.
	strict *regexp2.Regexp
	alone  map[rune][]*regexp2.Regexp
}

// Active prefix matcher updated by Refresh; nil before first Refresh.
var inForceMatcher atomic.Pointer[prefixes]

// Built-in prefix matcher active before any Refresh call.
var carriedMatcher = func() *prefixes {
	p, err := buildPrefixes(prefixPatterns, 0)
	if err != nil {
		panic("redact: built-in token patterns failed to compile: " + err.Error())
	}
	return p
}()

// inForce returns the currently active prefix matcher.
func inForce() *prefixes {
	if p := inForceMatcher.Load(); p != nil {
		return p
	}
	return carriedMatcher
}

// joinPrefixes compiles built-in plus accepted added patterns into the active matcher
// and returns per-pattern rejection reasons (empty if accepted). Duplicates are included once.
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
		// Combined compilation failed; validate each added pattern incrementally so one bad pattern does not block others.
		patterns = slices.Clone(prefixPatterns)
		for i, expr := range added {
			if refused[i] != "" || slices.Contains(patterns, expr) {
				continue
			}
			with := append(slices.Clone(patterns), expr)
			if _, err := buildPrefixes(with, len(with)-len(prefixPatterns)); err != nil {
				refused[i] = "Failed to compile alongside existing patterns: " + err.Error() + "."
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

// Sentinel group appended after a pattern to verify it does not leave an unclosed class, comment, or free-spacing mode.
const joinedEnd = "icebathJoinedEnd"

// joinable validates that an extension pattern compiles cleanly, stays closed when joined,
// captures no groups, starts with >=2 literal characters, groups alternations, and avoids nested unbounded repetition.
func joinable(expr string) string {
	alone, err := regexp2.Compile(expr, prefixOptions)
	if err != nil {
		return "Invalid regular expression: " + err.Error() + "."
	}
	if names := alone.GetGroupNames(); len(names) > 1 {
		return fmt.Sprintf("Captures a group (%s), which could collide with another pattern's group or backreference.", names[1])
	}
	joined, err := regexp2.Compile(`(?:`+expr+`)`+trailingGuard(expr)+`(?<`+joinedEnd+`>)`, prefixOptions)
	if err != nil || !slices.Contains(joined.GetGroupNames(), joinedEnd) {
		return "Pattern leaves an unclosed character class, comment, or free-spacing mode when joined."
	}
	alternation, nested := patternShape(expr)
	switch {
	case alternation:
		return "Top-level alternations must be grouped after the fixed prefix so every match starts with it."
	case nested:
		return "Contains nested unbounded repetition, which can cause catastrophic backtracking."
	case utf8.RuneCountInString(literal(expr)) < 2:
		return "Matches must start with at least 2 fixed literal characters."
	}
	return ""
}

// buildPrefixes compiles all prefix matcher variants from built-in patterns followed by added extension patterns.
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

// gluedBody builds an alternation that also matches tokens prefixed by '-' or '_' (filtered later by gluedIdentifier).
// Branches sharing an unquantified first literal rune are factored by that character for performance without changing match order.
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

// splittable reports whether pattern starts with a single unquantified literal rune suitable for first-character factoring.
func splittable(pattern string) bool {
	if pattern == "" || strings.ContainsRune(`[(\.?*+|{^$`, rune(pattern[0])) {
		return false
	}
	_, size := utf8.DecodeRuneInString(pattern)
	return size >= len(pattern) || !strings.ContainsRune(`?*+{`, rune(pattern[size]))
}

// literal returns the guaranteed leading literal prefix of pattern before its first metacharacter or optional rune.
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

// lastClass returns the last bracketed character class in pattern, or "" if none is present.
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
			// Leading ']' inside a character class is literal.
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

// trailingGuard builds a negative lookahead forbidding alphanumeric suffixes and '_' or '-' when accepted by the pattern's body class.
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

// patternShape checks for top-level alternations and nested unbounded quantifiers like (a+)+.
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

// classEnd returns the index of the closing ']' for a character class starting at i, or len(pattern) if unclosed.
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

// unboundedAt reports whether an unbounded quantifier (*, +, or {m,}) starts at byte j.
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

// has reports whether text contains any active pattern's literal prefix.
func (p *prefixes) has(text string) bool {
	return slices.ContainsFunc(p.literals, func(lit string) bool { return strings.Contains(text, lit) })
}

// label returns the leading literal prefix of the first active pattern matching token, or "" if none matches.
func (p *prefixes) label(token string) string {
	for _, lit := range p.literals {
		if lit != "" && strings.HasPrefix(token, lit) {
			return lit
		}
	}
	return ""
}

// fits reports whether a match is valid for masking (built-in matches always pass; added matches require bounded non-space tokens).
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

// next returns the first valid match of re in s starting at or after rune from.
func (p *prefixes) next(re *regexp2.Regexp, s *runes, from int) *regexp2.Match {
	for {
		m := s.find(re, from)
		if m == nil || p.fits(m, s) {
			return m
		}
		from = m.RuneIndex + 1
	}
}

// token reports whether r matches an active non-glued pattern completely.
func (p *prefixes) token(r []rune) bool {
	s := runeText(r)
	m := s.find(p.whole, 0)
	return m != nil && p.fits(m, s)
}

// gluedIdentifier reports whether a glued match preceded by '-' or '_' should be skipped as a non-opaque identifier
// (e.g., backup-sk-learn). Google OAuth prefixes always mask even when glued.
func gluedIdentifier(s []rune, start int, token string) bool {
	if start == 0 || s[start-1] != '-' && s[start-1] != '_' {
		return false
	}
	return !slices.ContainsFunc(oauthHeads, func(head string) bool { return strings.HasPrefix(token, head) }) && !opaqueRun(token)
}

// opaqueRun reports whether token contains a >=16-char alphanumeric run mixing at least two character classes.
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

// prefixPass masks vendor tokens (both noise-split and contiguous/opaque-glued) using with.
func prefixPass(text string, with func(string) string) string {
	p := inForce()
	if !p.has(text) {
		return text
	}
	return maskPrefixes(maskSplit(text, with, p), with, p)
}

// Prefixed returns non-overlapping byte spans of non-glued tokens matching any active pattern, left to right.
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

// Strict returns ascending start/end byte offsets for all non-genericSK tokens (including glued),
// computing the longest match at each start across all patterns sharing that first rune.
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

// Whole-string matcher for genericSK.
var genericToken = regexp.MustCompile(`^(?:` + genericSK + `)$`)

// Generic reports whether the entire token matches genericSK (exempted for word slugs by the URL guard).
func Generic(token string) bool {
	return genericToken.MatchString(token)
}

// Query masks sensitive k=v pairs in an '&'-separated query or form body with "***".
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
