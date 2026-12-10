package redact

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// Synthetic credential without a vendor prefix.
const assignValue = "q7Zr4Lm9Xc2Vb5Nw8Kd3Hf6J"

// assignModes returns text redacted under both forced boundary mode and forced secret-file read mode.
func assignModes(text string) []string {
	return []string{Shapes(text, Mode{Force: true}), Shapes(text, Mode{Force: true, Read: true, Secret: true})}
}

// assignKept asserts that both assignment redaction modes leave text unchanged.
func assignKept(t *testing.T, text string) {
	t.Helper()
	for i, out := range assignModes(text) {
		if out != text {
			t.Errorf("mode %d changed %q to %q", i, text, out)
		}
	}
}

// Quoted YAML scalars under secret keys are masked inside quotes (including with line gutters),
// while empty values, placeholders, env references, and prose remain intact.
func TestAssignQuotedYAMLScalars(t *testing.T) {
	for _, text := range []string{`api_key: "` + assignValue + `"`, "api_key: '" + assignValue + "'", `  5|  secret: "` + assignValue + `"`} {
		for _, out := range assignModes(text) {
			shapeLeaks(t, out, assignValue)
		}
	}
	for _, out := range assignModes(`password: "hunter2"`) {
		shapeLeaks(t, out, "hunter2")
	}
	for _, text := range []string{`api_key: "<your key>"`, `api_key: "${API_KEY}"`, `password: ""`, `Secretary: "J. Smith"`,
		"api_key: 'process.env.OPENAI_API_KEY'"} {
		assignKept(t, text)
	}
}

// Suffix-compound password keys (dbpassword, rootpasswd) are masked, while passwordless is not.
func TestAssignConcatenatedPasswordKeys(t *testing.T) {
	for _, c := range [][2]string{{"dbpassword: hunter2xyz", "hunter2xyz"}, {"rootpasswd: s3cr3tzz", "s3cr3tzz"},
		{"app.dbpassword=hunter2xyz", "hunter2xyz"}} {
		for _, out := range assignModes(c[0]) {
			shapeLeaks(t, out, c[1])
		}
	}
	assignKept(t, "passwordless: true")
	assignKept(t, "passwordless=true")
}

// Affixed JSON keys containing a secret keyword and ending in a credential word are masked (including escaped JSON),
// while metadata fields, placeholders, and unrelated prose words are preserved.
func TestAssignAffixedJSONKeys(t *testing.T) {
	for _, key := range []string{"API_TOKEN", "DB_PASSWORD", "client_secret", "my_api_key_value"} {
		for _, out := range assignModes(`{"` + key + `": "` + assignValue + `"}`) {
			shapeLeaks(t, out, assignValue)
		}
	}
	for _, text := range []string{`{"output": "{\"DB_PASSWORD\": \"` + assignValue + `\"}"}`,
		`{"DB_PASSWORD": "` + assignValue[:8] + `\\` + assignValue[8:] + `"}`} {
		for _, out := range assignModes(text) {
			shapeLeaks(t, out, assignValue[8:])
		}
	}
	for _, text := range []string{`{"token_count": 12}`, `{"password_policy": "strict-min12"}`, `{"passwordChanged": "2015-09-03T16:41:46.000Z"}`,
		`{"has_password": "true"}`, `{"tokenUrl": "https://login.example.com/oauth2/token"}`,
		`{"secret_id": "3f2a9c1e-1b2c-4d5e-8f90-123456789abc"}`, `{"secret_name": "prod-db-creds"}`, `{"API_TOKEN": "<your token>"}`,
		`{"secretary": "Jane Smith"}`, `{"tokenizer": "cl100k_base"}`} {
		assignKept(t, text)
	}
}

// Boolean or null literals under secret-named keys are treated as config and preserved, while opaque values are masked.
func TestAssignConfigLiteralsStay(t *testing.T) {
	for _, text := range []string{"redact_secrets: true", "  redact_secrets: false", "api_key: null", "REDACT_SECRETS=False", `"token": "none"`} {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	value := "Zq8" + "vN3pL6xR2tY9wB4m"
	shapeLeaks(t, Shapes("redact_secrets: "+value, Mode{Force: true}), value)
}

// Bare numeric credentials are quoted and masked in JSON, escaped JSON strings, and Python reprs at matching escape depth,
// while counts and limits stay intact and long backslash runs scan in linear time.
func TestAssignNumericFields(t *testing.T) {
	const secret = "918273645546372819"
	fields := `{"api_key": ` + secret + `, "DB_PASSWORD": 123456, "max_tokens": 4096, "token_count": 7}`
	nested, err := json.Marshal(map[string]string{"output": fields})
	if err != nil {
		t.Fatal(err)
	}
	repr := `{'api_key': ` + secret + `, 'DB_PASSWORD': 123456, 'max_tokens': 4096, 'token_count': 7}`
	kept := regexp.MustCompile(`max_tokens\\*["']: 4096\b`)
	count := regexp.MustCompile(`token_count\\*["']: 7\b`)
	for _, text := range []string{fields, string(nested), repr} {
		out := Shapes(text, Mode{Force: true})
		shapeLeaks(t, out, secret, "123456")
		if !kept.MatchString(out) || !count.MatchString(out) {
			t.Errorf("count or limit in %q was modified: %q", text, out)
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(Shapes(fields, Mode{Force: true})), &decoded); err != nil || decoded["max_tokens"] != 4096.0 {
		t.Errorf("masked JSON fields failed to parse: %v %v", decoded, err)
	}
	for _, text := range []string{`\\\"api_key\": ` + secret, `x\\"api_key\": ` + secret, `{\"api_key\": ` + secret + `}`} {
		out := Shapes(text, Mode{Force: true})
		if strings.Contains(out, secret) || !strings.HasSuffix(out, `\"***\"`) && !strings.HasSuffix(out, `\"***\"}`) {
			t.Errorf("Shapes(%q) gave %q", text, out)
		}
	}
	if long := strings.Repeat(`\`, 1_000_000) + ":"; Shapes(long, Mode{Force: true}) != long {
		t.Errorf("long backslash run was modified")
	}
}
