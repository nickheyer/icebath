package redact

import (
	"regexp"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Value of a secret flag: a double quoted value honouring backslash escapes, a single quoted one honouring the shell's '\'' splice,
	// each up to 512 characters and taken whole; an unterminated or longer quote runs to the end of its line; else a run of non blanks
	flagValueExpr = `"(?>(?:\\[\s\S]|[^"\\]){1,512})"|'(?>(?:'\\''|[^']){1,512})'|["'](?>[^\n]*)|` + notBlank + `+`
	// Names of flags whose value is a credential
	flagNames = `(?:password|passwd|passphrase|pass|token|api[-_]?key|apikey|client[-_]?secret|access[-_]?key|account[-_]?key` +
		`|auth[-_]?token|session[-_]?token|secret|bearer|credential)s?`
	// A quoted item of an argument list that is a value: not the next flag, never blank
	argvValueExpr = `"(?!-)(?>(?:\\.|[^"\\` + strs.SpaceClass + `]){1,512})"|'(?!-)(?>(?:\\.|[^'\\` + strs.SpaceClass + `]){1,512})'`
)

var (
	// --password=value, --token value, -token value. A single dash right after a closer is code, (\d+)-token or ${n}-token; a double dash
	// stays a flag there
	cliFlag = regexp2.MustCompile(pyCase(`(?<flag>(?:(?<![`+pyWord+`-])--|(?<![`+pyWord+`\-)}\]])-)`+flagNames+`)`+
		`(?<sep>`+blank+`*=|`+blank+`+)(?<value>`+flagValueExpr+`)`), regexp2.IgnoreCase)
	// The password a container login takes with -p, which everywhere else is a port or a path
	cliLogin = regexp2.MustCompile(`(?<flag>(?<![`+pyWord+`])(?:docker|podman|nerdctl)`+blank+`+login(?![`+pyWord+`])[^\n;|&]*?`+blank+`-p`+
		blank+`*)(?<value>`+flagValueExpr+`)`, regexp2.None)
	// The same flags as quoted items of an argument list, ['cmd', '-token', 'x'] or ["docker", "login", "-p", "x"]; a value followed by
	// a colon is a key of a mapping
	cliArgv = regexp2.MustCompile(pyCase(`(?<flag>(?<q>['"])(?:--?`+flagNames+`|(?:docker|podman|nerdctl)\k<q>`+blank+`*,`+blank+`*\k<q>login\k<q>`+
		`[^\n\])]*?\k<q>-p)\k<q>)(?<sep>`+blank+`*,`+blank+`*)(?<value>`+argvValueExpr+`)(?!`+blank+`*:)`), regexp2.IgnoreCase)
	// Whether a text holds anything a flag pass may match, a dash and a letter
	cliFlagGate = regexp.MustCompile(`-{1,2}[A-Za-z]`)
	// Whether a text holds what a container login match starts with
	cliLoginGate = regexp.MustCompile(pyCase(`(?i)(?:docker|podman|nerdctl)[` + strs.SpaceClass + `]+login`))
	// Output of an earlier pass, which masking again would erase the kind it shows: ***, «redacted:ghp_…», «redacted-secret», [REDACTED
	maskMarker = regexp2.MustCompile(`\A(?:\*{3}|«redacted(?::[^»`+strs.SpaceClass+`]*|-secret)»|\[REDACTED(?: PRIVATE KEY\])?)\z`, regexp2.None)
	// A word after a space separated flag that is not the credential: a metavar (TOKEN, db_name, stringArray), a short prose word, the next
	// flag or a bracket, a sub-option spec (id=npmrc), or a docs sample (sk-or-v1-xxx)
	flagMetavar = regexp2.MustCompile(`\A(?:(?:[A-Z][A-Z_]*|[a-z]{1,8}|[a-z]{1,8}_[a-z]{1,8}|[a-z]{1,8}[A-Z][a-z]{1,8})[\]).,:;]*`+
		`|[-\[(<].*|[a-z][`+pyWord+`-]*=.*|`+notBlank+`*(?:x{3}|X{3}|\.\.\.))\z`, regexp2.None)
)

