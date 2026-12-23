package redact

import (
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Secret CLI flag value: double-quoted (honoring escapes), single-quoted (honoring '\'' splices) up to 512 chars,
	// unterminated quote to end of line, or unquoted non-whitespace token.
	flagValueExpr = `"(?>(?:\\[\s\S]|[^"\\]){1,512})"|'(?>(?:'\\''|[^']){1,512})'|["'](?>[^\n]*)|` + notBlank + `+`
	// CLI flag names indicating credential values.
	flagNames = `(?:password|passwd|passphrase|pass|token|api[-_]?key|apikey|client[-_]?secret|access[-_]?key|account[-_]?key` +
		`|auth[-_]?token|session[-_]?token|secret|bearer|credential)s?`
	// Quoted argument-list item representing a flag value (non-flag, non-blank).
	argvValueExpr = `"(?!-)(?>(?:\\.|[^"\\` + strs.SpaceClass + `]){1,512})"|'(?!-)(?>(?:\\.|[^'\\` + strs.SpaceClass + `]){1,512})'`
	// Expression of cliFlag, which the built-in pattern list shows without compiling it.
	cliFlagExpr = `(?<flag>(?:(?<![` + pyWord + `-])--|(?<![` + pyWord + `\-)}\]])-)` + flagNames + `)` +
		`(?<sep>` + blank + `*=|` + blank + `+)(?<value>` + flagValueExpr + `)`
	// Expression of cliLogin, which the built-in pattern list shows without compiling it.
	cliLoginExpr = `(?<flag>(?<![` + pyWord + `])(?:docker|podman|nerdctl)` + blank + `+login(?![` + pyWord + `])[^\n;|&]*?` +
		blank + `-p` + blank + `*)(?<value>` + flagValueExpr + `)`
)

var (
	// --password=value, --token value, -token value. Single dashes right after closing delimiters (e.g., (\d+)-token) are treated as code.
	cliFlag = compiled2(cliFlagExpr, regexp2.IgnoreCase)
	// Password passed to container registry login via -p (which otherwise denotes a port or path).
	cliLogin = compiled2(cliLoginExpr, regexp2.None)
	// Same flags represented as quoted argument-list items (e.g., ['cmd', '-token', 'x']), ignoring mapping keys followed by ':'.
	cliArgv = compiled2(`(?<flag>(?<q>['"])(?:--?`+flagNames+`|(?:docker|podman|nerdctl)\k<q>`+blank+`*,`+blank+`*\k<q>login\k<q>`+
		`[^\n\])]*?\k<q>-p)\k<q>)(?<sep>`+blank+`*,`+blank+`*)(?<value>`+argvValueExpr+`)(?!`+blank+`*:)`, regexp2.IgnoreCase)
	// Gate regex checking for any dash-prefixed flag name.
	cliFlagGate = compiled(`-{1,2}[A-Za-z]`)
	// Gate regex checking for a container registry login command.
	cliLoginGate = compiled(`(?i)(?:docker|podman|nerdctl)[` + strs.SpaceClass + `]+login`)
	// Prior redaction markers (***, «redacted:ghp_...», «redacted-secret», [REDACTED], [REDACTED PRIVATE KEY]) preserved against re-masking.
	maskMarker = compiled2(`\A(?:\*{3}|«redacted(?::[^»`+strs.SpaceClass+`]*|-secret)»|\[REDACTED(?: PRIVATE KEY\])?)\z`, regexp2.None)
	// Non-credential token after a space-separated flag: metavar (TOKEN, db_name, stringArray), short prose word, next flag, sub-option, or sample.
	flagMetavar = compiled2(`\A(?:(?:[A-Z][A-Z_]*|[a-z]{1,8}|[a-z]{1,8}_[a-z]{1,8}|[a-z]{1,8}[A-Z][a-z]{1,8})[\]).,:;]*`+
		`|[-\[(<].*|[a-z][`+pyWord+`-]*=.*|`+notBlank+`*(?:x{3}|X{3}|\.\.\.))\z`, regexp2.None)
)

// Match contexts controlling exemption checks during flag redaction.
const (
	flagOption = iota // --name value or --name=value
	flagArgv          // quoted item in an argument list
	flagOther         // container login password or connection-string key
)

// cliSecrets masks credentials in CLI flags, container login passwords, quoted argv items, and Azure connection-string keys,
// preserving the flag names.
func cliSecrets(text string, with func(string) string) string {
	if strings.ContainsAny(text, "= ") {
		if cliFlagGate().MatchString(text) {
			src := text
			text = sub(cliFlag(), text, func(m *regexp2.Match) string { return flagMasked(src, m, flagOption, with) })
		}
		if cliLoginGate().MatchString(text) {
			src := text
			text = sub(cliLogin(), text, func(m *regexp2.Match) string { return flagMasked(src, m, flagOther, with) })
		}
	}
	if strings.Contains(text, ",") && cliFlagGate().MatchString(text) {
		src := text
		text = sub(cliArgv(), text, func(m *regexp2.Match) string { return flagMasked(src, m, flagArgv, with) })
	}
	if hit(connGate(), text) {
		src := text
		text = sub(connKey(), text, func(m *regexp2.Match) string { return flagMasked(src, m, flagOther, with) })
	}
	return text
}

// flagMasked masks a matched flag or key value while preserving empty values, prior redaction markers,
// env/template references, numeric arguments, space-separated metavars, and non-opaque file paths.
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

// marked reports whether value is an existing redaction marker, checking ahead for split "[REDACTED PRIVATE KEY]".
func marked(src string, m *regexp2.Match, value string) bool {
	if value == "[REDACTED" {
		_, end := reach(m.GroupByName("value"))
		return strings.HasPrefix(src[end:], " PRIVATE KEY]")
	}
	return hit(maskMarker(), value)
}

// flagSample reports whether an unquoted word after a space-separated flag is a metavar, sample, or prose word.
func flagSample(word string) bool {
	return word != "" && word[0] != '\'' && word[0] != '"' && hit(flagMetavar(), word)
}

// flagPath reports whether a non-password flag value is a file path without opaque secret-like segments.
func flagPath(flag, value string) bool {
	if passwordKeyword().MatchString(flag) {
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
