package redact

import (
	"encoding/base64"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Discord bot tokens: <base64 user id>.<base64 timestamp>.<hmac>, and the discontinued mfa.<84 characters> form. A long dotted CamelCase
// identifier fits the id form's shape too, so a candidate of that form counts only when its first segment decodes to a Discord user id, a
// snowflake of 17 to 20 ASCII digits, which is what the first segment of a real token always is. The first character is the top six bits
// of the id's leading digit: ids led by 0 to 3 give M, 4 to 7 give N and 8 or 9 give O, at every snowflake length. Neither form needs a
// word bound on its left, since output dumped as JSON, URL encoded or coloured glues the letter or digit of an escape to the token; mfa.
// has no id to decode, so it needs a left neighbour that is no token character or the end of an escape spelling instead. Candidates are
// tried at every offset, overlapping, as a lookahead finds them. On the right, a dot that ends the run (a token at the end of a sentence)
// is punctuation, and one that continues a dotted name (<token>.attr) makes the run no token

// Escape spellings whose last character is a letter or digit glued to what follows: \n, \r, \t, \b and \f, \xHH, %HH, \uHHHH, and an
// SGR colour written raw, as \x1b, as \033 or as \e
var escapeTail = regexp.MustCompile(`(?:\\[nrtbf]|\\x[0-9A-Fa-f]{2}|%[0-9A-Fa-f]{2}|\\u[0-9A-Fa-f]{4}|(?:\x1b|\\x1b|\\033|\\e)\[[0-9;]*m)\z`)

const (
	// Characters of the secret after mfa.
	mfaLength = 84
	// Characters before mfa. that an escape spelling ending right before it may start in
	escapeReach = 12
)

// Text with every Discord bot token masked whole by with, the rest kept as it is. A candidate that starts inside a token already masked is
// passed over
func discord(text string, with func(string) string) string {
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

// Whether c is a character of a token segment: a letter, a digit, _ or -
func segmentByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

// Byte offset where the run of segment characters that starts at from ends, looking at most limit characters far; a limit below zero
// looks to the end of the text
func segmentEnd(text string, from, limit int) int {
	end := from
	for end < len(text) && (limit < 0 || end-from < limit) && segmentByte(text[end]) {
		end++
	}
	return end
}

// Whether a run of segment characters that ends at end ends a token: nothing more of a segment follows, nor a dot that a segment
// character follows, which continues a dotted name
func tokenEnds(text string, end int) bool {
	if end >= len(text) {
		return true
	}
	return !segmentByte(text[end]) && !(text[end] == '.' && end+1 < len(text) && segmentByte(text[end+1]))
}

// End of the mfa. token that starts at i, -1 when none does: mfa. and exactly 84 segment characters, then the end of the token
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

// End of the first segment and of the whole id-form token that starts at i, -1 for both when none does: a first segment of 23 to 28
// characters led by M, N or O, a second of 6 or 7, a third of 27 or more, joined by dots, then the end of the token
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

// Whether mfa. at start stands where a token may begin: at the start of the text, after a character no token holds, or right after an
// escape spelling that starts within the twelve characters before it
func mfaLeft(text string, start int) bool {
	if start == 0 || !segmentByte(text[start-1]) && text[start-1] != '.' {
		return true
	}
	from := start
	for n := 0; n < escapeReach && from > 0; n++ {
		_, size := utf8.DecodeLastRuneInString(text[:from])
		from -= size
	}
	return escapeTail.MatchString(text[from:start])
}

// Whether the first segment of an id-form token decodes, as URL-safe base64 padded to a whole quantum, to a Discord user id: 17 to 20
// ASCII digits. A segment one character past a whole quantum is no base64 at all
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