// Kinds of match a flag value is masked in, which decide what is kept as written
const (
	flagOption = iota // --name value or --name=value
	flagArgv          // a quoted item of an argument list
	flagOther         // a container login password or a key of a connection string
)

// Credentials written as command line flags, container login passwords, quoted argument list items and connection string keys, each
// value masked with the mask given and its flag kept, so the reader still knows what was passed
func cliSecrets(text string, with func(string) string) string {
	if strings.ContainsAny(text, "= ") {
		if cliFlagGate.MatchString(text) {
			src := text
			text = sub(cliFlag, text, func(m *regexp2.Match) string { return flagMasked(src, m, flagOption, with) })
		}
		if cliLoginGate.MatchString(text) {
			src := text
			text = sub(cliLogin, text, func(m *regexp2.Match) string { return flagMasked(src, m, flagOther, with) })
		}
	}
	if strings.Contains(text, ",") && cliFlagGate.MatchString(text) {
		src := text
		text = sub(cliArgv, text, func(m *regexp2.Match) string { return flagMasked(src, m, flagArgv, with) })
	}
	if hit(connGate, text) {
		src := text
		text = sub(connKey, text, func(m *regexp2.Match) string { return flagMasked(src, m, flagOther, with) })
	}
	return text
}

// The match with the value of its flag or key masked and the flag and the rest kept. Kept as written: an empty value, one an earlier pass
// masked, a reference to a variable or a template ($DB_PASS, ${TOKEN}, <token>, {pw}, %PW%), a number (--token 60 is a timeout), and for
// flags a word after a space that is not the credential, or a path a flag that is not a password flag names
func flagMasked(src string, m *regexp2.Match, kind int, with func(string) string) string {
	value := named(m, "value")
	stripped := strings.Trim(value, `'"`)
	if stripped == "" || marked(src, m, strings.TrimFunc(stripped, strs.Space)) {
		return m.String()
	}
	if strings.ContainsAny(stripped[:1], "$<{%") {
		return m.String()
	}
	if strs.Digits(stripped) {
		return m.String()
	}
	if kind == flagOption || kind == flagArgv {
		word := value
		if kind == flagArgv {
			word = stripped
		}
		if !strings.Contains(named(m, "sep"), "=") && flagSample(word) {
			return m.String()
		}
		if flagPath(named(m, "flag"), stripped) {
			return m.String()
		}
	}
	from, length := m.ByteRange()
	start, end := reach(m.GroupByName("value"))
	return src[from:start] + with(stripped) + src[end:from+length]
}

// Whether a value is the output of an earlier pass; an unquoted [REDACTED PRIVATE KEY] is cut at its space, so the text after the value
// decides it
func marked(src string, m *regexp2.Match, value string) bool {
	if value == "[REDACTED" {
		_, end := reach(m.GroupByName("value"))
		return strings.HasPrefix(src[end:], " PRIVATE KEY]")
	}
	return hit(maskMarker, value)
}

// Whether an unquoted word after a space separated flag is a metavar, a sample or a word rather than the credential
func flagSample(word string) bool {
	return word != "" && word[0] != '\'' && word[0] != '"' && hit(flagMetavar, word)
}

// Whether a flag that is not a password flag names a file, ~/.config/gcloud/creds.json, as the env passes keep a path: only while no
// segment of it looks opaque
func flagPath(flag, value string) bool {
	if passwordKeyword.MatchString(flag) {
		return false
	}
	if !strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "~") && !strings.HasPrefix(value, "./") && !strings.HasPrefix(value, "../") {
		return false
	}
	for segment := range strings.SplitSeq(value, "/") {
		if opaqueSegment(segment) {
			return false
		}
	}
	return true
}
