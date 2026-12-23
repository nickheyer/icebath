package redact

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// All-caps variable keywords indicating a secret. SecretKey filters out words like KEYBOARD afterward.
	secretEnvNames = `(?:API_?KEY|KEY|TOKEN|SECRET|PASSWORD|PASSWD|PASS|PW|CREDENTIAL|AUTH)`
	// Config assignment value: either a quoted string or a run up to whitespace or '&' so form bodies mask per pair.
	cfgValue = `(['"]?)([^&` + strs.SpaceClass + `]+?)\2(?=[&` + strs.SpaceClass + `]|$)`
	// Key name ending in "key" preceded by a credential qualifier (e.g., aws_secret_access_key, privateKey, signing_key).
	qualifiedName = `[` + pyWord + `.\-]*(?:secret|private|signing|encryption|encrypt|master|hmac|symmetric|access)[_.\-]?(?:key|Key|KEY)`
	// Closed list of JSON field keys treated as credentials.
	jsonKeyNames = `(?:api_?[Kk]ey|token|secret|password|pgpassword|mysql_pwd|sshpass|access_token|refresh_token|auth_token|bearer` +
		`|secret_value|raw_secret|secret_input|key_material|client[_.\-]?key[_.\-]?data|` + qualifiedName + `)`
	// Expression of envAssign, which the built-in pattern list shows without compiling it.
	envAssignExpr = `([A-Z0-9_]{0,50}` + secretEnvNames + `[A-Z0-9_]{0,50})` + blank + `*=` + blank + `*(['"]?)(` + notBlank + `+)\2`
	// Expression of yamlAssign, which the built-in pattern list shows without compiling it.
	yamlAssignExpr = `(^(?>[ \t]*)` + gutter + `[A-Za-z0-9_.\-]*` + yamlCfgNames + `(?>[A-Za-z0-9_.\-]*))(:(?>[ \t]*))` +
		`("(?:\\[^\r\n]|[^"\\\r\n])*"|'(?:''|[^'\r\n])*'|['"][^\r\n]*|(?>[^&` + strs.SpaceClass + `]+))`
	// Expression of jsonField, which the built-in pattern list shows without compiling it.
	jsonFieldExpr = `("` + jsonKeyNames + `")` + blank + `*:` + blank + `*"([^"]+)"`
	// Expression of reprField, which the built-in pattern list shows without compiling it.
	reprFieldExpr = `'(?<key>[A-Za-z_][A-Za-z0-9_]*)'(?<sep>` + blank + `*:` + blank + `*)(?:(?<sp>[bB]?)'(?<sv>(?:\\.|[^'\\])+)'` +
		`|(?<dp>[bB]?)"(?<dv>(?:\\.|[^"\\])+)")`
	// Expression of numericField, which the built-in pattern list shows without compiling it.
	numericFieldExpr = `(?<!\\)((?>\\*))(["'])((?>[A-Za-z0-9_.\-]{1,128}))((?>\\*))\2((?>` + blank + `*):(?>` + blank + `*))` +
		`-?\d(?>[\d.eE+\-]*)(?![` + pyWord + `.])`
)

