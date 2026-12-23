package redact

import (
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Credential store redaction for non-KEY=value formats: .netrc, .pgpass, .npmrc, and INI stores
// (.pypirc, ~/.aws/credentials, ~/.aws/config). Runs only on inputs marked secret-bearing,
// masking weak passwords regardless of value shape. (.git-credentials is handled by URL userinfo passes.)
// Also defines shared config keywords and line-gutter patterns.

const (
	// Config key keywords indicating a secret.
	secretCfgNames = `(?:api[ _.\-]?key|token|secret|passwd|password|credential|auth)`
	// Rendered line-number gutter (e.g., "5|", "6:", "7-", or right-aligned number + tab).
	// Callers prepend a single [ \t]* to prevent quadratic backtracking on indented lines.
	gutter = `(?:[0-9]+(?:[|:\-]|\t)[ \t]*)?`
)

// Netrc keywords taking a following value token ("default" only opens an entry).
var netrcKeywords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"machine": true, "login": true, "password": true, "account": true, "port": true}
})

var (
	// INI [section] header line (disallows leading whitespace inside brackets so shell tests like [ -f x ] do not match).
	iniSection = compiled2(`^[ \t]*`+gutter+`\[[^\[\]`+strs.SpaceClass+`][^\[\]\r\n]*\](?>[ \t]*)$`, regexp2.Multiline)
	// AWS credential_process key prefix preserved so helper command arguments remain readable.
	awsProcessKey = compiled2(`^[ \t]*`+gutter+`credential_process(?>[ \t]*)=(?>[ \t]*)`, regexp2.Multiline)
	// Netrc line starting at a line opener keyword (may contain multiple machine entries).
	netrcLine = compiled2(`^(?<lead>[ \t]*`+gutter+`)(?<line>(?:machine|default|login|account|port|password)(?![`+pyWord+
		`])[^\r\n]*)`, regexp2.Multiline)
	// Netrc token supporting double-quoted strings with escapes and unquoted tokens with escaped spaces.
	netrcToken = compiled2(`"(?:\\.|[^"\\\r\n])*"?|(?:\\.|`+notBlank+`)+`, regexp2.None)
	// .pgpass line (host:port:db:user:password), where db and user allow '=' and '#' while host and port do not.
	pgpassLine = compiled2(`^(?<key>[ \t]*`+gutter+`(?:[^:=#`+strs.SpaceClass+`]*:){2}(?:[^:`+strs.SpaceClass+`]*:){2})`+
		`(?<value>`+notBlank+`[^\r\n]*)`, regexp2.Multiline)
	// .npmrc credential line, preserving standalone ${NAME} and ${NAME?} variable references.
	npmrcAuth = compiled2(`(?<key>:_(?:authToken|auth|password)[ \t]*=[ \t]*)(?!"?\$\{[`+pyWord+`]+\??\}"?[ \t\r]*$)`+
		`(?<value>`+notBlank+`(?:[^\r\n]*`+notBlank+`)?)`, regexp2.Multiline)
	// Store INI assignment using '=' only.
	iniSpaced = sync.OnceValue(func() *regexp2.Regexp { return iniAssign(`=`) })
	// Store INI assignment under a [section] header, allowing both '=' and ':'.
	iniColon = sync.OnceValue(func() *regexp2.Regexp { return iniAssign(`[=:]`) })
)

// iniAssign compiles an INI key/value pattern using atomic key runs for linear matching.
// Allows "api key" with one space and matches unspaced "password=a b" only when it has non-comment interior whitespace.
func iniAssign(separator string) *regexp2.Regexp {
	return compile2(`(?<key>^[ \t]*`+gutter+`(?<name>(?>[A-Za-z0-9_.\-]*)(?>(?:(?<=api) (?=key)(?>[A-Za-z0-9_.\-]*))?))`+
		`(?:(?>[ \t]+)`+separator+`(?>[ \t]*)|`+separator+`(?>[ \t]+)|`+separator+`(?=`+notBlank+`+[ \t]+[^#`+strs.SpaceClass+`])))`+
		`(?<value>`+notBlank+`(?:[^\r\n]*`+notBlank+`)?)`, regexp2.IgnoreCase|regexp2.Multiline)
}

