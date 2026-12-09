package redact

import (
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Credential stores whose lines have no KEY=value shape the assignment passes read: .netrc (machine h login u password X), .pgpass
// (host:port:db:user:X), .npmrc (//registry/:_authToken=X) and the INI stores .pypirc, ~/.aws/credentials and ~/.aws/config
// (password = X). A store holds a secret whatever it looks like, a weak human password too, so these passes run only on text the caller
// classed as secret-bearing, and mask the value whatever its shape. A .git-credentials line needs no pass of its own: the user info of its
// address is masked on every read. The file also holds the grammar of a rendered line that every anchored pass of the package shares

const (
	// Words of a config key that names a secret
	secretCfgNames = `(?:api[ _.\-]?key|token|secret|passwd|password|credential|auth)`
	// Line number a rendering puts before a line: 5| of a file read, 6: of grep -n, 7- of a grep context line, and the right aligned number
	// and tab of cat -n or nl. A caller puts the one leading [ \t]* in front of it: a second run of blanks around the optional gutter made
	// the anchored passes quadratic on long indented lines
	gutter = `(?:[0-9]+(?:[|:\-]|\t)[ \t]*)?`
)

// Words that open a netrc line or take the next token as their value. default only opens a line
var netrcKeywords = map[string]bool{"machine": true, "login": true, "password": true, "account": true, "port": true}

var (
	// An INI [section] header line. A section name never starts with a blank, so a shell test such as [ -f x ] is no header
	iniSection = regexp2.MustCompile(`^[ \t]*`+gutter+`\[[^\[\]`+strs.SpaceClass+`][^\[\]\r\n]*\](?>[ \t]*)$`, regexp2.Multiline)
	// The key of an AWS credential_process line with its = and the blanks around it: the line names the helper command that fetches the
	// credential, not the credential
	awsProcessKey = regexp2.MustCompile(`^[ \t]*`+gutter+`credential_process(?>[ \t]*)=(?>[ \t]*)`, regexp2.Multiline)
	// A netrc line from a line opener on: keyword and value pairs, several machine entries possibly sharing the line
	netrcLine = regexp2.MustCompile(`^(?<lead>[ \t]*`+gutter+`)(?<line>(?:machine|default|login|account|port|password)(?![`+pyWord+
		`])[^\r\n]*)`, regexp2.Multiline)
	// A netrc token, honouring a backslash escape as netrc parsers read one: a quoted token runs to its closing quote past an escaped
	// quote ("a\"b c"), or to the end of the line when it has none, and a bare token runs past an escaped blank (a\ b). A lone backslash at
	// the end of the line stays in its token
	netrcToken = regexp2.MustCompile(`"(?:\\.|[^"\\\r\n])*"?|(?:\\.|`+notBlank+`)+`, regexp2.None)
	// A .pgpass line: host and port never hold = or #, a database or user name may (app:build#bot, a=b). The value runs from the fourth
	// colon to the end of the line
	pgpassLine = regexp2.MustCompile(`^(?<key>[ \t]*`+gutter+`(?:[^:=#`+strs.SpaceClass+`]*:){2}(?:[^:`+strs.SpaceClass+`]*:){2})`+
		`(?<value>`+notBlank+`[^\r\n]*)`, regexp2.Multiline)
	// An .npmrc credential. npm expands ${NAME} and ${NAME?} here, so a value that is that reference alone, quoted or not, names a variable
	// and is kept; any other value runs to the end of the line, as npm keeps inner blanks
	npmrcAuth = regexp2.MustCompile(`(?<key>:_(?:authToken|auth|password)[ \t]*=[ \t]*)(?!"?\$\{[`+pyWord+`]+\??\}"?[ \t\r]*$)`+
		`(?<value>`+notBlank+`(?:[^\r\n]*`+notBlank+`)?)`, regexp2.Multiline)
	// The store lines masked after the netrc pass, in this order
	storeShapes = []*regexp2.Regexp{pgpassLine, npmrcAuth}
	// INI key = value of a store with = alone as the separator
	iniSpaced = iniAssign(`=`)
	// INI key = value of a store below a [section] header, where configparser takes : as a separator beside =. Without a header, a YAML
	// key: value is the business of the assignment passes, which keep a docs sample readable
	iniColon = iniAssign(`[=:]`)
)

// INI key and value of a store, with separator between them. The value runs to the end of the line, as configparser keeps inner blanks.
// The key run is atomic and the secret word of the key is looked for after the match, since a run around the names backtracked
// quadratically on a long line of keywords with no separator; api key with one space is the only key that holds a blank. A key glued to
// its separator and value (password=x) is taken only when the value holds an inner blank followed by something other than #
// (password=correct horse x): the anchored assignment pass masks the rest
func iniAssign(separator string) *regexp2.Regexp {
	return regexp2.MustCompile(pyCase(`(?<key>^[ \t]*`+gutter+`(?<name>(?>[A-Za-z0-9_.\-]*)(?>(?:(?<=api) (?=key)(?>[A-Za-z0-9_.\-]*))?))`+
		`(?:(?>[ \t]+)`+separator+`(?>[ \t]*)|`+separator+`(?>[ \t]+)|`+separator+`(?=`+notBlank+`+[ \t]+[^#`+strs.SpaceClass+`])))`+
		`(?<value>`+notBlank+`(?:[^\r\n]*`+notBlank+`)?)`), regexp2.IgnoreCase|regexp2.Multiline)
}

// Byte spans of the credential_process = keys that follow the first INI [section] header of the text. The exemption belongs to the AWS
// store: a key of that name in a .env, a shell startup file or a config.yaml, or one with no header above it, keeps the assignment gate
func awsProcessKeys(text string) [][2]int {
	if !strings.Contains(text, "credential_process") {
		return nil
	}
	header, _ := iniSection.FindStringMatch(text)
	if header == nil {
		return nil
	}
	start, length := header.ByteRange()
	var spans [][2]int
	for m, _ := awsProcessKey.FindStringMatchStartingAt(text, start+length); m != nil; m, _ = awsProcessKey.FindNextMatch(m) {
		at, n := m.ByteRange()
		spans = append(spans, [2]int{at, at + n})
	}
	return spans
}

// Text with fn applied to what lies between the byte spans, the spans kept as they are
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

// fn applied to a part of the text. A part that follows a span starts in the middle of a line, so it goes in behind a NUL, which no line
// anchored pass takes for the start of a line, and comes out without it
func between(part string, afterSpan bool, fn func(string) string) string {
	if !afterSpan {
		return fn(part)
	}
	return strings.TrimPrefix(fn("\x00"+part), "\x00")
}

// Text with the value of every credential store line masked by with. The INI pass goes first, as the netrc scan would mask only the
// first word of password =a b, and it leaves the credential_process = keys of an AWS store to the caller; an INI value is masked when the
// key holds a secret word and the assignment gate agrees. A .pgpass or .npmrc value that an earlier pass masked is kept
func storeLines(text string, with func(string) string) string {
	ini := iniSpaced
	if found, _ := iniSection.MatchString(text); found {
		ini = iniColon
	}
	text = outside(text, awsProcessKeys(text), func(part string) string {
		return sub(ini, part, func(m *regexp2.Match) string {
			key, _, _ := group(m, "key")
			name, _, _ := group(m, "name")
			value, _, _ := group(m, "value")
			if !cfgSecretWord.MatchString(name) || !secretAssignment(key, value, true) {
				return m.String()
			}
			return key + with(value)
		})
	})
	text = sub(netrcLine, text, func(m *regexp2.Match) string {
		lead, _, _ := group(m, "lead")
		line, _, _ := group(m, "line")
		return lead + netrcValues(line, with)
	})
	for _, shape := range storeShapes {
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

// A netrc line with its secret tokens masked by with. The token after a keyword is its value, so login password password X masks X; a
// token after any password token that is no keyword is masked too, as login password X is ambiguous and fails closed. A secret that is
// only = or : (an INI password = x line, which the INI pass handles) is kept, as is one that an earlier pass masked; :x is a password
func netrcValues(line string, with func(string) string) string {
	var b strings.Builder
	pos := 0
	keyword, prev := "", ""
	each(netrcToken, line, func(m *regexp2.Match) bool {
		start, length := m.ByteRange()
		value := line[start : start+length]
		secret := keyword == "password" || prev == "password" && !netrcKeywords[value]
		if bare := strings.TrimLeft(value, "=:"); secret && bare != "" && bare != "***" && !strings.HasPrefix(bare, "«redacted") {
			b.WriteString(line[pos:start])
			b.WriteString(with(value))
			pos = start + length
		}
		switch {
		case keyword != "":
			keyword = ""
		case netrcKeywords[value]:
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
