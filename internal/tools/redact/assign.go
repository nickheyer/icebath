package redact

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Words of an all caps variable name that say its value is secret; SecretKey turns away KEYBOARD and the like after the match
	secretEnvNames = `(?:API_?KEY|KEY|TOKEN|SECRET|PASSWORD|PASSWD|PASS|PW|CREDENTIAL|AUTH)`
	// Value of a config assignment: a whole quoted value or a run up to a blank or &, so a form body is masked pair by pair
	cfgValue = `(['"]?)([^&` + strs.SpaceClass + `]+?)\2(?=[&` + strs.SpaceClass + `]|$)`
	// A name ending in key that a word in front of it makes a credential: aws_secret_access_key, privateKey, signing_key
	qualifiedName = `[` + pyWord + `.\-]*(?:secret|private|signing|encryption|encrypt|master|hmac|symmetric|access)[_.\-]?(?:key|Key|KEY)`
	// Keys of JSON fields whose values are credentials
	jsonKeyNames = `(?:api_?[Kk]ey|token|secret|password|pgpassword|mysql_pwd|sshpass|access_token|refresh_token|auth_token|bearer` +
		`|secret_value|raw_secret|secret_input|key_material|client[_.\-]?key[_.\-]?data|` + qualifiedName + `)`
)

