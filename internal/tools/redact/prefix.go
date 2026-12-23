package redact

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Generic sk- key pattern: requires non-dot characters after dots so sentence punctuation and ".." display masks stay intact.
// Word slugs of this pattern are exempted by the URL guard.
const genericSK = `sk-[A-Za-z0-9_-](?:\.?[A-Za-z0-9_-]){9,}`

// prefixPatterns are the token shapes the masker knows without any plugin, each beginning with a literal prefix used as a fast
// prefilter: formats many services share, and the keys of the code hosts, package registries, cloud accounts and other developer
// services that no plugin of icebath speaks to, which turn up in command output and files whatever a profile is set up for. What the
// keys of a service a plugin speaks to look like is declared by that plugin (Shape) and joins these when the masker is refreshed.
var prefixPatterns = []string{
	genericSK,
	// A key of the sk- family whose own prefix keeps the generic sk- shape from matching inside it.
	`ctx7sk-[A-Za-z0-9_-]{10,}`,
	// Code host tokens: personal, fine-grained, OAuth, user-to-server, server-to-server and refresh tokens.
	`ghp_[A-Za-z0-9]{10,}`, `github_pat_[A-Za-z0-9_]{10,}`, `gho_[A-Za-z0-9]{10,}`, `ghu_[A-Za-z0-9]{10,}`, `ghs_[A-Za-z0-9]{10,}`,
	`ghr_[A-Za-z0-9]{10,}`,
	// Fernet token.
	`gAAAA[A-Za-z0-9_=-]{20,}`,
	// Cloud access key ID, and payment keys: live, test and restricted.
	`AKIA[A-Z0-9]{16}`, `sk_live_[A-Za-z0-9]{10,}`, `sk_test_[A-Za-z0-9]{10,}`, `rk_live_[A-Za-z0-9]{10,}`,
	// Mail delivery key: SG.<22+ id>.<10+ secret> or bare SG.<22+ id>, excluding snake_case/UPPER_SNAKE identifiers and calls like
	// SG.foo(.
	`SG\.(?:[A-Za-z0-9_-]{22,}\.[A-Za-z0-9_-]{10,}|(?![a-z0-9_]{22,}(?![A-Za-z0-9_-]))(?![A-Z0-9_]{22,}(?![A-Za-z0-9_-]))[A-Za-z0-9_-]{22,}(?!\())`,
	// Model hosting, package registry and cloud host tokens.
	`r8_[A-Za-z0-9]{10,}`, `npm_[A-Za-z0-9]{10,}`, `pypi-[A-Za-z0-9_-]{10,}`, `dop_v1_[A-Za-z0-9]{10,}`, `doo_v1_[A-Za-z0-9]{10,}`,
	// Mailbox service key: alphanumeric body without '_' or '-' to exclude identifiers like am_example_identifier_123.
	`am_(?:org_)?[A-Za-z0-9]{20,}`,
	// Memory service and workspace integration keys.
	`hsk-[A-Za-z0-9]{10,}`, `mem0_[A-Za-z0-9]{10,}`, `ntn_[A-Za-z0-9]{10,}`,
	// Code host token families of a second host (runner tokens allow dots when routable).
	`glpat-[A-Za-z0-9_\-]{10,}`, `gloas-[A-Za-z0-9_\-]{10,}`, `gldt-[A-Za-z0-9_\-]{10,}`, `glrt-[A-Za-z0-9_.\-]{10,}`,
	`glrtr-[A-Za-z0-9_.\-]{10,}`, `glcbt-[A-Za-z0-9_\-]{10,}`, `glptt-[A-Za-z0-9_\-]{10,}`, `glft-[A-Za-z0-9_\-]{10,}`,
	`glimt-[A-Za-z0-9_\-]{10,}`, `glagent-[A-Za-z0-9_\-]{10,}`, `glsoat-[A-Za-z0-9_\-]{10,}`, `glffct-[A-Za-z0-9_\-]{10,}`,
	`glwt-[A-Za-z0-9_\-]{10,}`, `GR1348941[A-Za-z0-9_\-]{10,}`,
	// Dashboard service account tokens (optional hex checksum) and its cloud tokens (base64 JSON).
	`glsa_[A-Za-z0-9]{10,}(?:_[A-Fa-f0-9]{8})?`, `glc_eyJ[A-Za-z0-9+/]{29,}={0,3}`,
}

