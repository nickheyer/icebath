package redact

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Shared key/value policy for assignment redaction: determines which key names indicate secrets
// and which values represent credentials rather than config literals, paths, references, or placeholders.

// Python \w character class (Unicode letters, digits, and underscore).
const pyWord = `\p{L}\p{N}_`

// Shell variable reference ($NAME or ${NAME...}).
const shellVarRef = `\$(?:\{[A-Za-z_][` + pyWord + `]*[^}]*\}|[A-Za-z_][` + pyWord + `]*)`

var (
	// Secret keywords matched at word boundaries within a key name.
	keyKeyword = compiled(`(?i)(?:api|auth|access|refresh|session|secret)[ _.\\-]?(?:key|token)` +
		`|token|secret|passwd|password|pass|pw|credential|auth|key`)
	// Strong secret keywords that mask values regardless of value shape (excludes bare "token" and "key",
	// which commonly name model limits, tensors, or cache keys).
	strongKeyword = compiled(`(?i)(?:api|auth|access|refresh|session|id|bearer)[ _.\\-]?(?:key|token)|key[ _.\\-]?material` +
		`|secret|passwd|password|pass|pw|credential|auth|bearer`)
	// Password keywords that mask any literal value, including paths or variable references.
	passwordKeyword = compiled(`(?i)passwd|password|pass|pw`)
	// Password keywords matched at word end regardless of prefix (matches dbpassword, excludes passwordless).
	passwordWord = compiled(`(?i)passwd|password`)
	// Code expressions that look up an env var rather than holding a literal (os.getenv, process.env, $ENV{...}).
	envLookup = compiled(`^(?:os\.(?:getenv|environ)|process\.env|\$ENV\{)`)
	// Variable reference, command substitution start, home path, or absolute path (allows trailing newline).
	pathOrVar   = compiled(`^(?:` + shellVarRef + `|\$\(|~|/)(?:[` + pyWord + `./:-]|` + shellVarRef + `)*\n?\z`)
	hexText     = compiled(`^[A-Fa-f0-9]+$`)
	opaqueToken = compiled(`^[A-Za-z0-9_./+=-]+$`)
	// Placeholder or boolean/default literal under a qualified key (e.g., <your key>, true, default).
	configSample = compiled(`(?i)^(?:<[a-z]+(?:[ _-][a-z]+)+>|<(?:key|token|secret|password|value)>|true|false|yes|no|null|none|default)$`)
)

// Configuration literals preserved regardless of key name (e.g., redact_secrets: true).
var configLiterals = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"true": true, "false": true, "yes": true, "no": true, "on": true, "off": true, "null": true, "none": true}
})

// Qualifier words preceding "key" that indicate a credential key (e.g., aws_secret_access_key, signing_key, privateKey).
var keyQualifiers = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"secret": true, "private": true, "signing": true, "encryption": true, "encrypt": true, "master": true,
		"hmac": true, "symmetric": true, "access": true}
})

// Case-folded mapping keys treated as credentials.
var reprSecretKeys = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"access_token": true, "refresh_token": true, "id_token": true, "auth_token": true, "token": true, "api_key": true, "apikey": true,
		"client_secret": true, "secret": true, "password": true, "passwd": true, "private_key": true, "credential": true,
		"credentials": true, "authorization": true, "bearer": true, "secret_value": true, "raw_secret": true, "secret_input": true,
		"key_material": true,
	}
})

var (
	// Uppercase env var suffixes indicating credentials.
	reprEnvSuffixes = []string{"_API_KEY", "_TOKEN", "_SECRET", "_PASSWORD", "_PASSWD", "_CREDENTIAL", "_CREDENTIALS"}
	// Case-folded suffixes for mixed/camelCase credential field names (suffix-only so token_count does not match).
	reprCredentialSuffixes = []string{"apikey", "api_key", "token", "secret", "password", "passwd", "credential", "credentials"}
)

// wordStart reports whether rune i begins a word in s (start, non-letter boundary, camelCase hump, or acronym boundary like APIToken).
func wordStart(s []rune, i int) bool {
	if i == 0 {
		return true
	}
	prev, cur := s[i-1], s[i]
	if !unicode.IsLetter(prev) || unicode.IsUpper(cur) && unicode.IsLower(prev) {
		return true
	}
	return unicode.IsUpper(cur) && unicode.IsUpper(prev) && i+1 < len(s) && unicode.IsLower(s[i+1])
}

// wordEnd reports whether a word ends before rune j in s, optionally allowing a trailing plural 's'.
func wordEnd(s []rune, j int, plural bool) bool {
	if j >= len(s) {
		return true
	}
	cur := s[j]
	if !unicode.IsLetter(cur) || unicode.IsUpper(cur) && unicode.IsLower(s[j-1]) {
		return true
	}
	return plural && (cur == 's' || cur == 'S') && wordEnd(s, j+1, false)
}

