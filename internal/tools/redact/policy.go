package redact

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The key and value policy every assignment pass shares: which names say a value is a secret, as words of the name, and which values
// read as a credential rather than a setting, a path, a reference or a sample.

// Python's \w inside a character class: a letter, a number or an underscore, in any script
const pyWord = `\p{L}\p{N}_`

// A shell variable reference, ${NAME...} or $NAME
const shellVarRef = `\$(?:\{[A-Za-z_][` + pyWord + `]*[^}]*\}|[A-Za-z_][` + pyWord + `]*)`

var (
	// Words of a key that say it holds a secret, at word bounds of the key
	keyKeyword = regexp.MustCompile(pyCase(`(?i)(?:api|auth|access|refresh|session|secret)[ _.\\-]?(?:key|token)|token|secret|passwd|password|pass|pw|credential|auth|key`))
	// Words of a key that say it holds a secret whatever the value: bare token and key are not among them, as they also name model
	// limits, tensors and cache keys
	strongKeyword = regexp.MustCompile(pyCase(`(?i)(?:api|auth|access|refresh|session|id|bearer)[ _.\\-]?(?:key|token)|key[ _.\\-]?material|secret|passwd|password|pass|pw|credential|auth|bearer`))
	// Words of a password key, which masks any literal value, a path or variable reference too
	passwordKeyword = regexp.MustCompile(`(?i)passwd|password|pass|pw`)
	// Password words that end a word wherever they start: no word of prose ends in them, so dbpassword is a key and passwordless is not
	passwordWord = regexp.MustCompile(`(?i)passwd|password`)
	// A value that looks a variable up in code rather than holding one: os.getenv(...), process.env.X, $ENV{X}
	envLookup = regexp.MustCompile(`^(?:os\.(?:getenv|environ)|process\.env|\$ENV\{)`)
	// A whole value that is a variable reference, a command substitution start, a home path or an absolute path, interpolations
	// anywhere after. Python's $ also takes a line break that ends the value
	pathOrVar   = regexp.MustCompile(`^(?:` + shellVarRef + `|\$\(|~|/)(?:[` + pyWord + `./:-]|` + shellVarRef + `)*\n?\z`)
	hexText     = regexp.MustCompile(`^[A-Fa-f0-9]+$`)
	opaqueToken = regexp.MustCompile(`^[A-Za-z0-9_./+=-]+$`)
	// A sample or switch a qualified key may hold that cannot be its credential: a word shaped <your key>, a boolean, a default
	configSample = regexp.MustCompile(pyCase(`(?i)^(?:<[a-z]+(?:[ _-][a-z]+)+>|<(?:key|token|secret|password|value)>|true|false|yes|no|null|none|default)$`))
)

// Values that are configuration state under any key: redact_secrets: true is a switch, not a credential
var configLiterals = map[string]bool{"true": true, "false": true, "yes": true, "no": true, "on": true, "off": true, "null": true,
	"none": true}

// Words that, before a closing key word, make a key name a credential: aws_secret_access_key, signing_key, privateKey. The access of an
// access key id identifies an account, which is never a value to print in a chat
var keyQualifiers = map[string]bool{"secret": true, "private": true, "signing": true, "encryption": true, "encrypt": true, "master": true,
	"hmac": true, "symmetric": true, "access": true}

// Keys of mappings whose values are credentials, compared case folded
var reprSecretKeys = map[string]bool{
	"access_token": true, "refresh_token": true, "id_token": true, "auth_token": true, "token": true, "api_key": true, "apikey": true,
	"client_secret": true, "secret": true, "password": true, "passwd": true, "private_key": true, "credential": true, "credentials": true,
	"authorization": true, "bearer": true, "secret_value": true, "raw_secret": true, "secret_input": true, "key_material": true,
}

