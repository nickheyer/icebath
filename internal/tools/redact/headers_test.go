package redact

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/dlclark/regexp2/v2"
)

// SecretHeaders lists the lowercase API key header names treated as credentials.
func TestSecretHeadersList(t *testing.T) {
	want := []string{"x-api-key", "x-goog-api-key", "api-key", "apikey", "x-api-token", "x-auth-token", "x-access-token"}
	if !slices.Equal(SecretHeaders, want) {
		t.Errorf("SecretHeaders is %q, not %q", SecretHeaders, want)
	}
	names := make([]string, len(SecretHeaders))
	for i, name := range SecretHeaders {
		names[i] = regexp2.Escape(name)
	}
	if joined := "(?:" + strings.Join(names, "|") + ")"; secretHeaderNames != joined {
		t.Errorf("secretHeaderNames is %q, not the escaped alternation %q of SecretHeaders", secretHeaderNames, joined)
	}
}

// SecretName matches any underscore-separated secret word, and Carried takes the credentials of authorization headers (except per
// request AWS4 signatures), the values of cookies, and the values of headers whose names hold a secret word.
func TestCarriedTakesHeaderSecrets(t *testing.T) {
	for name, want := range map[string]bool{"ACME_API_KEY": true, "github_token": true, "SSH_AUTH_SOCK": true, "db_credentials": true,
		"PWD": false, "KEYBOARD_LAYOUT": false, "x-api-key": false} {
		if got := SecretName(name); got != want {
			t.Errorf("SecretName(%q) = %v, not %v", name, got, want)
		}
	}
	got := Carried(map[string][]string{
		"Authorization":       {"Bearer opaqueBearerValue1234"},
		"Proxy-Authorization": {"AWS4-HMAC-SHA256 Credential=x"},
		"Cookie":              {"sid=abc123; lang=dutch"},
		"X-Api-Key":           {" key-value-5678 "},
		"Content-Type":        {"application/json"},
	})
	slices.Sort(got)
	if want := []string{"abc123", "dutch", "key-value-5678", "opaqueBearerValue1234"}; !slices.Equal(got, want) {
		t.Errorf("Carried took %q, not %q", got, want)
	}
}

// Authorization headers mask credentials across all casings while preserving scheme names and trailing curl quotes.
func TestAuthorizationMasksEveryCasing(t *testing.T) {
	secret := "SyntheticOpaqueCredential92837465"
	for _, name := range []string{"aUtHoRiZaTiOn", "pRoXy-AuThOrIzAtIoN", "AUTHORIZATION", "authorization"} {
		for _, scheme := range []string{"Bearer", "Basic"} {
			text := name + ": " + scheme + " " + secret
			if got, want := authorization(text, Ends), name+": "+scheme+" "+Ends(secret); got != want {
				t.Errorf("authorization(%q) = %q, not %q", text, got, want)
			}
		}
	}
	for text, want := range map[string]string{
		`curl -H "Authorization: Bearer sk-abcdef1234567890"`:   `curl -H "Authorization: Bearer ` + Ends("sk-abcdef1234567890") + `"`,
		"Authorization: `Bearer opaqueLiteral0123456789abcdef`": "Authorization: `Bearer " + Ends("opaqueLiteral0123456789abcdef`"),
		"Authorization: Bearer ${X}opaqueLiteral0123456789abcdef": "Authorization: Bearer " +
			Ends("${X}opaqueLiteral0123456789abcdef"),
		"Authorization: opaqueLiteral0123456789abcdef": "Authorization: " + Ends("opaqueLiteral0123456789abcdef"),
	} {
		if got := authorization(text, Ends); got != want {
			t.Errorf("authorization(%q) = %q, not %q", text, got, want)
		}
	}
}

