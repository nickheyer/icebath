package redact

import (
	"encoding/base64"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Unavailable is returned instead of raw text if egress redaction panics.
const Unavailable = "[redaction-unavailable]"

// Marker used in shared text for caller-supplied secret values.
const knownMark = "«redacted-secret»"

// Egress redacts outbound text (chat replies, peer messages, telemetry) using profile secrets,
// strict shape rules, and a final sweep converting unprefixed Bearer tokens to "Bearer [redacted]".
// Set urls to strip URL credential parameters/userinfo, and phones to preserve phone numbers.
// Fails closed by returning Unavailable if redaction panics.
func Egress(profile, text string, urls, phones bool) string {
	return failClosed(func() string {
		return bearerSweep(Text(profile, text, Mode{Force: true, URLs: urls, Phones: phones}))
	})
}

// failClosed runs scrub and returns Unavailable if it panics.
func failClosed(scrub func() string) (out string) {
	defer func() {
		if recover() != nil {
			out = Unavailable
		}
	}()
	return scrub()
}

// Derived force-redacts conversation-derived text (summaries, search metadata), including URL credentials and userinfo.
func Derived(profile, text string) string {
	return Text(profile, text, Mode{Force: true, URLs: true})
}

// Shared redacts text leaving the local machine (e.g., pasted or uploaded reports).
// It replaces known secret values first, applies strict nonreusable redaction across all profiles,
// masks sensitive CLI flags, cookies, URL parameters (raw and percent-encoded), standalone Bearer/Basic tokens,
// and PII (emails and phone numbers), failing closed with Unavailable.
func Shared(text string, known ...string) string {
	if text == "" {
		return text
	}
	text = knownOut(text, known)
	return failClosed(func() string {
		out := bearerSweep(Text("", text, Mode{Force: true, URLs: true, Read: true, Secret: true}))
		if strings.Contains(out, "--") {
			out = sharedFlagItem().ReplaceAllString(out, `$1$2$3$4$5***$7`)
			out = sharedFlag().ReplaceAllString(out, `$1$2$3***`)
		}
		// Omit 'i' from the gate so cookies spelled with Turkish dotted/dotless 'i' still match.
		if strings.Contains(strings.ToLower(out), "cook") {
			out = sharedCookie().ReplaceAllString(out, `$1***`)
		}
		if strings.Contains(out, "=") {
			param := sharedParam()
			out = param.ReplaceAllStringFunc(out, func(m string) string {
				loc := param.FindStringSubmatchIndex(m)
				name, value := m[loc[4]:loc[5]], m[loc[6]:loc[7]]
				if value == "" || value == "***" || !sharedParams()[compactName(percentDecoded(name))] {
					return m
				}
				return m[loc[2]:loc[3]] + name + "=***"
			})
		}
		if strings.Contains(out, "%") {
			encoded := sharedEncodedParam()
			out = encoded.ReplaceAllStringFunc(out, func(m string) string {
				loc := encoded.FindStringSubmatchIndex(m)
				if !sharedParams()[compactName(m[loc[4]:loc[5]])] || loc[8] == loc[9] {
					return m
				}
				return m[loc[2]:loc[7]] + "***"
			})
		}
		bare := sharedBare()
		out = bare.ReplaceAllStringFunc(out, func(m string) string {
			loc := bare.FindStringSubmatchIndex(m)
			if credential := m[loc[6]:loc[7]]; !bareCredentialWord(m[loc[2]:loc[3]], credential) || credential == "***" {
				return m
			}
			return m[loc[2]:loc[5]] + "***"
		})
		return Personal(out)
	})
}

// Known replaces only caller-supplied secret values with knownMark, leaving everything else unchanged.
func Known(text string, known ...string) string {
	if text == "" {
		return text
	}
	return knownOut(text, known)
}

// knownOut replaces values of length >= Least (longest first) with knownMark.
func knownOut(text string, known []string) string {
	var kept []string
	for _, value := range known {
		if value = strings.TrimSpace(value); utf8.RuneCountInString(value) >= Least && !slices.Contains(kept, value) {
			kept = append(kept, value)
		}
	}
	slices.SortStableFunc(kept, func(a, b string) int { return utf8.RuneCountInString(b) - utf8.RuneCountInString(a) })
	for _, value := range kept {
		text = strings.ReplaceAll(text, value, knownMark)
	}
	return text
}

// bearerSweep replaces unprefixed Bearer tokens (or prior bracketed markers) with "Bearer [redacted]".
// Preserves ordinary prose like "bearer of bad news" via the 20-char minimum length,
// and matches case-insensitively with Python case-folding rules (including Turkish I variants, long s, and Kelvin sign).
func bearerSweep(text string) string {
	var b strings.Builder
	last := 0
	for i := 0; i+len("bearer") <= len(text); i++ {
		if !strings.EqualFold(text[i:i+len("bearer")], "bearer") {
			continue
		}
		if r, _ := utf8.DecodeLastRuneInString(text[:i]); i > 0 && foldedWordRune(r) {
			continue
		}
		end := bearerEnd(text, i+len("bearer"))
		if end < 0 {
			continue
		}
		b.WriteString(text[last:i])
		b.WriteString("Bearer [redacted]")
		last = end
		i = end - 1
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// bearerEnd returns the end offset of a Bearer token or bracketed marker starting after whitespace at byte i, or -1.
func bearerEnd(text string, i int) int {
	j := i
	for j < len(text) {
		r, size := utf8.DecodeRuneInString(text[j:])
		if !strs.Space(r) {
			break
		}
		j += size
	}
	if j == i || j >= len(text) {
		return -1
	}
	if text[j] == '[' {
		if k := strings.IndexByte(text[j+1:], ']'); k > 0 {
			return j + 1 + k + 1
		}
		return -1
	}
	k, count := j, 0
	for k < len(text) {
		r, size := utf8.DecodeRuneInString(text[k:])
		if !bearerTokenRune(r) {
			break
		}
		k += size
		count++
	}
	if count < 20 {
		return -1
	}
	for k < len(text) && text[k] == '=' {
		k++
	}
	return k
}

// bearerTokenRune reports whether r is valid in a bearer token body (ASCII alphanumeric, ._~+/-, or Python-folded equivalents).
func bearerTokenRune(r rune) bool {
	return r < utf8.RuneSelf && (bearerAlnum(r) || strings.ContainsRune("._~+/-", r)) || bearerFolds(r)
}

// foldedWordRune reports whether r counts as an ASCII word character before "bearer" under Python case-folding.
func foldedWordRune(r rune) bool {
	return r < utf8.RuneSelf && (bearerAlnum(r) || r == '_') || bearerFolds(r)
}

// bearerAlnum reports whether r is an ASCII letter or digit.
func bearerAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// bearerFolds reports whether r folds to an ASCII letter under Python case-insensitive matching (İ, ı, ſ, K).
func bearerFolds(r rune) bool {
	return r == 0x130 || r == 0x131 || r == 0x17f || r == 0x212a
}

const (
	// Additional CLI flags treated as secret in Shared mode.
	sharedFlagNames = `--(?:api[-_]?key|access[-_]?token|refresh[-_]?token|id[-_]?token|auth[-_]?token|client[-_]?secret|private[-_]?key|` +
		`secret[-_]?key|password|passwd|credential|token|secret)`
	// Expression of sharedFlag, which the built-in pattern list shows without compiling it.
	sharedFlagExpr = `(?i)(` + sharedFlagNames + `)(\s*=\s*|\s+)(['"]?)([^\s'",}\]]+)`
	// Expression of sharedCookie, which the built-in pattern list shows without compiling it.
	sharedCookieExpr = `(?i)\b((?:set-)?cookie\s*[:=]\s*)([^\r\n]+)`
	// Expression of sharedEncodedParam, which the built-in pattern list shows without compiling it.
	sharedEncodedParamExpr = `(?i)(%(?:25)?(?:3f|26|23|3b))([A-Za-z0-9_.~+\-]{1,64})(%(?:25)?3d)([^%\s"'<>&]*)`
	// Expression of sharedBare, which the built-in pattern list shows without compiling it.
	sharedBareExpr = `\b(Bearer|Basic|bearer|basic|BEARER|BASIC)(\s+)([A-Za-z0-9._~+/=\-]{8,})`
)

var (
	// Secret CLI flag and value (--api-key VALUE, --token=VALUE), with Python case-folding for Turkish I variants.
	sharedFlag = compiled(sharedFlagExpr)
	// Secret CLI flag and value as JSON/list items (e.g., "--api-key", "VALUE").
	sharedFlagItem = compiled(`(?i)(["'])(` + sharedFlagNames + `)(["'])(\s*,\s*)(["'])([^"']*)(["'])`)
	// Cookie and Set-Cookie headers containing session credentials.
	sharedCookie = compiled(sharedCookieExpr)
	// Unencoded URL query/matrix parameter key and value.
	sharedParam = compiled(`([?&#;])([A-Za-z0-9_.~+%\-]{1,64})=([^&#;\s"'<>]*)`)
	// Percent-encoded URL parameter key and value (e.g., inside a nested URL).
	sharedEncodedParam = compiled(sharedEncodedParamExpr)
	// Standalone Bearer or Basic credential outside an Authorization header.
	sharedBare = compiled(sharedBareExpr)
)

// Normalized lowercase alphanumeric URL parameter names treated as secrets in Shared mode.
var sharedParams = sync.OnceValue(func() map[string]bool {
	names := map[string]bool{"authtoken": true, "privatekey": true, "secretkey": true, "xamzsecuritytoken": true, "securitytoken": true,
		"xamzcredential": true, "password": true, "passwd": true, "credential": true}
	for name := range sensitiveParams() {
		names[compactName(name)] = true
	}
	return names
})

// compactName lowercases name and strips non-alphanumeric runes, mapping dotless 'ı' to 'i' to match Python case-folding.
func compactName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r == 0x131 {
			r = 'i'
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// percentDecoded decodes valid %HH hex escapes in name.
func percentDecoded(name string) string {
	if !strings.Contains(name, "%") {
		return name
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if name[i] == '%' && i+2 < len(name) {
			if c, ok := hexPair(name[i+1 : i+3]); ok {
				b.WriteByte(c)
				i += 2
				continue
			}
		}
		b.WriteByte(name[i])
	}
	return b.String()
}

// hexPair parses two ASCII hex characters into a byte.
func hexPair(digits string) (byte, bool) {
	var out byte
	for _, d := range []byte(digits) {
		switch {
		case d >= '0' && d <= '9':
			out = out<<4 | (d - '0')
		case d >= 'a' && d <= 'f':
			out = out<<4 | (d - 'a' + 10)
		case d >= 'A' && d <= 'F':
			out = out<<4 | (d - 'A' + 10)
		default:
			return 0, false
		}
	}
	return out, true
}

// bareCredentialWord reports whether a standalone token after Bearer or Basic is a credential rather than prose.
// Basic tokens decoding to printable "user:pass", tokens >=20 chars, tokens with digits or [_~+/=],
// and non-prose dot/dash segments are treated as credentials.
func bareCredentialWord(scheme, word string) bool {
	core := strings.TrimRight(word, ".")
	if strings.EqualFold(scheme, "basic") && basicCredential(core) {
		return true
	}
	if len(core) >= 20 || strings.ContainsAny(core, "0123456789_~+/=") {
		return true
	}
	for part := range strings.FieldsFuncSeq(core, func(r rune) bool { return r == '.' || r == '-' }) {
		if !proseWord(part) {
			return true
		}
	}
	return false
}

// basicCredential reports whether word is base64 (standard or URL-safe, padded or unpadded) encoding printable "user:password".
func basicCredential(word string) bool {
	raw := strings.TrimRight(word, "=")
	for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
		decoded, err := encoding.DecodeString(raw)
		if err != nil {
			continue
		}
		if text := string(decoded); utf8.ValidString(text) && strings.Contains(text, ":") &&
			!strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }) {
			return true
		}
	}
	return false
}

// proseWord reports whether an ASCII alphabetic segment looks like an English word (all lower, all upper,
// or <=3 CamelCase humps with vowels/y in lowercase runs >=3 chars).
func proseWord(part string) bool {
	var humps []string
	start := 0
	for i := 1; i < len(part); i++ {
		if bearerUpper(part[i]) && (!bearerUpper(part[i-1]) || i+1 < len(part) && !bearerUpper(part[i+1])) {
			humps = append(humps, part[start:i])
			start = i
		}
	}
	humps = append(humps, part[start:])
	if len(humps) > 3 {
		return false
	}
	for n, hump := range humps {
		lower := strings.TrimLeftFunc(hump, func(r rune) bool { return r < utf8.RuneSelf && bearerUpper(byte(r)) })
		if lower == "" {
			continue
		}
		if n > 0 && (len(lower) < 2 || len(hump)-len(lower) != 1) {
			return false
		}
		if len(lower) >= 3 && !strings.ContainsAny(lower, "aeiouy") {
			return false
		}
	}
	return true
}

// bearerUpper reports whether c is an ASCII uppercase letter.
func bearerUpper(c byte) bool {
	return c >= 'A' && c <= 'Z'
}

// Variable name tokens indicating a secret value (e.g., KEY in ACME_API_KEY).
var secretWords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"KEY": true, "APIKEY": true, "TOKEN": true, "SECRET": true, "PASSWORD": true, "PASSWD": true, "PASS": true,
		"PW": true, "CREDENTIAL": true, "CREDENTIALS": true, "AUTH": true, "PAT": true, "JWT": true, "HEADERS": true, "AUTHORIZATION": true}
})

// SecretName reports whether any underscore-delimited component of name matches secretWords (excluding PWD).
func SecretName(name string) bool {
	for word := range strings.SplitSeq(strings.ToUpper(name), "_") {
		if secretWords()[word] {
			return true
		}
	}
	return false
}

// SecretValue reports whether value looks like a secret rather than a file path, URL, or prose (e.g., SSH_AUTH_SOCK).
func SecretValue(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.ContainsAny(value, " \t\n") && !strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "~") &&
		!strings.Contains(value, "://") && !strings.Contains(value, `:\`)
}