var (
	// Endings of upper case environment names that hold credentials
	reprEnvSuffixes = []string{"_API_KEY", "_TOKEN", "_SECRET", "_PASSWORD", "_PASSWD", "_CREDENTIAL", "_CREDENTIALS"}
	// Endings of mixed and camel case names that hold credentials, case folded, such as UserPassword, sessionToken, clientApiKey. Only
	// endings, so token_count and password_policy never match
	reprCredentialSuffixes = []string{"apikey", "api_key", "token", "secret", "password", "passwd", "credential", "credentials"}
)

// Whether rune i of the key starts a word: the key's start, a letter after a mark or digit, a camel case hump (clientSecret), or the last
// capital before lower case of an acronym (APIToken)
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

// Whether a word of the key ends before rune j: the key's end, a mark or digit, a camel case hump (secretKey), and one plural s past it
// when plural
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

// Whether the pattern matches the key as a word of it, camel case and separators splitting words
func keyword(key string, re *regexp.Regexp) bool {
	s := []rune(key)
	for _, loc := range re.FindAllStringIndex(key, -1) {
		if wordStart(s, utf8.RuneCountInString(key[:loc[0]])) && wordEnd(s, utf8.RuneCountInString(key[:loc[1]]), true) {
			return true
		}
	}
	return false
}

// Whether password or passwd ends a word of the key, wherever it starts: dbpassword and rootpasswd are credentials, passwordless is not
func passwordKey(key string) bool {
	s := []rune(key)
	for _, loc := range passwordWord.FindAllStringIndex(key, -1) {
		if wordEnd(s, utf8.RuneCountInString(key[:loc[1]]), true) {
			return true
		}
	}
	return false
}

// Whether the key, without its quotes, is a name a tool defines with the keyword glued on, which no word bound sees: libpq's PGPASSWORD,
// MySQL's MYSQL_PWD and sshpass's SSHPASS. A bare PWD is the shell's working folder
func gluedEnv(key string) bool {
	key = strings.Trim(key, `"'`)
	return strings.EqualFold(key, "PGPASSWORD") || strings.EqualFold(key, "MYSQL_PWD") || strings.EqualFold(key, "SSHPASS")
}

// Whether the key names a secret: API_KEY and DB_PW do, KEYBOARD and secretary do not
func secretKey(key string) bool {
	return keyword(key, keyKeyword) || passwordKey(key) || gluedEnv(key)
}

// Whether a key names a secret, by the words of the key, for callers outside the package that judge a name alone
func SecretKey(key string) bool {
	return secretKey(key)
}