// Shape is what one kind of key or token of a service looks like, as the plugin that speaks to that service declares it. A shape
// sets one of Expr, Address and Mask. Declared shapes are masked by the same rules as the built-in ones.
type Shape struct {
	// Expr is a regular expression in Go syntax for one whole token, starting with at least two fixed characters.
	Expr string
	// Glued masks a token Expr describes even where it directly follows - or _ in a longer name, for a prefix no ordinary name
	// contains.
	Glued bool
	// Address is a regular expression for a URL that is itself a credential, such as an incoming webhook address. Its first group is
	// the part that stays readable and its second the secret that ends it. Letter case is ignored.
	Address string
	// Mask is for a key no fixed prefix marks, such as an account number, a colon and a secret. It returns text with every such key
	// replaced by with(key), or by a mask of its own that keeps the parts that are no secret, and returns text that holds none as it
	// is.
	Mask func(text string, with func(string) string) string
	// Title names what Mask finds in the pattern list.
	Title string
	// Loose is set for a Mask whose keys an ordinary labelled value can look like, so they are looked for only once headers,
	// assignments and other labelled values are masked.
	Loose bool
	// Begins reports, for a Mask, whether the end of a text that is still arriving may be the start of such a key, so a streamed
	// reply holds it back until the key is whole. A stream also tries likely continuations on Mask itself, so most shapes need none.
	Begins func(tail string) bool
	// Opens lists, for a Mask, the fixed runs that start such a key even in the middle of a word, which a streamed reply holds back
	// from their first character.
	Opens []string
}

// Query and form parameter names for opaque credentials, OAuth codes, or signatures.
var sensitiveParams = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"access_token": true, "refresh_token": true, "id_token": true, "token": true, "api_key": true, "apikey": true, "client_secret": true,
		"password": true, "auth": true, "jwt": true, "session": true, "secret": true, "key": true, "code": true, "signature": true,
		"x-amz-signature": true, "x-goog-signature": true, "sig": true, "usertoken": true,
	}
})

// Compile options for all prefix matchers: Go RE2 syntax with ExplicitCapture so added patterns cannot shift group indices.
const prefixOptions = regexp2.RE2 | regexp2.ExplicitCapture

// Capture group wrapping extension-added branches in prefix matchers to distinguish them from built-in patterns.
const addedGroup = "icebathAdded"

// Length bounds and whitespace check for masked matches of extension-added patterns to prevent hiding entire lines.
const (
	shortestAdded = 8
	longestAdded  = 512
)

