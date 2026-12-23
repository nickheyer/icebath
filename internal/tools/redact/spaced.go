package redact

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Spaced config assignment redaction ("key = value") for INI and TOML files.
// Because source code uses identical spacing around '=', spaced values mask only when shaped like config:
// a quoted literal under a secret key, or an unquoted line-ending opaque value that is not a code expression.

const (
	// Spaced '=' separator requiring whitespace on at least one side (excludes ==, =>, =~).
	spacedSep = `(?:(?>[ \t]+)=(?![=>~])(?>[ \t]*)|=(?![=>~])(?>[ \t]+))`
	// Quoted value ending a statement before whitespace and ;, ,, #, //, or EOL.
	spacedQuoted = `(?<q>['"])(?<qv>(?>(?:\\.|(?!\k<q>)[^\\\n])+))\k<q>(?=(?>[ \t]*)(?:[;,#]|//|\r?$))`
	// Unquoted value running to EOL or an INI inline comment (rejects multi-word expressions like "a or b").
	spacedBare = `(?<uv>(?>[^` + strs.SpaceClass + `'"]+))(?=(?:(?>[ \t]+)[#;](?>[^\n]*))?(?>[ \t]*)\r?$)`
	// Single space allowed inside "api key".
	apiKeySpace = `(?<=[Aa][Pp][Ii]) (?=[Kk][Ee][Yy])`
	// Separator plus quoted or unquoted value.
	spacedValue = spacedSep + `(?:` + spacedQuoted + `|` + spacedBare + `)`
)

var (
	// Fast gate checking for whitespace adjacent to '='.
	spacedEq = compiled(`[ \t]=|=[ \t]`)
	// Dotted config key anywhere on a line (e.g., db.password = "x"), using atomic quantifiers for linear scans.
	spacedDotted = compiled2(`(?<![A-Za-z0-9_.\-])(?!(?<=[Aa][Pp][Ii] )[Kk][Ee][Yy])`+
		`(?<key>(?<name>(?>(?:[A-Za-z0-9_\-]|`+apiKeySpace+`)*)\.(?>(?:[A-Za-z0-9_.\-]|`+apiKeySpace+`)*)))`+spacedValue, regexp2.Multiline)
	// Line-anchored bare key with optional line gutter or "export" prefix (e.g., password = "x").
	spacedAnchored = compiled2(`(?<key>^[ \t]*`+gutter+`(?:export[ \t]+)?(?<name>(?>(?:[A-Za-z0-9_.\-]|`+apiKeySpace+
		`)+)))`+spacedValue, regexp2.IgnoreCase|regexp2.Multiline)
	// Code identifier or dotted attribute path (e.g., AUTH_TOKEN_ENV, self.x).
	identifierPath = compiled(`\A[A-Za-z_$][` + pyWord + `$]*(?:\.[A-Za-z_$][` + pyWord + `$]*)*\z`)
)

// Language literal keywords that are never config secrets.
var codeKeywords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"none": true, "null": true, "true": true, "false": true, "nil": true, "undefined": true}
})

// spaced masks spaced config assignment values (dotted keys first, then line-anchored bare keys), preserving keys and quotes.
func spaced(text string, with func(string) string) string {
	if !spacedEq().MatchString(text) {
		return text
	}
	text = sub(spacedDotted(), text, spacedMask(text, with, true))
	return sub(spacedAnchored(), text, spacedMask(text, with, false))
}

// spacedMask returns a replacement callback that masks a spaced config assignment in src when key/value policy agrees.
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

// spacedKey reports whether name contains a config secret word in a valid position
// (bare keys allow only "api key" / "api.key", and dotted keys require a non-empty segment before/after the dot).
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
		return cfgSecretWord().MatchString(name)
	}
	first, last := strings.IndexByte(name, '.'), strings.LastIndexByte(name[:len(name)-1], '.')
	return first > 0 && cfgSecretWord().MatchString(name[first+1:]) || last > 0 && cfgSecretWord().MatchString(name[:last])
}

// codeExpression reports whether an unquoted value looks like source code rather than a config secret
// (calls, brackets, trailing semicolons, keywords, self-assignment, non-opaque values, or digitless/dotted identifiers).
func codeExpression(key, value string) bool {
	folded := cases.Fold().String(value)
	if strings.ContainsAny(value, "([{") || strings.HasSuffix(value, ";") || codeKeywords()[folded] {
		return true
	}
	if folded == cases.Fold().String(keyTail(key, true)) {
		return true
	}
	if !opaque(value) {
		return true
	}
	return identifierPath().MatchString(value) && (strings.Contains(value, ".") || !strings.ContainsFunc(value, strs.Digit))
}

// quotedSecret reports whether a quoted value looks like a config secret
// (credential-named keys accept any non-echoed literal, while weaker keys require a single opaque token).
func quotedSecret(key, value string) bool {
	name := strings.ReplaceAll(keyTail(key, false), "-", "_")
	if cases.Fold().String(value) == cases.Fold().String(name) {
		return false
	}
	return SecretField(name) || !strings.ContainsFunc(value, strs.Space) && opaque(value)
}

// keyTail returns the trailing identifier segment of key after the last non-word delimiter (optionally keeping '$').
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