// Empty schemes, prose, credential references, and regex source code are preserved.
func TestAuthorizationKeepsReferencesAndProse(t *testing.T) {
	for _, text := range []string{
		`"authorization: bearer "`,
		"(Authorization: Basic)",
		"the authorization model is fully open",
		"Authorization: Bearer ${MCP_SKILLS_API_KEY}",
		"headers: { Authorization: `Bearer ${$env.SOME_KEY}` }",
		`curl -H "Authorization: Bearer $TOKEN" https://api.example.com`,
		`curl -H "Authorization: Bearer $(gh auth token)" https://api.example.com`,
		"Authorization: Bearer $(gh auth token) next",
		`req.Header.Set("Authorization: Bearer %s", tok)`,
		`rf"((?:Proxy-)?Authorization:\s*)([^\s\"\']+)"`,
	} {
		if got := authorization(text, Ends); got != text {
			t.Errorf("authorization(%q) = %q", text, got)
		}
	}
}

// referenceOpens matches only when the reference extends to text end, whitespace, or a quote, including multiline templates.
func TestReferenceOpens(t *testing.T) {
	for _, c := range []struct {
		text string
		at   int
		want bool
	}{
		{"Authorization: Bearer $(gh auth token) next", len("Authorization: Bearer "), true},
		{"x-api-key: $(cat key.txt)tail", len("x-api-key: "), false},
		{"é $(printf Zq7x9LmP2kk3)", 2, false},
		{"x-api-key: {{secrets['KEY']\n}}", len("x-api-key: "), true},
		{"x-api-key: <token>", len("x-api-key: "), true},
		{"x-api-key: %(token)s rest", len("x-api-key: "), true},
		{`x-api-key: $(cat $HOME/key)"`, len("x-api-key: "), true},
		{"x-api-key: ${X}tail", len("x-api-key: "), false},
		{"x-api-key: $(echo opaqueLiteral0123456789abcdef)", len("x-api-key: "), false},
		{"x-api-key: plain", len("x-api-key: "), false},
		{"x-api-key: ", len("x-api-key: "), false},
	} {
		if got := referenceOpens(textRunes(c.text), c.at); got != c.want {
			t.Errorf("referenceOpens(%q, %d) = %v, not %v", c.text, c.at, got, c.want)
		}
	}
}

// Raw header lines and curl header arguments mask values to "***" while preserving surrounding lines and shell arguments.
func TestHeaderValuesMaskLinesAndCurlArguments(t *testing.T) {
	value := "sid=opaque-session-secret-1234567890; second=another-credential"
	for _, name := range []string{"Cookie", "sEt-CoOkIe", "x-api-key"} {
		raw := name + ": " + value + "\nX-Trace: unchanged"
		want := name + ": ***\nX-Trace: unchanged"
		if got := headerValues(raw); got != want {
			t.Errorf("headerValues(%q) = %q, not %q", raw, got, want)
		}
		if got := Shapes(raw, Mode{Force: true}); got != want {
			t.Errorf("Shapes(%q) = %q, not %q", raw, got, want)
		}
		for _, flag := range []string{"-H", "--header"} {
			for _, quote := range []string{"'", `"`} {
				command := "curl " + flag + " " + quote + name + ": " + value + quote + " https://example.com/path"
				want := "curl " + flag + " " + quote + name + ": ***" + quote + " https://example.com/path"
				if got := headerValues(command); got != want {
					t.Errorf("headerValues(%q) = %q, not %q", command, got, want)
				}
				if got := Shapes(command, Mode{Force: true}); got != want {
					t.Errorf("Shapes(%q) = %q, not %q", command, got, want)
				}
			}
		}
	}
	for text, want := range map[string]string{
		"> x-api-key: abc123def456\n< x-api-key: abc123def456": "> x-api-key: ***\n< x-api-key: ***",
		"curl -H x-api-key:abc123def456&&echo hi":              "curl -H x-api-key:***&&echo hi",
		"curl --header=x-api-key:abc\\;def;echo hi":            "curl --header=x-api-key:***;echo hi",
		"curl -H Cookie:sid=abc123;echo hi":                    "curl -H Cookie:***;echo hi",
		"HTTP/2 200\nset-cookie: sid=opaqueSessionValue1234567890; Path=/\ncontent-type: text/html": "HTTP/2 200\nset-cookie: ***\n" +
			"content-type: text/html",
	} {
		if got := headerValues(text); got != want {
			t.Errorf("headerValues(%q) = %q, not %q", text, got, want)
		}
	}
}