var (
	// NAME=value with a secret word in an all caps name, quotes closing as they opened
	envAssign = regexp2.MustCompile(`([A-Z0-9_]{0,50}`+secretEnvNames+`[A-Z0-9_]{0,50})`+blank+`*=`+blank+`*(['"]?)(`+notBlank+`+)\2`,
		regexp2.None)
	// name_key=value in lower case, the secret word after an underscore; each try starts a run of name characters so a long payload stays
	// linear
	envAssignLower = regexp2.MustCompile(pyCase(`(?<![a-z0-9_])([a-z0-9_]+(?:_|^)(?:key|pass|pw|token|secret|password|passwd|credential|auth)`+
		`(?=[^a-z0-9_]|$))`+blank+`*=`+blank+`*(['"]?)(`+notBlank+`+)\2`), regexp2.IgnoreCase)
	// Whether a text holds a secret word of config keys at all, the exact gate of the config passes
	cfgSecretWord = regexp.MustCompile(pyCase(`(?i)` + secretCfgNames))
	// A dotted config key holding a secret word anywhere, spring.datasource.password=x; each try starts a run of key characters
	cfgDotted = regexp2.MustCompile(pyCase(`(?<![A-Za-z0-9_.\-])((?>[A-Za-z0-9_\-]+)\.[A-Za-z0-9_.\-]*`+secretCfgNames+`(?>[A-Za-z0-9_.\-]*)`+
		`|[A-Za-z0-9_.\-]*`+secretCfgNames+`[A-Za-z0-9_.\-]*\.(?>[A-Za-z0-9_.\-]+))=`+cfgValue), regexp2.IgnoreCase)
	// A bare key with a secret word at the start of a line, after a line number gutter or export, password=x
	cfgAnchored = regexp2.MustCompile(pyCase(`(^[ \t]*`+gutter+`(?:export[ \t]+)?[A-Za-z0-9_\-]*`+secretCfgNames+`[A-Za-z0-9_\-]*)=`+cfgValue),
		regexp2.IgnoreCase|regexp2.Multiline)
	// A YAML or colon config key with a secret word at the start of a line, and its quoted, unterminated or bare value
	yamlAssign = regexp2.MustCompile(pyCase(`(^(?>[ \t]*)`+gutter+`[A-Za-z0-9_.\-]*`+yamlCfgNames+`(?>[A-Za-z0-9_.\-]*))(:(?>[ \t]*))`+
		`("(?:\\[^\r\n]|[^"\\\r\n])*"|'(?:''|[^'\r\n])*'|['"][^\r\n]*|(?>[^&`+strs.SpaceClass+`]+))`), regexp2.IgnoreCase|regexp2.Multiline)
	// A secret word of YAML keys, which a JSON key must hold at a word boundary before its value is weighed
	yamlCfgWord = regexp.MustCompile(pyCase(`(?i)` + yamlCfgNames))
	// "key": "value" for a key of the closed list
	jsonField = regexp2.MustCompile(pyCase(`("`+jsonKeyNames+`")`+blank+`*:`+blank+`*"([^"]+)"`), regexp2.IgnoreCase)
	// The same field inside a JSON document carried as an escaped string, its key and value at one depth of escapes
	jsonFieldEscaped = regexp2.MustCompile(pyCase(`((\\+)"`+jsonKeyNames+`\2")`+blank+`*:`+blank+`*\2"([^"\\]+)\2"`), regexp2.IgnoreCase)
	// "KEY": "value" for any key shaped like a name, the value keeping its escapes
	jsonAnyKey = regexp2.MustCompile(`("((?>[A-Za-z0-9_.\-]{1,128}))")(?>`+blank+`*):(?>`+blank+`*)"((?>(?:[^"\\\n]|\\.)+))"`, regexp2.None)
	// The same field inside a JSON document carried as an escaped string
	jsonAnyKeyEscaped = regexp2.MustCompile(`(((?>\\+))"((?>[A-Za-z0-9_.\-]{1,128}))\2")(?>`+blank+`*):(?>`+blank+`*)\2"((?>[^"\\\n]+))\2"`,
		regexp2.None)
	// A whole key of the closed list
	jsonKeyName = regexp2.MustCompile(pyCase(`\A`+jsonKeyNames+`\z`), regexp2.IgnoreCase)
	// A trailing value word, which a key that holds the credential itself may end in: api_key_value, passwordValue
	valueSuffix = regexp.MustCompile(`[_.\-]?(?:value|Value|VALUE)$`)
	// 'KEY': 'value' or 'KEY': "value" of a Python mapping repr, either value maybe a bytes literal
	reprField = regexp2.MustCompile(`'(?<key>[A-Za-z_][A-Za-z0-9_]*)'(?<sep>`+blank+`*:`+blank+`*)(?:(?<sp>[bB]?)'(?<sv>(?:\\.|[^'\\])+)'`+
		`|(?<dp>[bB]?)"(?<dv>(?:\\.|[^"\\])+)")`, regexp2.None)
	// A bare number under a quoted key, escaped forms too; a match starts only at the first backslash of a run, and the closing run is
	// taken on its own so an opening run longer than it reads at the closing depth
	numericField = regexp2.MustCompile(`(?<!\\)((?>\\*))(["'])((?>[A-Za-z0-9_.\-]{1,128}))((?>\\*))\2((?>`+blank+`*):(?>`+blank+`*))`+
		`-?\d(?>[\d.eE+\-]*)(?![`+pyWord+`.])`, regexp2.None)
)

