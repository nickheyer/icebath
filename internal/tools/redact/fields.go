package redact

import (
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Colon-delimited config keywords shared by YAML assignments and labeled field dumps (excludes "auth").
const yamlCfgNames = `(?:api[ _.\-]?key|token|secret|passwd|password|credential|client[ _.\-]?key[ _.\-]?data|` +
	`(?:private|signing|encryption|master|hmac)[ _.\-]?key)`

// Labeled field dump matcher (e.g., 1Password Connect: `field password: CONCEALED = "v"`).
// Bounded and atomic repeats ensure linear matching on long lines.
var labelledField = regexp2.MustCompile(pyCase(`(?<key>^[ \t]{0,64}`+gutter+`(?:db[ \t]{1,8})?field[ \t]{1,8}[A-Za-z0-9_.\-]{0,64}`+
	yamlCfgNames+`[A-Za-z0-9_.\-]{0,64})`+
	`(?<sep>:[ \t]{0,16}(?:[A-Za-z][A-Za-z0-9_\[\],.]{0,63}[ \t]{0,16}=[ \t]{0,16}|(?=['"])))`+
	`(?<value>(?>"(?:\\[^\r\n]|[^"\\\r\n])*)"|(?>'(?:''|[^'\r\n])*)'|['"](?>[^\r\n]*)|<[^<>\r\n]{1,128}>|\$\{[^}\r\n]{1,128}\}|`+
	`(?>[^&`+strs.SpaceClass+`]+))`), regexp2.IgnoreCase|regexp2.Multiline)

// labelledFields masks values in labeled field dumps using with while preserving quotes,
// empty values, documentation placeholders, and Helm/Jinja templates.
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