// Whether a value has the shape of a credential: a marker an earlier pass left, long hex, a long opaque token, or twelve characters or
// more mixing two of lower case, upper case and digits. A short technical value such as CPU or local is no credential for its key alone
func opaque(value string) bool {
	if value == "***" || strings.HasPrefix(value, "«redacted:") {
		return true
	}
	n := utf8.RuneCountInString(value)
	if n >= 16 && hexText.MatchString(value) || n >= 20 && opaqueToken.MatchString(value) {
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

// Whether a path segment without dots is sixteen characters or more and mixes lower case, upper case and digits the way a secret does:
// /home/u/.docker never does, /wJalrXUtnFEMIK7MDENG/... does
func opaqueSegment(segment string) bool {
	if strings.Contains(segment, ".") || utf8.RuneCountInString(segment) < 16 {
		return false
	}
	return strings.ContainsAny(segment, "abcdefghijklmnopqrstuvwxyz") && strings.ContainsAny(segment, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") &&
		strings.ContainsAny(segment, "0123456789")
}

// Lower case words of a field name, camel case humps and every mark splitting them: aws_secret_access_key and awsSecretAccessKey both
// give aws, secret, access, key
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

// Whether a name ending in key has a word before it that says which kind of key it is, a credential: aws_secret_access_key, SECRET_KEY,
// privateKey, signing_key. A bare key, public_key, hotkey and key_id name cache keys, limits and ids
func qualifiedKey(key string) bool {
	words := keyWords(key)
	if len(words) < 2 || words[len(words)-1] != "key" {
		return false
	}
	return slices.ContainsFunc(words[:len(words)-1], func(w string) bool { return keyQualifiers[w] })
}

// Whether every cased character of s is upper case and it has one at least, as Python's str.isupper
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

// Whether a field of a mapping, a JSON object or a Python repr, named key holds a credential: a known name, an upper case environment
// name or any name ending in a credential word, or a qualified key name
func SecretField(key string) bool {
	folded := cases.Fold().String(key)
	if reprSecretKeys[folded] {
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

// Whether assigning the value to the key is a secret to mask. A value that looks a variable up, a marker an earlier pass left and a
// configuration literal never are; with checkKeyword the key must name a secret. A variable reference or a path keeps under any key but a
// password one, unless a segment of the path is opaque. Then a password key, a strong keyword, a glued tool name, a qualified key with
// anything but a sample, or a value of credential shape masks
func secretAssignment(key, value string, checkKeyword bool) bool {
	if envLookup.MatchString(value) || value == "***" || strings.HasPrefix(value, "«redacted") || configLiterals[strings.ToLower(value)] {
		return false
	}
	if checkKeyword && !secretKey(key) {
		return false
	}
	password := keyword(key, passwordKeyword) || passwordKey(key)
	if pathOrVar.MatchString(value) && !password && (value[0] == '$' ||
		!slices.ContainsFunc(strings.Split(value, "/"), opaqueSegment)) {
		return false
	}
	return password || keyword(key, strongKeyword) || gluedEnv(key) || qualifiedKey(key) && !configSample.MatchString(value) ||
		opaque(value)
}

// Read-only commands that fetch a stored secret by its name or path, never one that takes the value as an argument: vault login, gh auth
// login --with-token and printf do
var secretReaders = []string{
	"cat", "printenv", "op read", "op item get", "pass show", "gopass show",
	"gcloud secrets versions access", "gcloud auth print-access-token",
	"gcloud auth print-identity-token", "gcloud auth application-default print-access-token",
	"gh auth token", "vault kv get", "vault read", "vault print token",
	"security find-generic-password", "security find-internet-password", "secret-tool lookup",
}

// A value that only names where a credential lives: a shell, environment or template reference, a format slot, a read-only fetch of a
// stored secret, or a docs sample, then any run of closers. The name group marks the forms that are references whatever their body
var referenceValue = func() *regexp2.Regexp {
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
	return regexp2.MustCompile(`(?:(?<name>\\?\$\{(?:env:)?`+namePath+`\}`+
		`|\$[A-Z_][A-Z0-9_]*|\$env:[A-Za-z_][`+pyWord+`]*`+
		`|\{[A-Za-z_][`+pyWord+`.]*\}|%(?:\([A-Za-z_][`+pyWord+`]*\))?s|%[A-Z_][A-Z0-9_]*%`+
		`|(?:\$env|process\.env|import\.meta\.env)\.[A-Za-z_][`+pyWord+`]*)`+
		`|\$\(`+reader+args+`\)`+
		`|\{\{(?:`+templateBody+`\}\}|\.?(?:`+namePath+`)?)|<[A-Za-z][`+pyWord+`.-]*>`+
		")[`)\\]},;]*", regexp2.None)
}()

var (
	// The reference anchored where a scan stands
	referenceHere = regexp2.MustCompile(`\G(?:`+referenceValue.String()+`)`, regexp2.None)
	// The reference anchored at both ends, for a value that is nothing else
	referenceWhole = regexp2.MustCompile(`\A(?:`+referenceValue.String()+`)\z`, regexp2.None)
)

// Whether a matched reference is one: a name form always is, an expression form only when no run of eight letters and digits in it is
// sixteen long or holds a digit, which would be key material written inside the expression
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

// Whether a value, such as one of a header, only names where its credential lives, a reference or a docs sample rather than the
// credential itself: $TOKEN, ${VAR}, $(gh auth token), {{ secrets.KEY }}, <token>, %s
func Reference(value string) bool {
	m, _ := referenceWhole.FindStringMatch(strings.Trim(strings.TrimFunc(value, strs.Space), `"'`))
	return reference(m)
}