// Compiled prefix matcher combining built-in, plugin-declared and extension-added token patterns, in that order.
type prefixes struct {
	patterns []string
	// Count of trailing patterns added by extensions.
	added int
	// Leading literal prefix per pattern for fast prefiltering and nonreusable redaction labels.
	literals []string
	// Leading literal prefixes of the declared shapes that mask even when glued to a longer name.
	heads []string
	// tokens and values are the declared maskers for keys no fixed prefix marks: tokens run with the prefixed tokens, values once
	// labelled values are masked.
	tokens, values []Shape
	// addresses matches the declared URL forms that are themselves credentials, nil when none is declared. Of the two groups of each
	// alternative the first stays readable and the second is the secret.
	addresses *regexp2.Regexp
	// opens are the fixed runs that start a declared key even mid-word, and begins the declared hints for the start of one, which a
	// streamed reply holds back.
	opens  []string
	begins []func(tail string) bool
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

// Built-in prefix matcher active before any Refresh call, compiled on first use.
var carriedMatcher = sync.OnceValue(func() *prefixes {
	p, err := buildPrefixes(prefixPatterns, 0, nil)
	if err != nil {
		panic("redact: built-in token patterns failed to compile: " + err.Error())
	}
	return p
})

// inForce returns the currently active prefix matcher, completing first the first refresh of a host that refreshes lazily (Lazily).
func inForce() *prefixes {
	if r := waiting.Load(); r != nil {
		r.ready()
	}
	if p := inForceMatcher.Load(); p != nil {
		return p
	}
	return carriedMatcher()
}

// joinPrefixes compiles the built-in patterns, the shapes plugins declare and the accepted added patterns into the active matcher,
// and returns why each declared shape and each added pattern was refused (empty if accepted). Duplicates are included once.
func joinPrefixes(declared []Shape, added []string) (undeclared, refused []string) {
	undeclared, refused = make([]string, len(declared)), make([]string, len(added))
	// base holds the built-in patterns followed by the declared shapes taken so far, and heads the prefixes that mask when glued.
	base := slices.Clone(prefixPatterns)
	var heads []string
	take := func(shape Shape) {
		if shape.Glued {
			heads = append(heads, literal(shape.Expr))
		}
		if !slices.Contains(base, shape.Expr) {
			base = append(base, shape.Expr)
		}
	}
	// The shapes no prefix describes are kept beside the matcher: maskers by where they run, and the URL forms as one alternation.
	var tokens, values []Shape
	var forms []string
	for i, shape := range declared {
		switch {
		case shape.Mask != nil:
			if shape.Loose {
				values = append(values, shape)
			} else {
				tokens = append(tokens, shape)
			}
		case shape.Address != "":
			if undeclared[i] = addressable(shape.Address); undeclared[i] == "" && !slices.Contains(forms, shape.Address) {
				forms = append(forms, shape.Address)
			}
		default:
			if undeclared[i] = joinable(shape.Expr); undeclared[i] == "" {
				take(shape)
			}
		}
	}
	prefixed := func(shape Shape) bool { return shape.Mask == nil && shape.Address == "" }
	if _, err := buildPrefixes(base, 0, heads); err != nil {
		// The declared shapes do not compile together: each is tried beside the ones before it, so one bad shape costs only itself.
		base, heads = slices.Clone(prefixPatterns), nil
		for i, shape := range declared {
			if undeclared[i] != "" || !prefixed(shape) {
				continue
			}
			kept, keptHeads := slices.Clone(base), slices.Clone(heads)
			take(shape)
			if _, err := buildPrefixes(base, 0, heads); err != nil {
				undeclared[i] = "Failed to compile alongside existing patterns: " + err.Error() + "."
				base, heads = kept, keptHeads
			}
		}
	}
	patterns := slices.Clone(base)
	for i, expr := range added {
		if refused[i] = joinable(expr); refused[i] == "" && !slices.Contains(patterns, expr) {
			patterns = append(patterns, expr)
		}
	}
	p, err := buildPrefixes(patterns, len(patterns)-len(base), heads)
	if err != nil {
		// Combined compilation failed; validate each added pattern incrementally so one bad pattern does not block others.
		patterns = slices.Clone(base)
		for i, expr := range added {
			if refused[i] != "" || slices.Contains(patterns, expr) {
				continue
			}
			with := append(slices.Clone(patterns), expr)
			if _, err := buildPrefixes(with, len(with)-len(base), heads); err != nil {
				refused[i] = "Failed to compile alongside existing patterns: " + err.Error() + "."
				continue
			}
			patterns = with
		}
		if p, err = buildPrefixes(patterns, len(patterns)-len(base), heads); err != nil {
			if p, err = buildPrefixes(base, 0, heads); err != nil {
				p = carriedMatcher()
			}
		}
	}
	// The matcher in force is a copy, so the built-in one stays as it is.
	held := *p
	held.tokens, held.values = tokens, values
	for _, shape := range slices.Concat(tokens, values) {
		held.opens = append(held.opens, shape.Opens...)
		if shape.Begins != nil {
			held.begins = append(held.begins, shape.Begins)
		}
	}
	if len(forms) > 0 {
		grouped := make([]string, len(forms))
		for i, form := range forms {
			grouped[i] = addressGroup(form)
		}
		if held.addresses, err = regexp2.Compile(pyCase(strings.Join(grouped, "|")), regexp2.IgnoreCase); err != nil {
			// Forms that each compile do not compile together: none is in force, and each is listed as refused.
			held.addresses = nil
			for i, shape := range declared {
				if shape.Address != "" && undeclared[i] == "" {
					undeclared[i] = "Failed to compile alongside the other addresses: " + err.Error() + "."
				}
			}
		}
	}
	inForceMatcher.Store(&held)
	return undeclared, refused
}

// addressable validates a declared URL form: it compiles the way the forms are matched, has exactly the two groups the mask reads, the
// part that stays and the secret, both unnamed so they keep the order they are written in, and stays closed inside the group it is
// matched in beside the other forms.
func addressable(expr string) string {
	alone, err := regexp2.Compile(pyCase(expr), regexp2.IgnoreCase)
	if err != nil {
		return "Invalid regular expression: " + err.Error() + "."
	}
	if groups := len(alone.GetGroupNumbers()) - 1; groups != 2 {
		return fmt.Sprintf("Has %d groups; an address has two, the part that stays readable and the secret.", groups)
	}
	for at, name := range alone.GetGroupNames() {
		if name != strconv.Itoa(at) {
			return fmt.Sprintf("Names a group (%s); an address has two unnamed groups, the part that stays readable and the secret.", name)
		}
	}
	joined, err := regexp2.Compile(pyCase(addressGroup(expr)+`(?<`+joinedEnd+`>)`), regexp2.IgnoreCase)
	if err != nil || !slices.Contains(joined.GetGroupNames(), joinedEnd) || len(joined.GetGroupNumbers())-1 != 3 {
		return "Leaves an unclosed character class, comment, or free-spacing mode when joined with the other addresses."
	}
	return ""
}

// addressGroup wraps one declared URL form in a group of its own, so an inline option the form sets ends with the form and never reaches
// the forms matched beside it.
func addressGroup(expr string) string {
	return `(?:` + expr + `)`
}

// shaped runs the declared maskers of one stage over text.
func (p *prefixes) shaped(maskers []Shape, text string, with func(string) string) string {
	for _, shape := range maskers {
		text = shape.Mask(text, with)
	}
	return text
}

// addressed masks the secret of every declared URL form in text, keeping the part of the address that names where it goes.
func (p *prefixes) addressed(text string, with func(string) string) string {
	if p.addresses == nil {
		return text
	}
	return sub(p.addresses, text, func(m *regexp2.Match) string {
		for i := 1; i+1 < m.GroupCount(); i += 2 {
			if kept := nth(m, i); kept != "" {
				return kept + with(nth(m, i+1))
			}
		}
		return m.String()
	})
}

// Replace returns text with each match of re replaced by with(match), for a declared Mask. A match that with returns unchanged
// stays as it is.
func Replace(re *regexp2.Regexp, text string, with func(m *regexp2.Match) string) string {
	return sub(re, text, with)
}

// Sentinel group appended after a pattern to verify it does not leave an unclosed class, comment, or free-spacing mode.
const joinedEnd = "icebathJoinedEnd"

// joinable validates that an extension pattern compiles cleanly, stays closed when joined,
// captures no groups, starts with >=2 literal characters, groups alternations, and avoids nested unbounded repetition.
func joinable(expr string) string {
	narrow := narrowRE2(expr, prefixOptions)
	alone, err := regexp2.Compile(narrow, prefixOptions)
	if err != nil {
		// The refusal quotes the pattern as it was written.
		if _, written := regexp2.Compile(expr, prefixOptions); written != nil {
			err = written
		}
		return "Invalid regular expression: " + err.Error() + "."
	}
	if names := alone.GetGroupNames(); len(names) > 1 {
		return fmt.Sprintf("Captures a group (%s), which could collide with another pattern's group or backreference.", names[1])
	}
	joined, err := regexp2.Compile(`(?:`+narrow+`)`+trailingGuard(expr)+`(?<`+joinedEnd+`>)`, prefixOptions)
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

// buildPrefixes compiles all prefix matcher variants from the built-in and declared patterns followed by added extension patterns.
// heads are the leading literals of the declared shapes that mask even when glued to a longer name. Each pattern is compiled through
// narrowRE2, so a class it holds is never walked rune by rune.
func buildPrefixes(patterns []string, added int, heads []string) (*prefixes, error) {
	p := &prefixes{patterns: patterns, added: added, heads: heads, alone: map[rune][]*regexp2.Regexp{}}
	carried := len(patterns) - added
	var branches, strict []string
	for i, pattern := range patterns {
		p.literals = append(p.literals, literal(pattern))
		branch := `(?:` + narrowRE2(pattern, prefixOptions) + `)`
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
// The factored rune is written as the pattern wrote it, where it already stood for itself.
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
		branch := `(?:` + narrowRE2(rest, prefixOptions) + `)`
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
		alternatives = append(alternatives, first+`(?:`+strings.Join(groups[first], "|")+`)`)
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
// (e.g., backup-sk-learn). A shape declared as glued always masks.
func (p *prefixes) gluedIdentifier(s []rune, start int, token string) bool {
	if start == 0 || s[start-1] != '-' && s[start-1] != '_' {
		return false
	}
	return !slices.ContainsFunc(p.heads, func(head string) bool { return strings.HasPrefix(token, head) }) && !opaqueRun(token)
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

// prefixPass masks prefixed tokens (both noise-split and contiguous/opaque-glued) using with.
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
var genericToken = compiled(`^(?:` + genericSK + `)$`)

// Generic reports whether the entire token matches genericSK (exempted for word slugs by the URL guard).
func Generic(token string) bool {
	return genericToken().MatchString(token)
}

// Query masks sensitive k=v pairs in an '&'-separated query or form body with "***".
func Query(query string) string {
	if query == "" {
		return query
	}
	pairs := strings.Split(query, "&")
	for i, pair := range pairs {
		if key, _, ok := strings.Cut(pair, "="); ok && sensitiveParams()[strings.ToLower(key)] {
			pairs[i] = key + "=***"
		}
	}
	return strings.Join(pairs, "&")
}