// Continued curl headers preserve trailing commands, existing markers are not re-masked, and empty curl flags leave URLs intact.
func TestHeaderValuesKeepContinuationsMarksAndEmptyHeaders(t *testing.T) {
	for text, want := range map[string]string{
		"curl -H \\\nx-api-key:abc123&&echo hi":       "curl -H \\\nx-api-key:***&&echo hi",
		"echo start \\\nx-api-key:abc123&&echo hi":    "echo start \\\nx-api-key:***",
		"x-api-key: *** see docs":                     "x-api-key: *** see docs",
		"curl -H x-api-key: https://example.com/path": "curl -H x-api-key: https://example.com/path",
	} {
		if got := headerValues(text); got != want {
			t.Errorf("headerValues(%q) = %q, not %q", text, got, want)
		}
	}
}

// Inline Cookie and API key headers in log lines mask up to trailing shell operators while preserving prose.
func TestHeaderValuesMaskInlineHeaders(t *testing.T) {
	for text, want := range map[string]string{
		"INFO upstream Cookie: a=1; sid=opaqueSessionValue1234567890; lang=dutch user=bob": "INFO upstream Cookie: *** user=bob",
		"Set-Cookie: opaqueSessionValue1234567890":                                         "Set-Cookie: ***",
		`INFO upstream Cookie: sid="opaqueSessionValue1234567890"`:                         "INFO upstream Cookie: ***",
		"INFO upstream Cookie: sid=pre'opaqueSessionValue1234567890":                       "INFO upstream Cookie: ***",
		"INFO upstream x-api-key: $opaqueSessionValue1234567890":                           "INFO upstream x-api-key: ***",
		"INFO upstream x-api-key: &opaqueSessionValue1234567890":                           "INFO upstream x-api-key: ***",
		"INFO upstream x-api-key: prefix|opaqueSessionValue1234567890":                     "INFO upstream x-api-key: ***",
		"INFO upstream x-api-key : opaqueSessionValue1234567890":                           "INFO upstream x-api-key : ***",
		"INFO x-api-key: opaqueSessionValue1234567890&& echo ok":                           "INFO x-api-key: ***&& echo ok",
		"INFO upstream x-api-key: $opaqueLiteral0123456789abcdef":                          "INFO upstream x-api-key: ***",
	} {
		if got := headerValues(text); got != want {
			t.Errorf("headerValues(%q) = %q, not %q", text, got, want)
		}
	}
	for _, text := range []string{
		"the cookie: is a browser feature", `Cookie.set("name", value)`, "The cookie: it was delicious",
		"the Set-Cookie: header sets state", "cookie_policy: strict",
	} {
		if got := headerValues(text); got != text {
			t.Errorf("headerValues(%q) = %q", text, got)
		}
	}
}

// Reference-only header values listed here remain intact across all redaction passes.
var headerReferences = []string{
	"    Authorization: Bearer ${MCP_SKILLS_API_KEY}",
	"headers: { Authorization: `Bearer ${$env.SOME_KEY}` }",
	`curl -H "Authorization: Bearer $TOKEN" https://api.example.com`,
	`curl -H "api-key: ${K}" https://api.example.com`,
	`curl -H "x-api-key: $TOKEN" https://api.example.com`,
	`curl -H "api-key: $(cat k.txt)" https://api.example.com`,
	"x-api-key: ${K}",
	`curl -H "x-api-key: ${SERVICE1_API_KEY}" https://api.example.com`,
	"x-api-key: $(cat key.txt)",
	"x-api-key: <token>",
	"x-api-key: {{ secrets.API_KEY }}",
	"x-api-key: {{ secrets['API_KEY'] }}",
	`curl -H "x-api-key: $(cat $HOME/.config/key)" https://api.example.com`,
	`curl -H "x-api-key: $(op read op://vault/item/field)" https://api.example.com`,
	`curl -H "Authorization: Bearer $(gh auth token)" https://api.example.com`,
	"x-api-key: $(vault kv get -field=token secret/svc)",
	`req.Header.Set("Authorization: Bearer %s", tok)`,
	`rf"((?:Proxy-)?Authorization:\s*)([^\s\"\']+)"`,
}

