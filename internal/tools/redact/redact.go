// Package redact masks secrets across tool outputs, logs, and outbound messages,
// covering profile-specific vault/source values, private keys, prefixed tokens, the keys plugins declare for the services they speak
// to, JWTs, URL credentials, HTTP headers, CLI flags, connection strings, form bodies, and secret assignments.
package redact

import (
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Mode configures redaction behavior for a single pass.
type Mode struct {
	// Enforces shape redaction regardless of profile settings and enables strict network-path and basic-pair masking.
	Force bool
	// Treats input as source code, skipping assignment passes to preserve fixtures like MAX_TOKENS=100.
	Code bool
	// Marks file reads for the model using nonreusable markers so masked tokens cannot be mistaken for usable keys.
	Read bool
	// Enables credential store and secret assignment passes even when Code or Read is set.
	Secret bool
	// Masks URL credential query parameters and full userinfo.
	URLs bool
	// Preserves phone numbers without masking.
	Phones bool
	// Disables shape redaction for the profile unless Force is set. Profile-held values are still scrubbed.
	Off bool
}

// Text scrubs profile-held secrets first, then applies shape redaction unless Off is set without Force.
// An empty profile scrubs values across all profiles (for unattributed text such as server logs).
func Text(profile, text string, m Mode) string {
	if text == "" {
		return text
	}
	if profile == "" {
		text = FilledAny(text)
	} else {
		text = Filled(profile, text)
	}
	if m.Off && !m.Force {
		return text
	}
	return Shapes(text, m)
}

// Shapes applies pattern-based secret redaction without profile-specific state.
// Key blocks run before token passes so partial PEM bodies containing token prefixes are not interrupted.
func Shapes(text string, m Mode) string {
	if text == "" {
		return text
	}
	code := (m.Code || m.Read) && !m.Secret
	with := Ends
	if m.Read {
		with = nonreusable
	}
	declared := inForce()
	text = keyBlocks(text)
	text = prefixPass(text, with)
	// Keys no fixed prefix marks, as the plugins that speak to their services declare them.
	text = declared.shaped(declared.tokens, text, with)
	var processKeys [][2]int
	if m.Secret {
		// Run store passes before assignment passes so "password=a b" masks completely rather than stopping at the space.
		text = storeLines(text, with)
		processKeys = awsProcessKeys(text)
	}
	if !code {
		if len(processKeys) == 0 {
			text = assignments(text, m.Read)
		} else {
			// Keep AWS credential_process = commands readable while still running other passes on their arguments.
			text = outside(text, processKeys, func(part string) string { return assignments(part, m.Read) })
		}
	}
	text = cliSecrets(text, with)
	text = labelledFields(text, with)
	if m.Force && strings.Contains(text, "=") {
		text = basicPairs(text)
	}
	text = authorization(text, Ends)
	if strings.Contains(text, ":") {
		text = headerValues(text)
	}
	// Declared keys an ordinary labelled value can look like, once those values are masked.
	text = declared.shaped(declared.values, text, with)
	if strings.Contains(text, "://") {
		text = urlCredentials(declared, text, code, m.Read)
	}
	if m.Force && strings.Contains(text, "//") {
		text = networkPaths(text)
	}
	if hit(kvGate(), text) {
		text = kvStrings(text, code)
	}
	if strings.Contains(text, "eyJ") {
		text = jwt().ReplaceAllStringFunc(text, Ends)
	}
	if strings.Contains(text, "icebath-session=") || strings.Contains(text, "/webapp/launch#") {
		text = webappLinks(text)
	}
	if m.URLs {
		text = strictURLs(text)
	}
	if strings.Contains(text, "&") && strings.Contains(text, "=") {
		text = form(text)
	}
	if strings.Contains(text, "+") && !m.Phones {
		text = phones(text)
	}
	return text
}

// Holds reports whether text contains any recognized credential shape (excluding phone numbers and variable references).
func Holds(text string) bool {
	return Shapes(text, Mode{Force: true, Phones: true}) != text
}

// File redacts file content for the model using nonreusable markers. Set secret for .env and credential store files.
func File(text string, secret bool) string {
	return Shapes(text, Mode{Read: true, Secret: secret})
}

const (
	// Expression of jwt, which the built-in pattern list shows without compiling it.
	jwtExpr = `eyJ[A-Za-z0-9_-]{10,}(?:\.[A-Za-z0-9_=-]{4,}){0,2}`
	// Expression of phone, which the built-in pattern list shows without compiling it.
	phoneExpr = `(?<![0-9A-Za-z_.])(\+[1-9]\d{6,14})(?![A-Za-z0-9])`
)

var (
	// JSON web token with 1 to 3 dot-separated segments.
	jwt = compiled(jwtExpr)
	// E.164 phone number, excluding version suffixes like python-3.14.7+20260901 and identifier suffixes.
	phone = compiled2(phoneExpr, regexp2.None)
	// Control, zero-width, and directional characters stripped from display masks.
	displayControls = compiled(`[\x00-\x1f\x7f\x{80}-\x{9f}\x{200b}-\x{200f}\x{202a}-\x{202e}\x{2060}-\x{2064}]`)
)

// phones masks E.164 phone numbers, preserving the leading 2 or 4 and trailing 2 or 4 characters.
func phones(text string) string {
	return sub(phone(), text, func(m *regexp2.Match) string {
		number := []rune(nth(m, 1))
		keep := 4
		if len(number) <= 8 {
			keep = 2
		}
		return string(number[:keep]) + "****" + string(number[len(number)-keep:])
	})
}

// Ends returns the first 6 and last 4 characters of value (or "***" if shorter than 18 or empty).
func Ends(value string) string {
	if value == "" {
		return "***"
	}
	return Display(value, 6, 4, 18, "***", "")
}

// Short returns the first and last 4 characters of value (or "***" if shorter than 12).
func Short(value string) string {
	return Display(value, 4, 4, 12, "***", "")
}

// Display strips control/invisible characters from value and returns head/tail excerpts, short if below floor, or empty.
func Display(value string, head, tail, floor int, short, empty string) string {
	if value != "" {
		value = displayControls().ReplaceAllString(value, "")
	}
	if value == "" {
		return empty
	}
	if utf8.RuneCountInString(value) < floor {
		return short
	}
	return strs.Head(value, head) + "..." + strs.Tail(value, tail)
}

// nonreusable returns a non-reusable redaction marker preserving only the token's prefix when recognized.
func nonreusable(value string) string {
	if value != "" {
		if label := inForce().label(value); label != "" {
			return "«redacted:" + label + "...»"
		}
	}
	return "«redacted-secret»"
}

// Python-compatible \s and \S character classes including file, group, record, and unit separators.
const (
	blank    = `[` + strs.SpaceClass + `]`
	notBlank = `[^` + strs.SpaceClass + `]`
)

// pyLower lowercases s using Python str.lower() semantics, mapping U+0130 ('İ') to "i\u0307" instead of bare 'i'.
func pyLower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, string(rune(0x130)), "i"+string(rune(0x307))))
}

// hit reports whether re matches anywhere in text.
func hit(re *regexp2.Regexp, text string) bool {
	ok, err := re.MatchString(text)
	return err == nil && ok
}

// nth returns the text of numbered capture group i in m, or "" if unmatched.
func nth(m *regexp2.Match, i int) string {
	if g := m.GroupByNumber(i); g != nil && len(g.Captures) > 0 {
		return g.String()
	}
	return ""
}

// named returns the text of named capture group name in m, or "" if unmatched.
func named(m *regexp2.Match, name string) string {
	if g := m.GroupByName(name); g != nil && len(g.Captures) > 0 {
		return g.String()
	}
	return ""
}

// reach returns the start and end byte offsets of g in matched text, or (-1, -1) if unmatched.
func reach(g *regexp2.Group) (int, int) {
	if g == nil || len(g.Captures) == 0 {
		return -1, -1
	}
	start, length := g.ByteRange()
	return start, start + length
}