// keyword reports whether re matches a complete word in key (split on camelCase and separators).
func keyword(key string, re *regexp.Regexp) bool {
	s := []rune(key)
	for _, loc := range re.FindAllStringIndex(key, -1) {
		if wordStart(s, utf8.RuneCountInString(key[:loc[0]])) && wordEnd(s, utf8.RuneCountInString(key[:loc[1]]), true) {
			return true
		}
	}
	return false
}

// passwordKey reports whether "password" or "passwd" ends a word in key (matching dbpassword, excluding passwordless).
func passwordKey(key string) bool {
	s := []rune(key)
	for _, loc := range passwordWord().FindAllStringIndex(key, -1) {
		if wordEnd(s, utf8.RuneCountInString(key[:loc[1]]), true) {
			return true
		}
	}
	return false
}

// gluedEnv reports whether key (ignoring quotes) is a tool-specific compound credential env name (excluding PWD).
func gluedEnv(key string) bool {
	key = strings.Trim(key, `"'`)
	return strings.EqualFold(key, "PGPASSWORD") || strings.EqualFold(key, "MYSQL_PWD") || strings.EqualFold(key, "SSHPASS")
}

// secretKey reports whether key indicates a secret (matching API_KEY/DB_PW, excluding KEYBOARD/secretary).
func secretKey(key string) bool {
	return keyword(key, keyKeyword()) || passwordKey(key) || gluedEnv(key)
}

// SecretKey reports whether key indicates a secret by its word components.
func SecretKey(key string) bool {
	return secretKey(key)
}

// opaque reports whether value has a credential shape (redaction marker, >=16-char hex, >=20-char token,
// or >=12 chars mixing at least two of lowercase, uppercase, and digits).
func opaque(value string) bool {
	if value == "***" || strings.HasPrefix(value, "«redacted:") {
		return true
	}
	n := utf8.RuneCountInString(value)
	if n >= 16 && hexText().MatchString(value) || n >= 20 && opaqueToken().MatchString(value) {
		return true
	}
	if n < 12 {
		return false
	}
	classes := 0
	for _, set := range []string{"abcdefghijklmnopqrstuvwxyz", "ABCDEFGHIJKLMNOPQRSTUVWXYZ", "0123456789"} {
		if strings.ContainsAny(value, set) {
			classes++
		}
	}
	return classes >= 2
}

// opaqueSegment reports whether a dotless path segment (>=16 chars) mixes lowercase, uppercase, and digits like a secret.
func opaqueSegment(segment string) bool {
	if strings.Contains(segment, ".") || utf8.RuneCountInString(segment) < 16 {
		return false
	}
	return strings.ContainsAny(segment, "abcdefghijklmnopqrstuvwxyz") && strings.ContainsAny(segment, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") &&
		strings.ContainsAny(segment, "0123456789")
}

// keyWords splits a field name on camelCase boundaries and separators into lowercase words.
func keyWords(key string) []string {
	var b strings.Builder
	var prev rune
	for i, c := range key {
		if i > 0 && c >= 'A' && c <= 'Z' && (prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9') {
			b.WriteByte('_')
		}
		b.WriteRune(c)
		prev = c
	}
	return strings.FieldsFunc(strings.ToLower(b.String()), func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9')
	})
}

// qualifiedKey reports whether key ends in "key" preceded by a credential qualifier (e.g., privateKey, signing_key).
func qualifiedKey(key string) bool {
	words := keyWords(key)
	if len(words) < 2 || words[len(words)-1] != "key" {
		return false
	}
	return slices.ContainsFunc(words[:len(words)-1], func(w string) bool { return keyQualifiers()[w] })
}

// allUpper reports whether s contains at least one cased rune and all cased runes are uppercase (matching Python str.isupper).
func allUpper(s string) bool {
	cased := false
	for _, c := range s {
		switch {
		case unicode.IsLower(c) || unicode.IsTitle(c):
			return false
		case unicode.IsUpper(c):
			cased = true
		}
	}
	return cased
}

// SecretField reports whether a mapping key (JSON object or Python repr) represents a credential.
func SecretField(key string) bool {
	folded := cases.Fold().String(key)
	if reprSecretKeys()[folded] {
		return true
	}
	if allUpper(key) && slices.ContainsFunc(reprEnvSuffixes, func(suffix string) bool { return strings.HasSuffix(key, suffix) }) {
		return true
	}
	if slices.ContainsFunc(reprCredentialSuffixes, func(suffix string) bool { return strings.HasSuffix(folded, suffix) }) {
		return true
	}
	return qualifiedKey(key)
}