// Reference-only header values survive header passes, code mode, file reads, and default masking unchanged.
func TestHeaderReferencesSurvive(t *testing.T) {
	for _, text := range append([]string{strings.Join(headerReferences, "\n")}, headerReferences...) {
		if got := headerValues(authorization(text, Ends)); got != text {
			t.Errorf("header passes changed %q to %q", text, got)
		}
		for _, m := range []Mode{{Force: true, Code: true}, {Force: true, Read: true}, {Force: true}} {
			if got := Shapes(text, m); got != text {
				t.Errorf("Shapes(%q, %+v) = %q", text, m, got)
			}
		}
	}
}

// Literal header values (including literals adjacent to or inside references) are masked in all modes.
func TestHeaderLiteralsMasked(t *testing.T) {
	literal := "opaqueLiteral0123456789abcdef"
	for _, text := range []string{
		"Authorization: Bearer " + literal,
		"Authorization: `Bearer " + literal + "`",
		"Authorization: Bearer ${X}" + literal,
		`curl -H "x-api-key: ` + literal + `" https://api.example.com`,
		`curl -H "x-api-key: $(echo ` + literal + `)" https://api.example.com`,
		`curl -H "x-api-key: ${API_KEY:-` + literal + `}" https://api.example.com`,
		`curl -H "x-api-key: $(printf ` + literal[:20] + `)" https://api.example.com`,
		"INFO upstream x-api-key: $" + literal,
	} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true}} {
			if got := Shapes(text, m); strings.Contains(got, literal[:20]) {
				t.Errorf("Shapes(%q, %+v) leaked literal in %q", text, m, got)
			}
		}
	}
}