var (
	// Uppercase NAME=value assignment matching quotes.
	envAssign = compiled2(envAssignExpr, regexp2.None)
	// Lowercase name_key=value assignment where the secret word follows an underscore (atomic start ensures linear runtime).
	envAssignLower = compiled2(`(?<![a-z0-9_])([a-z0-9_]+(?:_|^)(?:key|pass|pw|token|secret|password|passwd|credential|auth)`+
		`(?=[^a-z0-9_]|$))`+blank+`*=`+blank+`*(['"]?)(`+notBlank+`+)\2`, regexp2.IgnoreCase)
	// Gate regex checking whether text contains any config secret keyword.
	cfgSecretWord = compiled(`(?i)` + secretCfgNames)
	// Dotted config key containing a secret keyword (e.g., spring.datasource.password=x).
	cfgDotted = compiled2(`(?<![A-Za-z0-9_.\-])((?>[A-Za-z0-9_\-]+)\.[A-Za-z0-9_.\-]*`+secretCfgNames+`(?>[A-Za-z0-9_.\-]*)`+
		`|[A-Za-z0-9_.\-]*`+secretCfgNames+`[A-Za-z0-9_.\-]*\.(?>[A-Za-z0-9_.\-]+))=`+cfgValue, regexp2.IgnoreCase)
	// Line-anchored config key with a secret word, optionally preceded by a line-number gutter or "export".
	cfgAnchored = compiled2(`(^[ \t]*`+gutter+`(?:export[ \t]+)?[A-Za-z0-9_\-]*`+secretCfgNames+`[A-Za-z0-9_\-]*)=`+cfgValue,
		regexp2.IgnoreCase|regexp2.Multiline)
	// YAML or colon-delimited config key with a secret word and its quoted, unterminated, or unquoted value.
	yamlAssign = compiled2(yamlAssignExpr, regexp2.IgnoreCase|regexp2.Multiline)
	// Secret keyword for YAML keys, checked at a word boundary before evaluating a JSON value.
	yamlCfgWord = compiled(`(?i)` + yamlCfgNames)
	// JSON "key": "value" pair for keys in the closed list.
	jsonField = compiled2(jsonFieldExpr, regexp2.IgnoreCase)
	// Same JSON field inside an escaped JSON string at one level of escaping.
	jsonFieldEscaped = compiled2(`((\\+)"`+jsonKeyNames+`\2")`+blank+`*:`+blank+`*\2"([^"\\]+)\2"`, regexp2.IgnoreCase)
	// Generic JSON "key": "value" pair preserving value escapes.
	jsonAnyKey = compiled2(`("((?>[A-Za-z0-9_.\-]{1,128}))")(?>`+blank+`*):(?>`+blank+`*)"((?>(?:[^"\\\n]|\\.)+))"`, regexp2.None)
	// Generic JSON field inside an escaped JSON string.
	jsonAnyKeyEscaped = compiled2(`(((?>\\+))"((?>[A-Za-z0-9_.\-]{1,128}))\2")(?>`+blank+`*):(?>`+blank+`*)\2"((?>[^"\\\n]+))\2"`,
		regexp2.None)
	// Exact match for keys in the closed JSON list.
	jsonKeyName = compiled2(`\A`+jsonKeyNames+`\z`, regexp2.IgnoreCase)
	// Optional trailing "value" suffix stripped when checking affixed JSON keys (e.g., api_key_value, passwordValue).
	valueSuffix = compiled(`[_.\-]?(?:value|Value|VALUE)$`)
	// Python mapping repr entry ('key': 'value' or 'key': "value", optionally prefixed with b/B).
	reprField = compiled2(reprFieldExpr, regexp2.None)
	// Bare numeric value under a quoted or escaped-quoted key, with matches starting at the opening backslash run.
	numericField = compiled2(numericFieldExpr, regexp2.None)
)

