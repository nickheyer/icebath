package redact

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Config secrets written key = value. INI and TOML files align their values with blanks around =, as in password = "hunter2", which
// the adjacent key=value passes never match. The same spacing is how Python, JavaScript and Go source is written, and replies carry code,
// so the spaced form is masked only where its value has the shape of config: a quoted literal, blanks inside it included, under a key
// that names a credential, or an unquoted last word of its line that looks opaque and is no code expression. An INI password = hunter2,
// short, unquoted and shaped like an identifier, stays.

const (
	// The = of a spaced assignment, a blank on one side of it at least. ==, => and =~ are no assignment
	spacedSep = `(?:(?>[ \t]+)=(?![=>~])(?>[ \t]*)|=(?![=>~])(?>[ \t]+))`
	// A quoted value that ends its statement: blanks, then ;, ,, #, // or the end of the line
	spacedQuoted = `(?<q>['"])(?<qv>(?>(?:\\.|(?!\k<q>)[^\\\n])+))\k<q>(?=(?>[ \t]*)(?:[;,#]|//|\r?$))`
	// An unquoted value that ends its line, an INI comment allowed after it: auth = a or b is code
	spacedBare = `(?<uv>(?>[^` + strs.SpaceClass + `'"]+))(?=(?:(?>[ \t]+)[#;](?>[^\n]*))?(?>[ \t]*)\r?$)`
	// The one blank a key may hold, the space of api key
	apiKeySpace = `(?<=[Aa][Pp][Ii]) (?=[Kk][Ee][Yy])`
	// The separator and the value of a spaced assignment
	spacedValue = spacedSep + `(?:` + spacedQuoted + `|` + spacedBare + `)`
)

var (
	// Whether a text holds a blank next to an = at all
	spacedEq = regexp.MustCompile(`[ \t]=|=[ \t]`)
	// A dotted key anywhere, db.password = "x": one run of key characters that reaches the separator, so a long run is tried once. A key
	// starts at a run of key characters, and never at the key of a joined api key
	spacedDotted = regexp2.MustCompile(`(?<![A-Za-z0-9_.\-])(?!(?<=[Aa][Pp][Ii] )[Kk][Ee][Yy])`+
		`(?<key>(?<name>(?>(?:[A-Za-z0-9_\-]|`+apiKeySpace+`)*)\.(?>(?:[A-Za-z0-9_.\-]|`+apiKeySpace+`)*)))`+spacedValue, regexp2.Multiline)
	// A bare key at the start of a line, after a line number gutter or export: password = "x"
	spacedAnchored = regexp2.MustCompile(pyCase(`(?<key>^[ \t]*`+gutter+`(?:export[ \t]+)?(?<name>(?>(?:[A-Za-z0-9_.\-]|`+apiKeySpace+
		`)+)))`+spacedValue), regexp2.IgnoreCase|regexp2.Multiline)
	// A name or an attribute path of code: AUTH_TOKEN_ENV, self.x
	identifierPath = regexp.MustCompile(`\A[A-Za-z_$][` + pyWord + `$]*(?:\.[A-Za-z_$][` + pyWord + `$]*)*\z`)
)

// Values that are words of code, never a config secret
var codeKeywords = map[string]bool{"none": true, "null": true, "true": true, "false": true, "nil": true, "undefined": true}

// Text with the value of each spaced config assignment to a secret key masked with the mask given, dotted keys first, then bare keys at
// the start of a line. Only the value is replaced
func spaced(text string, with func(string) string) string {
	if !spacedEq.MatchString(text) {
		return text
	}
	text = sub(spacedDotted, text, spacedMask(text, with, true))
	return sub(spacedAnchored, text, spacedMask(text, with, false))
}

// What a spaced assignment of src becomes: its value masked when its key names a secret where the adjacent passes look for one, the
// value has the shape of config, and the assignment policy masks the pair
func spacedMask(src string, with func(string) string, dotted bool) func(m *regexp2.Match) string {
	return func(m *regexp2.Match) string {
		if name, _, _ := group(m, "name"); !spacedKey(name, dotted) {
			return m.String()
		}
		key, _, _ := group(m, "key")
		_, start, end := group(m, "qv")
		quoted := start >= 0
		if !quoted {
			_, start, end = group(m, "uv")
		}
		value := src[start:end]
		if quoted && !quotedSecret(key, value) || !quoted && codeExpression(key, value) {
			return m.String()
		}
		if !secretAssignment(key, value, true) {
			return m.String()
		}
		from, length := m.ByteRange()
		return src[from:start] + with(value) + src[end:from+length]
	}
}

// Whether a key names a secret where the adjacent config passes ask for one. A bare key holds no dot or blank but the one of api.key or
// api key, then holds a secret word; a dotted key holds one after a first part that is not empty, or before a later dot that is not its
// last character
func spacedKey(name string, dotted bool) bool {
	if !dotted {
		r := []rune(name)
		sep := -1
		for i, c := range r {
			if c != '.' && c != ' ' {
				continue
			}
			if sep >= 0 {
				return false
			}
			sep = i
		}
		if sep >= 0 && (!strings.EqualFold(string(r[max(sep-3, 0):sep]), "api") ||
			!strings.EqualFold(string(r[sep+1:min(sep+4, len(r))]), "key")) {
			return false
		}
		return cfgSecretWord.MatchString(name)
	}
	first, last := strings.IndexByte(name, '.'), strings.LastIndexByte(name[:len(name)-1], '.')
	return first > 0 && cfgSecretWord.MatchString(name[first+1:]) || last > 0 && cfgSecretWord.MatchString(name[:last])
}

// Whether an unquoted value is code rather than config: a call, a subscript or a literal ({), a statement's ;, a keyword such as None,
// the key's own last word (password = password), a value that does not look opaque, or a name or attribute path holding a dot or no
// digit (AUTH_TOKEN_ENV, self.x). An opaque value as long as an identifier still needs a digit to be masked, a1b2c3d4e5f6a7b8c9d0
func codeExpression(key, value string) bool {
	folded := cases.Fold().String(value)
	if strings.ContainsAny(value, "([{") || strings.HasSuffix(value, ";") || codeKeywords[folded] {
		return true
	}
	if folded == cases.Fold().String(keyTail(key, true)) {
		return true
	}
	if !opaque(value) {
		return true
	}
	return identifierPath.MatchString(value) && (strings.Contains(value, ".") || !strings.ContainsFunc(value, strs.Digit))
}

// Whether a quoted value is a config secret: any literal but the key's own name under a key that names a credential (db_password,
// api.token); under a key that only mentions one (auth_type = "oauth", no_token_msg = "..."), a single token that looks opaque, as such
// keys hold labels and messages in code
func quotedSecret(key, value string) bool {
	name := strings.ReplaceAll(keyTail(key, false), "-", "_")
	if cases.Fold().String(value) == cases.Fold().String(name) {
		return false
	}
	return SecretField(name) || !strings.ContainsFunc(value, strs.Space) && opaque(value)
}

// The last word of a key: what follows its last character that is neither a word character, a - nor, with dollar, a $
func keyTail(key string, dollar bool) string {
	i := strings.LastIndexFunc(key, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '-' || dollar && r == '$')
	})
	if i < 0 {
		return key
	}
	_, size := utf8.DecodeRuneInString(key[i:])
	return key[i+size:]
}
