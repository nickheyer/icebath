package redact

import (
	"encoding/base64"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a text that leaves the process for a remote reader becomes when masking it failed, so the raw text never leaves
const Unavailable = "[redaction-unavailable]"

// What a secret the caller knows by its value shows as where it stands in shared text
const knownMark = "«redacted-secret»"

// The one scrub of text that leaves the process for a remote reader, such as a chat, a peer agent or telemetry: the values held for the
// profile and every credential shape masked as a boundary that never hands one back masks them, then every bearer credential with no
// vendor prefix the shapes left, Bearer <opaque>, made Bearer [redacted]. With urls the credential parameters and user info of addresses
// are masked too, for a sink where nobody follows a link; with phones phone numbers are kept. It fails closed: when masking panics, the
// text given back is Unavailable
func Egress(profile, text string, urls, phones bool) string {
	return failClosed(func() string {
		return bearerSweep(Text(profile, text, Mode{Force: true, URLs: urls, Phones: phones}))
	})
}

// What scrub gives, or Unavailable when it panics
func failClosed(scrub func() string) (out string) {
	defer func() {
		if recover() != nil {
			out = Unavailable
		}
	}()
	return scrub()
}

// Text derived from stored conversation, such as a summary or search metadata, which can reach prompts the user never meant it for: every
// secret masked whatever the profile's switch says, the credential parameters and user info of addresses included
func Derived(profile, text string) string {
	return Text(profile, text, Mode{Force: true, URLs: true})
}

// Text that leaves this computer, such as a report a user pastes or uploads: every secret the caller knows by its value wherever it
// stands, then the text masked as egress masks it for every profile, with the parameters and user info of addresses, and with a marker
// that keeps nothing of a token or of the value of a secret named assignment. What icebath masks there besides: secret flags of command
// lines and their values as written or as items of a list, cookies, credential parameters of addresses as written and percent encoded,
// bearer and basic credentials standing alone, and email addresses and phone numbers. It fails closed as egress does
func Shared(text string, known ...string) string {
	if text == "" {
		return text
	}
	text = knownOut(text, known)
	return failClosed(func() string {
		out := bearerSweep(Text("", text, Mode{Force: true, URLs: true, Read: true, Secret: true}))
		if strings.Contains(out, "--") {
			out = sharedFlagItem.ReplaceAllString(out, `$1$2$3$4$5***$7`)
			out = sharedFlag.ReplaceAllString(out, `$1$2$3***`)
		}
		// The gate holds no i, so a cookie spelled with a dotless or dotted one still reaches the pattern
		if strings.Contains(strings.ToLower(out), "cook") {
			out = sharedCookie.ReplaceAllString(out, `$1***`)
		}
		if strings.Contains(out, "=") {
			out = sharedParam.ReplaceAllStringFunc(out, func(m string) string {
				loc := sharedParam.FindStringSubmatchIndex(m)
				name, value := m[loc[4]:loc[5]], m[loc[6]:loc[7]]
				if value == "" || value == "***" || !sharedParams[compactName(percentDecoded(name))] {
					return m
				}
				return m[loc[2]:loc[3]] + name + "=***"
			})
		}
		if strings.Contains(out, "%") {
			out = sharedEncodedParam.ReplaceAllStringFunc(out, func(m string) string {
				loc := sharedEncodedParam.FindStringSubmatchIndex(m)
				if !sharedParams[compactName(m[loc[4]:loc[5]])] || loc[8] == loc[9] {
					return m
				}
				return m[loc[2]:loc[7]] + "***"
			})
		}
		out = sharedBare.ReplaceAllStringFunc(out, func(m string) string {
			loc := sharedBare.FindStringSubmatchIndex(m)
			if credential := m[loc[6]:loc[7]]; !bareCredentialWord(m[loc[2]:loc[3]], credential) || credential == "***" {
				return m
			}
			return m[loc[2]:loc[5]] + "***"
		})
		return Personal(out)
	})
}

// Text that leaves this computer as a user asked for all of it: every secret the caller knows by its value masked wherever it stands,
// the first step of Shared, and nothing else changed
func Known(text string, known ...string) string {
	if text == "" {
		return text
	}
	return knownOut(text, known)
}

// Text with every value given replaced by a marker that keeps nothing of it, the longest first so no part of one is left behind; values
// shorter than Least characters, too short to be told from words, are left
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

// Every bearer credential with no vendor prefix made Bearer [redacted]: the word bearer in any case standing apart from a word of ASCII
// letters, digits and _ before it, blanks, then a bracketed residue of an earlier mask, such as [redacted-jwt], or a run of twenty
// characters of a token or more with its = padding. The floor keeps the bearer of bad news as written. Letters match as Python's case
// blind match reads them, so the dotless i, the long s, the dotted capital I and the Kelvin sign count as the letters they fold to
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

// End of the credential after the word bearer that ends at byte i, or -1 when none follows: one blank or more, then a bracketed residue
// or a token run of twenty characters or more and the = after it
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

// Whether a character is one of a bearer token's body, A to Z in either case, digits and ._~+/-, as a case blind match reads the class
func bearerTokenRune(r rune) bool {
	return r < utf8.RuneSelf && (bearerAlnum(r) || strings.ContainsRune("._~+/-", r)) || bearerFolds(r)
}

// Whether a character counts as an ASCII letter, a digit or _ before the word bearer, as a case blind match reads the class
func foldedWordRune(r rune) bool {
	return r < utf8.RuneSelf && (bearerAlnum(r) || r == '_') || bearerFolds(r)
}

// Whether a character is an ASCII letter or digit
func bearerAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// Whether a character outside ASCII matches an ASCII letter in Python's case blind matching: the dotted capital I, the dotless i, the
// long s and the Kelvin sign
func bearerFolds(r rune) bool {
	return r == 0x130 || r == 0x131 || r == 0x17f || r == 0x212a
}

// Flags of command lines whose value is a secret, icebath's list beside the one every text is masked with
const sharedFlagNames = `--(?:api[-_]?key|access[-_]?token|refresh[-_]?token|id[-_]?token|auth[-_]?token|client[-_]?secret|private[-_]?key|` +
	`secret[-_]?key|password|passwd|credential|token|secret)`

var (
	// A secret flag and its value: --api-key VALUE, --token=VALUE, with or without quotes. Case folds as Python's does, as in every other
	// pass, so a dotless or dotted i spells an i
	sharedFlag = regexp.MustCompile(pyCase(`(?i)(` + sharedFlagNames + `)(\s*=\s*|\s+)(['"]?)([^\s'",}\]]+)`))
	// A secret flag and its value as items of a list, such as an argument vector written as JSON: "--api-key", "VALUE"
	sharedFlagItem = regexp.MustCompile(pyCase(`(?i)(["'])(` + sharedFlagNames + `)(["'])(\s*,\s*)(["'])([^"']*)(["'])`))
	// Cookies, whose whole value is the session they carry
	sharedCookie = regexp.MustCompile(pyCase(`(?i)\b((?:set-)?cookie\s*[:=]\s*)([^\r\n]+)`))
	// A parameter of an address as written, its name and its value
	sharedParam = regexp.MustCompile(`([?&#;])([A-Za-z0-9_.~+%\-]{1,64})=([^&#;\s"'<>]*)`)
	// A parameter of an address percent encoded, as an address inside another address carries it
	sharedEncodedParam = regexp.MustCompile(pyCase(`(?i)(%(?:25)?(?:3f|26|23|3b))([A-Za-z0-9_.~+\-]{1,64})(%(?:25)?3d)([^%\s"'<>&]*)`))
	// A bearer or basic credential standing alone, outside a header
	sharedBare = regexp.MustCompile(`\b(Bearer|Basic|bearer|basic|BEARER|BASIC)(\s+)([A-Za-z0-9._~+/=\-]{8,})`)
)

// Names of the parameters of addresses whose values are credentials, by their letters and digits alone in lower case: those of the one
// parameter list every text is masked with, and the names of keys and session tokens icebath adds
var sharedParams = func() map[string]bool {
	names := map[string]bool{"authtoken": true, "privatekey": true, "secretkey": true, "xamzsecuritytoken": true, "securitytoken": true,
		"xamzcredential": true, "password": true, "passwd": true, "credential": true}
	for name := range sensitiveParams {
		names[compactName(name)] = true
	}
	return names
}()

// Letters and digits of a name in lower case, as names of parameters are compared. The dotless i is an i, as Python's case blind matching
// reads it and strings.ToLower already makes the dotted capital I one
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

// A name of a parameter with its percent escapes read, as far as they read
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

// Byte two hex digits stand for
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

// Whether the word after the scheme, Bearer or Basic, is a credential rather than a word of a sentence. A full stop that ends the sentence
// is no part of the word. A basic credential is user:password in base64, so after Basic a word that decodes to text holding a colon is one,
// whatever letters it is made of. Any word of twenty characters or more is one, as words of prose are shorter, and so is one holding a digit
// or a mark no word of prose holds, _ ~ + / or =. What is left is letters joined by dots and dashes, which is a credential unless every
// part of it reads as a word (proseWord): AbCdEfGhIjKl and xkzqwrtp are credentials, JavaScript, understanding and auto-configuration are
// words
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

// Whether a word is base64, in the standard or the URL alphabet, padded or not, of printable text holding a colon: user:password, which
// is what a basic credential encodes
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

// Whether ASCII letters read as a word of prose: all lower case, all upper case, or camel case of three humps at most (JavaScript,
// PostgreSQL, McDonald, iPhone), each hump after the first capitals alone or a capital with two lower case letters or more after it, where
// a run of capitals before a capitalised hump is an acronym of its own (SQLServer is SQL and Server); and every run of three lower case
// letters or more holds a vowel or y, as a word does and a random token often does not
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

// Whether a byte is an ASCII capital letter
func bearerUpper(c byte) bool {
	return c >= 'A' && c <= 'Z'
}

// Words of the name of a variable that say its value is a secret, such as the KEY of ACME_API_KEY
var secretWords = map[string]bool{"KEY": true, "APIKEY": true, "TOKEN": true, "SECRET": true, "PASSWORD": true, "PASSWD": true, "PASS": true,
	"PW": true, "CREDENTIAL": true, "CREDENTIALS": true, "AUTH": true, "PAT": true, "JWT": true, "HEADERS": true, "AUTHORIZATION": true}

// Whether the name of a variable says its value is a secret, by its words split at underscores, such as ACME_API_KEY or DB_PASSWORD;
// PWD and the like say no such thing
func SecretName(name string) bool {
	for word := range strings.SplitSeq(strings.ToUpper(name), "_") {
		if secretWords[word] {
			return true
		}
	}
	return false
}

// Whether a value of a variable whose name says it is secret reads as one: no path, address or sentence, which such a variable may hold
// all the same, such as the socket of SSH_AUTH_SOCK
func SecretValue(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.ContainsAny(value, " \t\n") && !strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "~") &&
		!strings.Contains(value, "://") && !strings.Contains(value, `:\`)
}
