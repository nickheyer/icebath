package redact

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// What a secret the caller knows by its value shows as where it stands in shared text
const knownMark = "«redacted-secret»"

// Fewest characters a value the caller knows must have to be masked wherever it stands, so a short word that happens to be a value of a
// variable is not taken out of every sentence
const knownLeast = 8

// Flags of command lines whose value is a secret
const secretFlag = `--(?:api[-_]?key|access[-_]?token|refresh[-_]?token|id[-_]?token|auth[-_]?token|client[-_]?secret|private[-_]?key|` +
	`secret[-_]?key|password|passwd|credential|token|secret)`

var (
	// A secret flag and its value: --api-key VALUE, --token=VALUE, with or without quotes
	flagValue = regexp.MustCompile(`(?i)(` + secretFlag + `)(\s*=\s*|\s+)(['"]?)([^\s'",}\]]+)`)
	// A secret flag and its value as items of a list, such as an argument vector written as JSON: "--api-key", "VALUE"
	flagItem = regexp.MustCompile(`(?i)(["'])(` + secretFlag + `)(["'])(\s*,\s*)(["'])([^"']*)(["'])`)
	// Cookies, whose whole value is the session they carry
	cookieHeader = regexp.MustCompile(`(?i)\b((?:set-)?cookie\s*[:=]\s*)([^\r\n]+)`)
	// A parameter of an address as written, its name and its value
	urlParam = regexp.MustCompile(`([?&#;])([A-Za-z0-9_.~+%\-]{1,64})=([^&#;\s"'<>]*)`)
	// A parameter of an address percent encoded, as an address inside another address carries it
	encodedParam = regexp.MustCompile(`(?i)(%(?:25)?(?:3f|26|23|3b))([A-Za-z0-9_.~+\-]{1,64})(%(?:25)?3d)([^%\s"'<>&]*)`)
	// A bearer or basic credential standing alone, outside a header
	bareCredential = regexp.MustCompile(`\b(Bearer|Basic|bearer|basic|BEARER|BASIC)(\s+)([A-Za-z0-9._~+/=\-]{8,})`)
)

// Names of the parameters of addresses whose values are credentials, by their letters and digits alone, in lower case
var credentialParams = func() map[string]bool {
	names := map[string]bool{"authtoken": true, "privatekey": true, "secretkey": true, "xamzsecuritytoken": true, "securitytoken": true,
		"xamzcredential": true, "password": true, "passwd": true, "credential": true}
	for name := range sensitiveParams {
		names[compact(name)] = true
	}
	return names
}()

// Letters and digits of a name in lower case, as names of parameters are compared
func compact(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Text that leaves this computer, such as a report a person pastes or uploads: every secret the caller knows by its value wherever it
// stands, every token the patterns know masked by a marker that keeps nothing of it, the values of secret named assignments, secret flags
// of command lines and their values, cookies and every header that carries a credential, credential parameters of addresses as written
// and percent encoded, bearer and basic credentials standing alone, and email addresses and phone numbers
func Shared(text string, known ...string) string {
	if text == "" {
		return text
	}
	text = values(text, known)
	text = Text(text, true, nonreusable)
	if strings.Contains(text, "--") {
		text = flagItem.ReplaceAllString(text, `$1$2$3$4$5***$7`)
		text = flagValue.ReplaceAllString(text, `$1$2$3***`)
	}
	if strings.Contains(strings.ToLower(text), "cookie") {
		text = cookieHeader.ReplaceAllString(text, `$1***`)
	}
	if strings.Contains(text, "=") {
		text = urlParam.ReplaceAllStringFunc(text, func(m string) string {
			loc := urlParam.FindStringSubmatchIndex(m)
			if !credentialParams[compact(decoded(group(m, loc, 2)))] || group(m, loc, 3) == "" {
				return m
			}
			return group(m, loc, 1) + group(m, loc, 2) + "=***"
		})
	}
	if strings.Contains(text, "%") {
		text = encodedParam.ReplaceAllStringFunc(text, func(m string) string {
			loc := encodedParam.FindStringSubmatchIndex(m)
			if !credentialParams[compact(group(m, loc, 2))] || group(m, loc, 4) == "" {
				return m
			}
			return group(m, loc, 1) + group(m, loc, 2) + group(m, loc, 3) + "***"
		})
	}
	text = bareCredential.ReplaceAllStringFunc(text, func(m string) string {
		loc := bareCredential.FindStringSubmatchIndex(m)
		if credential := group(m, loc, 3); !credentialWord(credential) || credential == "***" {
			return m
		}
		return group(m, loc, 1) + group(m, loc, 2) + "***"
	})
	return Personal(text)
}

// Text that leaves this computer as a person asked for all of it: every secret the caller knows by its value masked wherever it stands,
// the first step of Shared, and nothing else changed
func Known(text string, known ...string) string {
	if text == "" {
		return text
	}
	return values(text, known)
}

// Text with every value given replaced by a marker that keeps nothing of it, the longest first so no part of one is left behind; values
// too short to be told from words are left
func values(text string, known []string) string {
	var kept []string
	for _, value := range known {
		if value = strings.TrimSpace(value); utf8.RuneCountInString(value) >= knownLeast && !slices.Contains(kept, value) {
			kept = append(kept, value)
		}
	}
	slices.SortStableFunc(kept, func(a, b string) int { return utf8.RuneCountInString(b) - utf8.RuneCountInString(a) })
	for _, value := range kept {
		text = strings.ReplaceAll(text, value, knownMark)
	}
	return text
}

// Words of the name of a variable that say its value is a secret, such as the KEY of OPENAI_API_KEY
var secretWords = map[string]bool{"KEY": true, "APIKEY": true, "TOKEN": true, "SECRET": true, "PASSWORD": true, "PASSWD": true, "PASS": true,
	"PW": true, "CREDENTIAL": true, "CREDENTIALS": true, "AUTH": true, "PAT": true, "JWT": true, "HEADERS": true, "AUTHORIZATION": true}

// Whether the name of a variable says its value is a secret, by its words split at underscores, such as OPENAI_API_KEY or DB_PASSWORD;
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

// A name of a parameter with its percent escapes read, as far as they read
func decoded(name string) string {
	if !strings.Contains(name, "%") {
		return name
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if name[i] == '%' && i+2 < len(name) {
			if r, ok := hex(name[i+1 : i+3]); ok {
				b.WriteByte(r)
				i += 2
				continue
			}
		}
		b.WriteByte(name[i])
	}
	return b.String()
}

// Byte two hex digits stand for
func hex(digits string) (byte, bool) {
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

// Whether a word after Bearer or Basic reads as a credential rather than a word of a sentence: it holds a digit or a mark of its own, or is
// longer than words are
func credentialWord(word string) bool {
	return len(word) >= 20 || strings.ContainsAny(word, "0123456789._~+/=-")
}