// awsProcessKeys returns byte spans of "credential_process =" keys following the first INI [section] header.
// Files without an INI section header (e.g., .env or config.yaml) are not exempted.
func awsProcessKeys(text string) [][2]int {
	if !strings.Contains(text, "credential_process") {
		return nil
	}
	header, _ := iniSection().FindStringMatch(text)
	if header == nil {
		return nil
	}
	start, length := header.ByteRange()
	var spans [][2]int
	processKey := awsProcessKey()
	for m, _ := processKey.FindStringMatchStartingAt(text, start+length); m != nil; m, _ = processKey.FindNextMatch(m) {
		at, n := m.ByteRange()
		spans = append(spans, [2]int{at, at + n})
	}
	return spans
}

// outside applies fn to all regions between spans while preserving the spans verbatim.
func outside(text string, spans [][2]int, fn func(string) string) string {
	if len(spans) == 0 {
		return fn(text)
	}
	var b strings.Builder
	pos := 0
	for _, span := range spans {
		b.WriteString(between(text[pos:span[0]], pos > 0, fn))
		b.WriteString(text[span[0]:span[1]])
		pos = span[1]
	}
	b.WriteString(between(text[pos:], pos > 0, fn))
	return b.String()
}

// between applies fn to part, prepending a NUL byte when afterSpan is true so line-anchored rules do not treat mid-line splits as BOL.
func between(part string, afterSpan bool, fn func(string) string) string {
	if !afterSpan {
		return fn(part)
	}
	return strings.TrimPrefix(fn("\x00"+part), "\x00")
}

// storeLines masks INI store, .netrc, .pgpass, and .npmrc credentials using with, preserving AWS credential_process = keys.
func storeLines(text string, with func(string) string) string {
	ini := iniSpaced
	if found, _ := iniSection().MatchString(text); found {
		ini = iniColon
	}
	text = outside(text, awsProcessKeys(text), func(part string) string {
		return sub(ini(), part, func(m *regexp2.Match) string {
			key, _, _ := group(m, "key")
			name, _, _ := group(m, "name")
			value, _, _ := group(m, "value")
			if !cfgSecretWord().MatchString(name) || !secretAssignment(key, value, true) {
				return m.String()
			}
			return key + with(value)
		})
	})
	text = sub(netrcLine(), text, func(m *regexp2.Match) string {
		lead, _, _ := group(m, "lead")
		line, _, _ := group(m, "line")
		return lead + netrcValues(line, with)
	})
	// Store patterns applied after the netrc pass.
	for _, shape := range []*regexp2.Regexp{pgpassLine(), npmrcAuth()} {
		text = sub(shape, text, func(m *regexp2.Match) string {
			value, _, _ := group(m, "value")
			if value == "***" || strings.HasPrefix(value, "«redacted") {
				return m.String()
			}
			key, _, _ := group(m, "key")
			return key + with(value)
		})
	}
	return text
}

// netrcValues masks password values in a netrc line using with, failing closed on ambiguous tokens after "password".
func netrcValues(line string, with func(string) string) string {
	var b strings.Builder
	pos := 0
	keyword, prev := "", ""
	each(netrcToken(), line, func(m *regexp2.Match) bool {
		start, length := m.ByteRange()
		value := line[start : start+length]
		secret := keyword == "password" || prev == "password" && !netrcKeywords()[value]
		if bare := strings.TrimLeft(value, "=:"); secret && bare != "" && bare != "***" && !strings.HasPrefix(bare, "«redacted") {
			b.WriteString(line[pos:start])
			b.WriteString(with(value))
			pos = start + length
		}
		switch {
		case keyword != "":
			keyword = ""
		case netrcKeywords()[value]:
			keyword = value
		}
		prev = value
		return true
	})
	if pos == 0 {
		return line
	}
	b.WriteString(line[pos:])
	return b.String()
}