// Values of assignments to secret names masked: cookie assignments, spaced config, env and config assignments, JSON header and secret
// fields plain and escaped, Python mapping reprs, bare numbers under credential keys and YAML. The passes that would read a parameter of
// an address as an assignment skip a text holding one. A file read gets the mark that keeps nothing of a value, so no value that reads
// like a cut key can be written back
func assignments(text string, read bool) string {
	with := Ends
	if read {
		with = nonreusable
	}
	if strings.Contains(text, "=") {
		text = cookieAssignments(text, with)
		if !strings.Contains(text, "://") && cfgSecretWord.MatchString(text) {
			// Before the env passes, whose value stops at the space inside a quoted value
			text = spaced(text, with)
		}
		text = envAssignments(text, with)
		if !strings.Contains(text, "://") {
			text = sub(envAssignLower, text, envMask(with))
		}
		if !strings.Contains(text, "://") && cfgSecretWord.MatchString(text) {
			text = sub(cfgDotted, text, envMask(with))
			text = sub(cfgAnchored, text, envMask(with))
			text = spaced(text, with)
		}
	}
	if strings.Contains(text, ":") && strings.Contains(text, `"`) {
		for _, re := range []*regexp2.Regexp{secretHeaderJSON, cookieHeaderJSON} {
			text = sub(re, text, func(m *regexp2.Match) string { return jsonValue(m, with, true) })
		}
		for _, re := range []*regexp2.Regexp{secretHeaderJSONOpen, cookieHeaderJSONOpen} {
			text = sub(re, text, func(m *regexp2.Match) string { return jsonValue(m, with, false) })
		}
		text = sub(jsonField, text, func(m *regexp2.Match) string {
			key, value := nth(m, 1), nth(m, 2)
			// A literal "apikey" key is the header's, which the header pass weighed already
			if pyLower(key[1:len(key)-1]) == "apikey" || !secretAssignment(key, value, false) {
				return m.String()
			}
			return key + `: "` + with(value) + `"`
		})
		if strings.Contains(text, `\"`) {
			text = sub(jsonFieldEscaped, text, func(m *regexp2.Match) string {
				key, escapes, value := nth(m, 1), nth(m, 2), nth(m, 3)
				if !secretAssignment(key, value, false) {
					return m.String()
				}
				return key + ": " + escapes + `"` + with(value) + escapes + `"`
			})
		}
		text = sub(jsonAnyKey, text, func(m *regexp2.Match) string {
			if !affixedSecret(nth(m, 2), nth(m, 3)) {
				return m.String()
			}
			return nth(m, 1) + `: "` + with(nth(m, 3)) + `"`
		})
		if strings.Contains(text, `\"`) {
			text = sub(jsonAnyKeyEscaped, text, func(m *regexp2.Match) string {
				if !affixedSecret(nth(m, 3), nth(m, 4)) {
					return m.String()
				}
				escapes := nth(m, 2)
				return nth(m, 1) + ": " + escapes + `"` + with(nth(m, 4)) + escapes + `"`
			})
		}
	}
	if strings.Contains(text, ":") && strings.Contains(text, "'") {
		text = reprFields(text)
	}
	if strings.Contains(text, ":") {
		text = numericFields(text)
	}
	if strings.Contains(text, ":") && !strings.Contains(text, "://") {
		text = yamlAssignments(text, with)
	}
	return text
}

// What an env or config assignment becomes: kept unless its name and value make it a secret, else the name, =, and the value masked
// inside the quotes it had
func envMask(with func(string) string) func(m *regexp2.Match) string {
	return func(m *regexp2.Match) string {
		key, quote, value := nth(m, 1), nth(m, 2), nth(m, 3)
		if !secretAssignment(key, value, true) {
			return m.String()
		}
		return key + "=" + quote + with(value) + quote
	}
}

// Values of all caps NAME=value assignments to secret names masked with the mask given
func envAssignments(text string, with func(string) string) string {
	return sub(envAssign, text, envMask(with))
}

// A JSON header or cookie value read from its escapes and masked, written back as JSON writes a string. With gate, the value is kept
// unless it is a credential, and the closing quote follows; without, it is a value cut at the end of its line, masked whole
func jsonValue(m *regexp2.Match, with func(string) string, gate bool) string {
	head, encoded := nth(m, 1), nth(m, 2)
	var value string
	if json.Unmarshal([]byte(`"`+encoded+`"`), &value) != nil {
		value = encoded
	}
	if !gate {
		return head + jsonText(with(value), false)
	}
	if !jsonHeaderCredential(head, value) {
		return m.String()
	}
	return head + jsonText(with(value), false) + nth(m, 3)
}

