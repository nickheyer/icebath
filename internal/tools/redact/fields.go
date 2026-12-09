package redact

import (
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words of a colon config key that names a secret: the YAML assignment pass and the labelled field dumps share them. auth is not among
// them, unlike the words of a key = value config line
const yamlCfgNames = `(?:api[ _.\-]?key|token|secret|passwd|password|credential|client[ _.\-]?key[ _.\-]?data|` +
	`(?:private|signing|encryption|master|hmac)[ _.\-]?key)`

// A labelled field dump, one field of a secret record per line: field password: CONCEALED = "v", as a 1Password Connect dump prints it.
// A field or db field label goes before the key and a type may stand between the colon and the value, so the line anchored YAML pass
// never sees the value; only that explicit label is taken. The value is a double quoted string with backslash escapes, a single quoted
// one in which a doubled single quote stands for one, an unterminated quote running to the end of the line, a <...> or ${...} sample, or
// a bare run. Every repeat is bounded or atomic, so a long line scans in linear time
var labelledField = regexp2.MustCompile(pyCase(`(?<key>^[ \t]{0,64}`+gutter+`(?:db[ \t]{1,8})?field[ \t]{1,8}[A-Za-z0-9_.\-]{0,64}`+
	yamlCfgNames+`[A-Za-z0-9_.\-]{0,64})`+
	`(?<sep>:[ \t]{0,16}(?:[A-Za-z][A-Za-z0-9_\[\],.]{0,63}[ \t]{0,16}=[ \t]{0,16}|(?=['"])))`+
	`(?<value>(?>"(?:\\[^\r\n]|[^"\\\r\n])*)"|(?>'(?:''|[^'\r\n])*)'|['"](?>[^\r\n]*)|<[^<>\r\n]{1,128}>|\$\{[^}\r\n]{1,128}\}|`+
	`(?>[^&`+strs.SpaceClass+`]+))`), regexp2.IgnoreCase|regexp2.Multiline)

// Text with the value of every labelled field dump whose key names a secret masked by with, its quotes kept. An empty value, a docs
// sample such as <password> or ${API_KEY}, and a Helm or Jinja {{ ... }} template are no credential. A typed dump's = value is judged as
// a token value, whatever exemptions its key's name has, unless the key names a password. The pass runs in every mode: the script that
// prints such a dump runs as python dump.py, whose output is read as code
func labelledFields(text string, with func(string) string) string {
	if !strings.Contains(text, ":") {
		return text
	}
	return sub(labelledField, text, func(m *regexp2.Match) string {
		key, _, _ := group(m, "key")
		sep, _, _ := group(m, "sep")
		value, _, _ := group(m, "value")
		quote, inner := "", value
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			quote, inner = value[:1], value[1:len(value)-1]
		}
		if inner == "" || full(dsnPlaceholder, inner) || strings.HasPrefix(inner, "{{") && strings.HasSuffix(inner, "}}") {
			return m.String()
		}
		if !secretKey(key) {
			return m.String()
		}
		policy := key
		if strings.Contains(sep, "=") && !passwordKey(key) {
			policy = "api_token"
		}
		if !secretAssignment(policy, inner, true) {
			return m.String()
		}
		return key + sep + quote + with(inner) + quote
	})
}