// secretAssignment reports whether assigning value to key should be masked.
// Env lookups, redaction markers, and config literals are skipped. With checkKeyword, key must indicate a secret.
// Variable references and paths are skipped on non-password keys unless a path segment is opaque.
func secretAssignment(key, value string, checkKeyword bool) bool {
	if envLookup().MatchString(value) || value == "***" || strings.HasPrefix(value, "«redacted") ||
		configLiterals()[strings.ToLower(value)] {
		return false
	}
	if checkKeyword && !secretKey(key) {
		return false
	}
	password := keyword(key, passwordKeyword()) || passwordKey(key)
	if pathOrVar().MatchString(value) && !password && (value[0] == '$' ||
		!slices.ContainsFunc(strings.Split(value, "/"), opaqueSegment)) {
		return false
	}
	return password || keyword(key, strongKeyword()) || gluedEnv(key) || qualifiedKey(key) && !configSample().MatchString(value) ||
		opaque(value)
}

// Read-only commands that fetch a stored secret by name/path rather than accepting a secret literal argument.
var secretReaders = []string{
	"cat", "printenv", "op read", "op item get", "pass show", "gopass show",
	"gcloud secrets versions access", "gcloud auth print-access-token",
	"gcloud auth print-identity-token", "gcloud auth application-default print-access-token",
	"gh auth token", "vault kv get", "vault read", "vault print token",
	"security find-generic-password", "security find-internet-password", "secret-tool lookup",
}

// Reference expression: shell/env/template references, format slots, read-only secret commands,
// or documentation placeholders with optional trailing closing delimiters.
var referenceExpr = sync.OnceValue(func() string {
	space := `[` + strs.SpaceClass + `]`
	namePath := `[A-Za-z_$][` + pyWord + `$]*(?:\.[A-Za-z_$][` + pyWord + `$]*)*`
	readers := make([]string, len(secretReaders))
	for i, reader := range secretReaders {
		words := strings.Fields(reader)
		for j, word := range words {
			words[j] = regexp2.Escape(word)
		}
		readers[i] = strings.Join(words, `[ \t]+`)
	}
	reader := `(?:` + strings.Join(readers, "|") + `)(?![` + pyWord + `.-])`
	argChar := `(?:[^()<>|&;$` + "`" + `=` + strs.SpaceClass + `]|\$(?:\{[A-Za-z_][` + pyWord + `]*\}|[A-Za-z_](?>[` + pyWord + `]*)))`
	args := `(?:[ \t]+(?:-(?>` + argChar + `*)(?:=(?>` + argChar + `*))?|(?!-)(?>` + argChar + `+))){0,24}[ \t]*`
	templatePath := `\.?` + namePath + `(?:\[` + space + `*(?:'[` + pyWord + `.-]+'|"[` + pyWord + `.-]+"|\d+)` + space + `*\])*`
	templateBody := space + `*` + templatePath + `(?:` + space + `*\|` + space + `*` + namePath + `)*` + space + `*`
	return `(?:(?<name>\\?\$\{(?:env:)?` + namePath + `\}` +
		`|\$[A-Z_][A-Z0-9_]*|\$env:[A-Za-z_][` + pyWord + `]*` +
		`|\{[A-Za-z_][` + pyWord + `.]*\}|%(?:\([A-Za-z_][` + pyWord + `]*\))?s|%[A-Z_][A-Z0-9_]*%` +
		`|(?:\$env|process\.env|import\.meta\.env)\.[A-Za-z_][` + pyWord + `]*)` +
		`|\$\(` + reader + args + `\)` +
		`|\{\{(?:` + templateBody + `\}\}|\.?(?:` + namePath + `)?)|<[A-Za-z][` + pyWord + `.-]*>` +
		")[`)\\]},;]*"
})

var (
	// Reference matcher anchored at the current search position.
	referenceHere = sync.OnceValue(func() *regexp2.Regexp { return compile2(`\G(?:`+referenceExpr()+`)`, regexp2.None) })
	// Reference matcher anchored at both ends for whole-value checks.
	referenceWhole = sync.OnceValue(func() *regexp2.Regexp { return compile2(`\A(?:`+referenceExpr()+`)\z`, regexp2.None) })
)

// reference validates a matched reference, rejecting expression matches with >=16-char or digit-containing >=8-char alphanumeric runs.
func reference(m *regexp2.Match) bool {
	if m == nil {
		return false
	}
	if _, start, _ := group(m, "name"); start >= 0 {
		return true
	}
	text := m.String()
	for i := 0; i < len(text); {
		j := i
		for j < len(text) && (text[j] >= 'A' && text[j] <= 'Z' || text[j] >= 'a' && text[j] <= 'z' || text[j] >= '0' && text[j] <= '9') {
			j++
		}
		if run := text[i:j]; len(run) >= 8 && (len(run) >= 16 || strings.ContainsAny(run, "0123456789")) {
			return false
		}
		i = j + 1
	}
	return true
}

// Reference reports whether value is an indirect credential reference or placeholder ($TOKEN, ${VAR}, $(gh auth token), <token>, %s).
func Reference(value string) bool {
	m, _ := referenceWhole().FindStringMatch(strings.Trim(strings.TrimFunc(value, strs.Space), `"'`))
	return reference(m)
}