// assignments masks secret assignments across cookie, env, config, JSON, Python repr, numeric, and YAML formats.
// Assignment passes skip URLs to avoid masking query parameters, and file reads use nonreusable markers.
func assignments(text string, read bool) string {
	with := Ends
	if read {
		with = nonreusable
	}
	if strings.Contains(text, "=") {
		text = cookieAssignments(text, with)
		if !strings.Contains(text, "://") && cfgSecretWord().MatchString(text) {
			// Run before env passes because env values stop at whitespace inside quoted values.
			text = spaced(text, with)
		}
		text = envAssignments(text, with)
		if !strings.Contains(text, "://") {
			text = sub(envAssignLower(), text, envMask(with))
		}
		if !strings.Contains(text, "://") && cfgSecretWord().MatchString(text) {
			text = sub(cfgDotted(), text, envMask(with))
			text = sub(cfgAnchored(), text, envMask(with))
			text = spaced(text, with)
		}
	}
	if strings.Contains(text, ":") && strings.Contains(text, `"`) {
		for _, re := range []*regexp2.Regexp{secretHeaderJSON(), cookieHeaderJSON()} {
			text = sub(re, text, func(m *regexp2.Match) string { return jsonValue(m, with, true) })
		}
		for _, re := range []*regexp2.Regexp{secretHeaderJSONOpen(), cookieHeaderJSONOpen()} {
			text = sub(re, text, func(m *regexp2.Match) string { return jsonValue(m, with, false) })
		}
		text = sub(jsonField(), text, func(m *regexp2.Match) string {
			key, value := nth(m, 1), nth(m, 2)
			// Skip literal "apikey" keys already handled by the header pass.
			if pyLower(key[1:len(key)-1]) == "apikey" || !secretAssignment(key, value, false) {
				return m.String()
			}
			return key + `: "` + with(value) + `"`
		})
		if strings.Contains(text, `\"`) {
			text = sub(jsonFieldEscaped(), text, func(m *regexp2.Match) string {
				key, escapes, value := nth(m, 1), nth(m, 2), nth(m, 3)
				if !secretAssignment(key, value, false) {
					return m.String()
				}
				return key + ": " + escapes + `"` + with(value) + escapes + `"`
			})
		}
		text = sub(jsonAnyKey(), text, func(m *regexp2.Match) string {
			if !affixedSecret(nth(m, 2), nth(m, 3)) {
				return m.String()
			}
			return nth(m, 1) + `: "` + with(nth(m, 3)) + `"`
		})
		if strings.Contains(text, `\"`) {
			text = sub(jsonAnyKeyEscaped(), text, func(m *regexp2.Match) string {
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

// envMask returns a replacement callback that masks secret env/config values while preserving surrounding quotes.
func envMask(with func(string) string) func(m *regexp2.Match) string {
	return func(m *regexp2.Match) string {
		key, quote, value := nth(m, 1), nth(m, 2), nth(m, 3)
		if !secretAssignment(key, value, true) {
			return m.String()
		}
		return key + "=" + quote + with(value) + quote
	}
}

// envAssignments masks uppercase NAME=value secret assignments.
func envAssignments(text string, with func(string) string) string {
	return sub(envAssign(), text, envMask(with))
}

// jsonValue unescapes and masks a JSON header or cookie value, re-escaping it for JSON.
// When gate is true, only credential values are masked and the closing quote is appended.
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

// affixedSecret reports whether a JSON key outside the closed list represents a credential rather than metadata
// (excluding keys like passwordChanged, tokenUrl, or secret_id).
func affixedSecret(key, value string) bool {
	if hit(jsonKeyName(), key) {
		return false
	}
	if !keyword(key, yamlCfgWord()) && !passwordKey(key) {
		return false
	}
	if full(dsnPlaceholder(), value) || !secretAssignment(key, value, true) {
		return false
	}
	return SecretField(valueSuffix().ReplaceAllString(key, ""))
}

// reprFields masks credential fields in Python mapping reprs, skipping env lookups and prior redaction markers.
func reprFields(text string) string {
	return sub(reprField(), text, func(m *regexp2.Match) string {
		key := named(m, "key")
		if !SecretField(key) {
			return m.String()
		}
		prefix, quote, value := named(m, "dp"), `"`, named(m, "dv")
		if g := m.GroupByName("sv"); g != nil && len(g.Captures) > 0 {
			prefix, quote, value = named(m, "sp"), "'", g.String()
		}
		if envLookup().MatchString(value) || strings.Contains(value, "***") || strings.HasPrefix(value, "«redacted:") {
			return m.String()
		}
		return "'" + key + "'" + named(m, "sep") + prefix + quote + "***" + quote
	})
}

// numericFields quotes and masks bare numbers under credential keys in JSON and Python reprs at the key's escape depth.
func numericFields(text string) string {
	return sub(numericField(), text, func(m *regexp2.Match) string {
		opening, quote, key, escapes, sep := nth(m, 1), nth(m, 2), nth(m, 3), nth(m, 4), nth(m, 5)
		if len(escapes) > len(opening) || !numericSecret(key) {
			return m.String()
		}
		return opening + quote + key + escapes + quote + sep + escapes + quote + "***" + escapes + quote
	})
}

// numericSecret reports whether a bare numeric value under key represents a credential.
func numericSecret(key string) bool {
	return hit(jsonKeyName(), key) || SecretField(valueSuffix().ReplaceAllString(key, ""))
}

// yamlAssignments masks YAML and colon-delimited config secrets while preserving empty scalars,
// documentation placeholders, and Helm/Jinja templates.
func yamlAssignments(text string, with func(string) string) string {
	src := text
	return sub(yamlAssign(), text, func(m *regexp2.Match) string {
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
			// Read unquoted templates like <token> or {{ secrets.KEY }} to the end of the line.
			start, _ := reach(m.GroupByNumber(3))
			line := src[start:]
			if eol := strings.IndexByte(line, '\n'); eol >= 0 {
				line = line[:eol]
			}
			rest = strings.TrimRightFunc(line, strs.Space)
		}
		sample := quote != "" || !strings.Contains(rest, "-") && Reference(rest)
		if quote != "" && inner == "" ||
			sample && (full(dsnPlaceholder(), rest) || strings.HasPrefix(rest, "{{") && strings.HasSuffix(rest, "}}")) {
			return m.String()
		}
		if !secretAssignment(key, inner, true) {
			return m.String()
		}
		return key + sep + quote + with(inner) + quote
	})
}

// jsonText formats a string as a JSON string body (without outer quotes), escaping control characters and optionally non-ASCII runes.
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