// Command substitutions embedding literal secrets (echo/printf, here-strings, defaults, write commands, templates) are masked.
func TestHeaderSubstitutionsOfTheValueMasked(t *testing.T) {
	short := "ab-cd-ef-gh-ij-kl"
	for _, text := range []string{
		`curl -H "x-api-key: $(printf ` + short + `)" https://api.example.com`,
		`curl -H 'api-key: $(echo -n ` + short + `)' https://api.example.com`,
		"x-api-key: $(printf %s " + short + ")",
		`curl -H "x-api-key: $(cat <<<` + short + `)" https://api.example.com`,
		`curl -H "x-api-key: $(cat <<< ` + short + `)" https://api.example.com`,
		`curl -H "x-api-key: $(vault login ${VAULT_TOKEN:-` + short + `})" https://example.com`,
		`curl -H "x-api-key: $(vault login ` + short + `)" https://example.com`,
		`curl -H "x-api-key: $(gh auth login --with-token ` + short + `)" https://example.com`,
		`curl -H "x-api-key: $(security add-generic-password -s svc -w ` + short + `)" https://example.com`,
		`curl -H "x-api-key: $(vault read auth/token/lookup token=` + short + `)" https://example.com`,
	} {
		if got := headerValues(text); strings.Contains(got, short) {
			t.Errorf("headerValues(%q) = %q", text, got)
		}
		for _, m := range []Mode{{Force: true}, {Force: true, Code: true}} {
			if got := Shapes(text, m); strings.Contains(got, short) {
				t.Errorf("Shapes(%q, %+v) = %q", text, m, got)
			}
		}
	}
	for _, text := range []string{"x-api-key: {{ '" + short + "' }}", "x-api-key: {{ " + short + " }}"} {
		if got := headerValues(text); got != "x-api-key: ***" {
			t.Errorf("headerValues(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{Force: true, Code: true}); strings.Contains(got, short) {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
}

// Cookie assignments mask credential values inside quotes or across composite shell words while leaving code, prose, and references intact.
func TestCookieAssignments(t *testing.T) {
	mask := func(string) string { return "MASK" }
	for text, want := range map[string]string{
		"cookie=opaque-session-value-1234567890; Path=/":                    "cookie=MASK; Path=/",
		"export SESSION_COOKIE=opaqueSessionValue1234567890":                "export SESSION_COOKIE=MASK",
		`export SESSION_COOKIE="a=1; sid=opaqueSessionValue1234567890"`:     `export SESSION_COOKIE="MASK"`,
		`export SESSION_COOKIE='sid='"opaqueSessionValue1234567890"`:        "export SESSION_COOKIE=MASK",
		`export SESSION_COOKIE='sid='\''opaqueSessionValue1234567890'`:      "export SESSION_COOKIE=MASK",
		`{"output": "cookie='opaqueSessionValue1234567890'", "model": "m"}`: `{"output": "cookie='MASK'", "model": "m"}`,
		"SESSION_COOKIE='opaqueSessionValue1234567890';echo done":           "SESSION_COOKIE='MASK';echo done",
		`{"output":"cookie=opaqueSessionValue1234567890","model":"m"}`:      `{"output":"cookie=MASK","model":"m"}`,
		"SESSION_COOKIE=opaqueSessionValue1234567890;echo done":             "SESSION_COOKIE=MASK;echo done",
		"SESSION_COOKIE=opaqueSessionValue1234567890&& echo done":           "SESSION_COOKIE=MASK&& echo done",
		"cookie=sid=opaqueSessionValue1234567890;lang=dutch, next":          "cookie=MASK, next",
		"SESSION_COOKIE=short":                         "SESSION_COOKIE=MASK",
		"cookie=«redacted-secret»":                     "cookie=«redacted-secret»",
		"cookie_policy=strict":                         "cookie_policy=strict",
		"mycookiejar=1":                                "mycookiejar=1",
		"cookie=None":                                  "cookie=None",
		"cookie=$(cat jar) ok":                         "cookie=$(cat jar) ok",
		"GET https://example.com/cb?cookie=abc123&x=1": "GET https://example.com/cb?cookie=abc123&x=1",
		"cookie = getCookie()":                         "cookie = getCookie()",
		"self.cookie = cookie":                         "self.cookie = cookie",
		"if cookie == expected:":                       "if cookie == expected:",
	} {
		if got := cookieAssignments(text, mask); got != want {
			t.Errorf("cookieAssignments(%q) = %q, not %q", text, got, want)
		}
	}
}

// Cookie credentials mask across all redaction modes while prose and code forms remain unchanged.
func TestCookieCredentialsThroughShapes(t *testing.T) {
	for _, text := range []string{
		"cookie=opaque-session-value-1234567890; Path=/",
		"export SESSION_COOKIE=opaqueSessionValue1234567890",
		"INFO upstream Cookie: a=1; sid=opaqueSessionValue1234567890; lang=dutch user=bob",
		"Set-Cookie: opaqueSessionValue1234567890",
		`export SESSION_COOKIE="a=1; sid=opaqueSessionValue1234567890"`,
		`INFO upstream Cookie: sid="opaqueSessionValue1234567890"`,
		"INFO upstream x-api-key: $opaqueSessionValue1234567890",
		"INFO upstream x-api-key: &opaqueSessionValue1234567890",
		"INFO upstream x-api-key: prefix|opaqueSessionValue1234567890",
		"INFO upstream x-api-key : opaqueSessionValue1234567890",
		"INFO upstream Cookie: sid=pre'opaqueSessionValue1234567890",
		`export SESSION_COOKIE='sid='"opaqueSessionValue1234567890"`,
	} {
		if got := Shapes(text, Mode{}); strings.Contains(got, "opaqueSessionValue") || strings.Contains(got, "opaque-session-value") {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
	if got := Shapes(`export SESSION_COOKIE='sid='\''opaqueSessionValue1234567890'`, Mode{Read: true, Secret: true}); strings.Contains(got,
		"opaqueSessionValue") {
		t.Errorf("file read of joined shell word leaked cookie: %q", got)
	}
	dump := "HTTP/2 200\nset-cookie: sid=opaqueSessionValue1234567890; Path=/\ncontent-type: text/html"
	if got := Shapes(dump, Mode{Code: true}); strings.Contains(got, "opaqueSessionValue") {
		t.Errorf("terminal output of curl -i leaked cookie: %q", got)
	}
	for _, text := range []string{
		"cookies enabled now", "cookie_policy: strict", "mycookiejar=1", `Cookie.set("name", value)`, "The cookie: it was delicious",
		"the cookie: is a browser feature", "the Set-Cookie: header sets state", "if cookie == expected:",
		"GET https://example.com/cb?cookie=abc123&x=1",
		"cookie = getCookie()", "self.cookie = cookie", "cookie=None", "cookie=$(cat jar)", `{"cookie": "chocolate"}`,
		`{"apikey": "${API_KEY}"}`, `{"x-api-key": "${API_KEY}"}`,
	} {
		for _, m := range []Mode{{}, {Force: true}} {
			if got := Shapes(text, m); got != text {
				t.Errorf("Shapes(%q, %+v) = %q", text, m, got)
			}
		}
	}
	for text, tail := range map[string]string{
		`{"output": "cookie='opaqueSessionValue1234567890'", "model": "m"}`: `'", "model": "m"}`,
		"SESSION_COOKIE='opaqueSessionValue1234567890';echo done":           "';echo done",
		`{"output":"cookie=opaqueSessionValue1234567890","model":"m"}`:      `","model":"m"}`,
		"SESSION_COOKIE=opaqueSessionValue1234567890;echo done":             "7890;echo done",
		"INFO x-api-key: opaqueSessionValue1234567890&& echo ok":            "***&& echo ok",
	} {
		if got := Shapes(text, Mode{}); !strings.HasSuffix(got, tail) || strings.Contains(got, "opaqueSessionValue") {
			t.Errorf("Shapes(%q) = %q, not ending in %q", text, got, tail)
		}
	}
}

// JSON header regexes capture prefix, escaped value, and closing quote, plus truncated line-end values.
func TestJSONHeaderPatternGroups(t *testing.T) {
	patterns := map[string]*regexp2.Regexp{"secretHeaderJSON": secretHeaderJSON(), "cookieHeaderJSON": cookieHeaderJSON(),
		"secretHeaderJSONOpen": secretHeaderJSONOpen(), "cookieHeaderJSONOpen": cookieHeaderJSONOpen()}
	for _, c := range []struct {
		name, text string
		groups     []string
	}{
		{"secretHeaderJSON", `{"X-Api-Key": "ab\"cd"}`, []string{`"X-Api-Key": "`, `ab\"cd`, `"`}},
		{"cookieHeaderJSON", `{"Set-Cookie" :"sid=a; Path=/"}`, []string{`"Set-Cookie" :"`, `sid=a; Path=/`, `"`}},
		{"cookieHeaderJSON", `{"Cookie": ""}`, []string{`"Cookie": "`, ``, `"`}},
		{"secretHeaderJSONOpen", "{\"x-api-key\": \"abc\\\n", []string{`"x-api-key": "`, `abc\`}},
		{"cookieHeaderJSONOpen", `{"cookie": "sid=abc`, []string{`"cookie": "`, `sid=abc`}},
	} {
		m, _ := patterns[c.name].FindStringMatch(c.text)
		if m == nil {
			t.Errorf("%s found no match in %q", c.name, c.text)
			continue
		}
		for i, want := range c.groups {
			if got := m.GroupByNumber(i + 1).String(); got != want {
				t.Errorf("%s group %d of %q is %q, not %q", c.name, i+1, c.text, got, want)
			}
		}
	}
	if m, _ := secretHeaderJSON().FindStringMatch(`{"x-api-key": ""}`); m != nil {
		t.Errorf("secretHeaderJSON matched empty value: %q", m.String())
	}
	if m, _ := secretHeaderJSONOpen().FindStringMatch(`{"x-api-key": "abc"}`); m != nil {
		t.Errorf("secretHeaderJSONOpen matched closed value: %q", m.String())
	}
}

// JSON API key headers mask literals (except prior markers, code lookups, and whole $VAR); Cookie fields follow cookie rules.
func TestJSONHeaderCredential(t *testing.T) {
	apiKey, cookie := `"x-api-key": "`, `"Cookie": "`
	for _, c := range []struct {
		key, value string
		want       bool
	}{
		{apiKey, "opaque-provider-key-1234567890", true},
		{apiKey, "/abcdef0123456789abcdef0123456789", true},
		{apiKey, "short", true},
		{apiKey, "***", false},
		{apiKey, "«redacted:ghp_...»", false},
		{apiKey, "«redacted-secret»", false},
		{apiKey, "os.getenv('API_KEY')", false},
		{apiKey, "process.env.API_KEY", false},
		{apiKey, "${API_KEY}", false},
		{apiKey, "$API_KEY", false},
		{apiKey, "${API_KEY}tail", true},
		{cookie, "chocolate", false},
		{cookie, "sid=abc", true},
		{cookie, "$jar=abc", false},
		{cookie, "opaqueSessionValue1234567890", true},
		{cookie, "«redacted-secret»", false},
		{`"set-cookie": "`, "sid=abc; Path=/", true},
	} {
		if got := jsonHeaderCredential(c.key, c.value); got != c.want {
			t.Errorf("jsonHeaderCredential(%q, %q) = %v, not %v", c.key, c.value, got, c.want)
		}
	}
	for _, c := range []struct {
		value     string
		qualified bool
		want      bool
	}{
		{"sid=abc", false, true},
		{"$(cat jar)=x", false, false},
		{"getCookie", false, false},
		{"opaqueSessionValue1234567890", false, true},
		{"short", false, false},
		{"short", true, true},
		{"None", true, false},
		{"«redacted-secret»", true, false},
	} {
		if got := cookieCredential(c.value, c.qualified); got != c.want {
			t.Errorf("cookieCredential(%q, %v) = %v, not %v", c.value, c.qualified, got, c.want)
		}
	}
}

// Serialized JSON request dumps remain valid JSON after header masking, use nonreusable markers on reads,
// stay intact in code mode, mask slash-prefixed API keys, and preserve vendor labels.
func TestJSONHeadersStayParseable(t *testing.T) {
	type dump struct {
		Headers  map[string]string `json:"headers"`
		Model    string            `json:"model"`
		Messages []any             `json:"messages"`
	}
	quoted := func(s string) string {
		out, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", s, err)
		}
		return string(out)
	}
	read := func(text string) dump {
		var d dump
		if err := json.Unmarshal([]byte(text), &d); err != nil {
			t.Fatalf("masked dump %q is not valid JSON: %v", text, err)
		}
		return d
	}
	for _, name := range []string{"x-api-key", "X-Goog-Api-Key", "apikey", "Cookie", "Set-Cookie"} {
		for _, value := range []string{`abcd="opaque-session-secret-1234567890"; Path=/`, `s=short"value`,
			`opaque\session\credential1234567890`} {
			serialized := `{"headers": {` + quoted(name) + `: ` + quoted(value) + `}, "model": "example", "messages": []}`
			d := read(Shapes(serialized, Mode{Force: true}))
			if got := d.Headers[name]; got == value || strings.Contains(got, "opaque-session-secret") {
				t.Errorf("%s header of %q redacted as %q", name, serialized, got)
			}
			if d.Model != "example" || d.Messages == nil || len(d.Messages) != 0 {
				t.Errorf("non-header fields of %q changed: %+v", serialized, d)
			}
			if got := read(Shapes(serialized, Mode{Force: true, Read: true, Secret: true})).Headers[name]; !strings.HasPrefix(got, "«redacted") {
				t.Errorf("file read rendered %s header of %q as %q", name, serialized, got)
			}
			if got := Shapes(serialized, Mode{Force: true, Code: true}); got != serialized {
				t.Errorf("code mode modified %q to %q", serialized, got)
			}
		}
		if !strings.Contains(strings.ToLower(name), "cookie") {
			slash := `{` + quoted(name) + `: "/abcdef0123456789abcdef0123456789"}`
			if got := Shapes(slash, Mode{Force: true}); strings.Contains(got, "0123456789abcdef0123") {
				t.Errorf("slash-prefixed key was skipped as a path: %q", got)
			}
		}
		vendor := `{` + quoted(name) + `: ` + quoted("ghp_"+strings.Repeat("A1b2C3d4", 5)) + `}`
		if got := Shapes(vendor, Mode{Force: true, Read: true, Secret: true}); !strings.Contains(got, "«redacted:ghp_") {
			t.Errorf("vendor key dropped its label: %q", got)
		}
	}
}

// Header names, cookie keys, and auth schemes fold Turkish 'İ' and 'ı' to 'i' like Python IGNORECASE,
// while JSON Cookie fields use Python str.lower() semantics (so "COOKİE" does not lowercase to "cookie").
func TestHeadersReadIAsPythonIgnorecase(t *testing.T) {
	dotted, dotless := string(rune(0x130)), string(rune(0x131))
	secret := "SyntheticOpaqueCredential92837465"
	for _, name := range []string{"AUTHOR" + dotted + "ZAT" + dotted + "ON", "author" + dotless + "zat" + dotless + "on",
		"PROXY-AUTHOR" + dotted + "ZAT" + dotted + "ON"} {
		text := name + ": Bearer " + secret
		if got, want := authorization(text, Ends), name+": Bearer "+Ends(secret); got != want {
			t.Errorf("authorization(%q) = %q, not %q", text, got, want)
		}
		if got := Shapes(text, Mode{}); strings.Contains(got, secret) || !strings.HasPrefix(got, name+": Bearer ") {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
	for _, text := range []string{"(Authorization: BAS" + dotted + "C)", `"authorization: d` + dotless + `gest "`} {
		if got := authorization(text, Ends); got != text {
			t.Errorf("authorization(%q) = %q", text, got)
		}
	}
	for text, want := range map[string]string{
		"X-AP" + dotted + "-KEY: abc123def456\nX-Trace: unchanged":             "X-AP" + dotted + "-KEY: ***\nX-Trace: unchanged",
		"INFO x-ap" + dotless + "-key: opaqueSessionValue1234567890":           "INFO x-ap" + dotless + "-key: ***",
		"SET-COOK" + dotted + "E: sid=opaqueSessionValue1234567890; Path=/":    "SET-COOK" + dotted + "E: ***",
		`curl -H "COOK` + dotted + `E: sid=abc123def456" https://example.com`:  `curl -H "COOK` + dotted + `E: ***" https://example.com`,
		"INFO upstream cook" + dotless + "e: sid=opaqueSessionValue1234567890": "INFO upstream cook" + dotless + "e: ***",
		"Cookie: s" + dotted + "d=opaqueSessionValue1234567890":                "Cookie: ***",
	} {
		if got := headerValues(text); got != want {
			t.Errorf("headerValues(%q) = %q, not %q", text, got, want)
		}
	}
	mask := func(string) string { return "MASK" }
	for text, want := range map[string]string{
		"SESSION_COOK" + dotted + "E=opaqueSessionValue1234567890":      "SESSION_COOK" + dotted + "E=MASK",
		"SESS" + dotted + "ON_COOKIE=opaqueSessionValue1234567890":      "SESS" + dotted + "ON_COOKIE=MASK",
		"cook" + dotless + "e=sid=opaqueSessionValue1234567890; Path=/": "cook" + dotless + "e=MASK; Path=/",
	} {
		if got := cookieAssignments(text, mask); got != want {
			t.Errorf("cookieAssignments(%q) = %q, not %q", text, got, want)
		}
	}
	for _, c := range []struct {
		key, value string
		want       bool
	}{
		{`"COOK` + dotted + `E": "`, "chocolate", true},
		{`"COOK` + dotless + `E": "`, "chocolate", true},
		{`"COOKIE": "`, "chocolate", false},
	} {
		if got := jsonHeaderCredential(c.key, c.value); got != c.want {
			t.Errorf("jsonHeaderCredential(%q, %q) = %v, not %v", c.key, c.value, got, c.want)
		}
	}
	for _, text := range []string{`{"X-AP` + dotted + `-KEY": "opaque-provider-key-1234567890"}`,
		`{"cook` + dotless + `e": "sid=opaqueSessionValue1234567890"}`} {
		if got := Shapes(text, Mode{Force: true}); strings.Contains(got, "provider-key-12345") || strings.Contains(got, "SessionValue12345") {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
}

// Egress bearerSweep folds scheme casing case-insensitively.
func TestEgressBearerSweepFoldsSchemeCase(t *testing.T) {
	token := "Opaque" + "Credential" + strings.Repeat("9", 20)
	for _, scheme := range []string{"Bearer", "BEARER", "bEaReR"} {
		if got := Egress("", "token: "+scheme+" "+token, false, false); strings.Contains(got, token) {
			t.Errorf("Egress leaked %s credential: %q", scheme, got)
		}
	}
}