// Whether "key": "value" under a key the closed list lacks holds a credential: the key holds a secret word of YAML keys or a password
// word at a word boundary and ends in a word that names a credential, and the pair passes the assignment policy. A key that does not end
// in the credential word is about one, such as passwordChanged, tokenUrl or secret_id
func affixedSecret(key, value string) bool {
	if hit(jsonKeyName, key) {
		return false
	}
	if !keyword(key, yamlCfgWord) && !passwordKey(key) {
		return false
	}
	if full(dsnPlaceholder, value) || !secretAssignment(key, value, true) {
		return false
	}
	return SecretField(valueSuffix.ReplaceAllString(key, ""))
}

// Credential fields of Python mapping reprs masked whole, so no escaped quote is cut in two; programmatic env lookups and values an earlier
// pass masked are kept
func reprFields(text string) string {
	return sub(reprField, text, func(m *regexp2.Match) string {
		key := named(m, "key")
		if !SecretField(key) {
			return m.String()
		}
		prefix, quote, value := named(m, "dp"), `"`, named(m, "dv")
		if g := m.GroupByName("sv"); g != nil && len(g.Captures) > 0 {
			prefix, quote, value = named(m, "sp"), "'", g.String()
		}
		if envLookup.MatchString(value) || strings.Contains(value, "***") || strings.HasPrefix(value, "«redacted:") {
			return m.String()
		}
		return "'" + key + "'" + named(m, "sep") + prefix + quote + "***" + quote
	})
}

// Bare numbers under credential keys of JSON and mapping reprs quoted and masked, at the depth of escapes the key has
func numericFields(text string) string {
	return sub(numericField, text, func(m *regexp2.Match) string {
		opening, quote, key, escapes, sep := nth(m, 1), nth(m, 2), nth(m, 3), nth(m, 4), nth(m, 5)
		if len(escapes) > len(opening) || !numericSecret(key) {
			return m.String()
		}
		return opening + quote + key + escapes + quote + sep + escapes + quote + "***" + escapes + quote
	})
}

// Whether a bare number under the key is a credential: the key is of the closed JSON list, or names a credential once a trailing value
// word is dropped
func numericSecret(key string) bool {
	return hit(jsonKeyName, key) || SecretField(valueSuffix.ReplaceAllString(key, ""))
}

// Values of YAML and colon config keys with secret words masked. A quoted scalar is read inside its quotes; an empty one, a docs sample
// (<your key>, ${API_KEY}) and a Helm or Jinja template ({{ .Values.key }}) are not credentials and stay as written
func yamlAssignments(text string, with func(string) string) string {
	src := text
	return sub(yamlAssign, text, func(m *regexp2.Match) string {
		key, sep, value := nth(m, 1), nth(m, 2), nth(m, 3)
		quote := ""
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			quote = value[:1]
		}
		inner, rest := value, value
		if quote != "" {
			inner = value[1 : len(value)-1]
			rest = inner
		} else {
			// A bare <token> or {{ secrets.KEY }} is read to the end of its line, as the scalar stops at a space
			start, _ := reach(m.GroupByNumber(3))
			line := src[start:]
			if eol := strings.IndexByte(line, '\n'); eol >= 0 {
				line = line[:eol]
			}
			rest = strings.TrimRightFunc(line, strs.Space)
		}
		sample := quote != "" || !strings.Contains(rest, "-") && Reference(rest)
		if quote != "" && inner == "" ||
			sample && (full(dsnPlaceholder, rest) || strings.HasPrefix(rest, "{{") && strings.HasSuffix(rest, "}}")) {
			return m.String()
		}
		if !secretAssignment(key, inner, true) {
			return m.String()
		}
		return key + sep + quote + with(inner) + quote
	})
}

// A string as JSON writes it between its quotes: quotes, backslashes and control characters escaped, and with ascii every character
// outside printable ASCII too, as \u escapes with surrogate pairs past the basic plane
func jsonText(value string, ascii bool) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20 || ascii && r > 0x7e && r <= 0xffff:
				fmt.Fprintf(&b, `\u%04x`, r)
			case ascii && r > 0xffff:
				high, low := utf16.EncodeRune(r)
				fmt.Fprintf(&b, `\u%04x\u%04x`, high, low)
			default:
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}
