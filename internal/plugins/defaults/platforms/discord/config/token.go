package config

import (
	"encoding/base64"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

// Discord bot token matcher for <base64 user id>.<base64 timestamp>.<hmac> and legacy mfa.<84 chars> tokens.
// ID-based tokens validate that the first segment decodes to a 17-20 digit snowflake (starting with M, N, or O)
// so dotted CamelCase identifiers are ignored; mfa. tokens require a non-token left boundary or trailing escape sequence.
// Trailing dots end a sentence unless followed by another segment character (e.g., <token>.attr).

// Escape sequences ending in an alphanumeric character that may immediately precede a token (\n, \xHH, %HH, \uHHHH, or ANSI SGR).
var escapeTail = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:\\[nrtbf]|\\x[0-9A-Fa-f]{2}|%[0-9A-Fa-f]{2}|\\u[0-9A-Fa-f]{4}|(?:\x1b|\\x1b|\\033|\\e)\[[0-9;]*m)\z`)
})

const (
	// Secret length after the "mfa." prefix.
	mfaLength = 84
	// Maximum lookback characters before "mfa." to check for a preceding escape sequence.
	escapeReach = 12
)

// maskTokens replaces every bot token in text with with(token), skipping overlaps inside already-masked tokens. Every form of the
// token has a dot, so text without one holds none.
func maskTokens(text string, with func(string) string) string {
	if !strings.Contains(text, ".") {
		return text
	}
	var b strings.Builder
	pos, masked := 0, false
	for i := 0; i < len(text); i++ {
		end := -1
		switch text[i] {
		case 'm':
			if end = mfaToken(text, i); end >= 0 && !mfaLeft(text, i) {
				end = -1
			}
		case 'M', 'N', 'O':
			var head int
			if head, end = idToken(text, i); end >= 0 && !snowflake(text[i:head]) {
				end = -1
			}
		}
		if end < 0 {
			continue
		}
		b.WriteString(text[pos:i])
		b.WriteString(with(text[i:end]))
		pos, masked = end, true
		i = end - 1
	}
	if !masked {
		return text
	}
	b.WriteString(text[pos:])
	return b.String()
}

// segmentByte reports whether c is valid inside a Discord token segment (alphanumeric, '_', or '-').
func segmentByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

// segmentEnd returns the end offset of a token-segment run starting at from, capped at limit bytes if limit >= 0.
func segmentEnd(text string, from, limit int) int {
	end := from
	for end < len(text) && (limit < 0 || end-from < limit) && segmentByte(text[end]) {
		end++
	}
	return end
}

// tokenEnds reports whether end terminates a token rather than continuing a segment or dotted identifier (<token>.attr).
func tokenEnds(text string, end int) bool {
	if end >= len(text) {
		return true
	}
	return !segmentByte(text[end]) && !(text[end] == '.' && end+1 < len(text) && segmentByte(text[end+1]))
}

// mfaToken returns the end offset of an mfa.<84-char> token starting at i, or -1.
func mfaToken(text string, i int) int {
	if !strings.HasPrefix(text[i:], "mfa.") {
		return -1
	}
	from := i + len("mfa.")
	end := segmentEnd(text, from, mfaLength+1)
	if end-from != mfaLength || !tokenEnds(text, end) {
		return -1
	}
	return end
}

// idToken returns the first-dot and end offsets of an ID-form token at i (23-28, 6-7, and >=27 chars), or (-1, -1).
func idToken(text string, i int) (int, int) {
	head := segmentEnd(text, i+1, 28)
	if n := head - (i + 1); n < 22 || n > 27 || head >= len(text) || text[head] != '.' {
		return -1, -1
	}
	stamp := segmentEnd(text, head+1, 8)
	if n := stamp - (head + 1); n < 6 || n > 7 || stamp >= len(text) || text[stamp] != '.' {
		return -1, -1
	}
	end := segmentEnd(text, stamp+1, -1)
	if end-(stamp+1) < 27 || !tokenEnds(text, end) {
		return -1, -1
	}
	return head, end
}

// mfaLeft reports whether start is a valid left boundary for an mfa. token (text start, non-token byte, or escape tail).
func mfaLeft(text string, start int) bool {
	if start == 0 || !segmentByte(text[start-1]) && text[start-1] != '.' {
		return true
	}
	from := start
	for n := 0; n < escapeReach && from > 0; n++ {
		_, size := utf8.DecodeLastRuneInString(text[:from])
		from -= size
	}
	return escapeTail().MatchString(text[from:start])
}

// snowflake reports whether head decodes as padded URL-safe base64 to a 17-20 digit ASCII Discord user ID.
func snowflake(head string) bool {
	decoded, err := base64.URLEncoding.DecodeString(head + strings.Repeat("=", (4-len(head)%4)%4))
	if err != nil || len(decoded) < 17 || len(decoded) > 20 {
		return false
	}
	for _, c := range decoded {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
