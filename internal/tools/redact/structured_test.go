package redact

import (
	"encoding/json"
	"math"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// Whether the redactor leaves the payload, serialized as the walker serializes it, as it is
func structuredSettled(payload any) bool {
	serialized := pyDumps(payload)
	return Text("", serialized, Mode{Force: true}) == serialized
}

// A payload a secret in which breaks the JSON of the whole document when it is masked as one text, and payloads whose secrets survive
// such a pass
var (
	corrupting = []map[string]any{
		{"cmd": "psql; export DB_PASSWORD=pw1longervalue99"},
		{"backslash": `path\to\ACME_API_KEY=sk-abcdefghijklmnopqrst`},
	}
	surviving = []map[string]any{
		{"password": "hunter2horse"},
		{"api_key": "abc123def456ghi"},
		{"token": "sk-proj-abc123def456ghi789jkl012"},
		{"note": "ghp_" + strings.Repeat("A", 40)},
		{"db": "postgres://user:supersecret@localhost:5432/db"},
	}
)

// The result is a fixed point of the redactor, and no secret of a field survives in it
func TestStructuredSettlesAndRemovesSecrets(t *testing.T) {
	for _, payload := range append(append([]map[string]any{}, corrupting...), surviving...) {
		out := Structured("", payload)
		if !structuredSettled(out) {
			t.Errorf("Structured(%v) = %v, which the redactor changes", payload, out)
		}
		masked, ok := out.(map[string]any)
		if !ok {
			t.Fatalf("Structured(%v) gave %T", payload, out)
		}
		for key, raw := range payload {
			if masked[key] == raw {
				t.Errorf("the field %s of %v survived unmasked", key, payload)
			}
		}
	}
}

// Masking the whole document as one text breaks the JSON of each corrupting payload, which is why its fields are masked one by one
func TestStructuredCorruptingPayloadsBreakAsOneText(t *testing.T) {
	for _, payload := range corrupting {
		if masked := Text("", pyDumps(payload), Mode{Force: true}); json.Valid([]byte(masked)) {
			t.Errorf("masking %v as one text kept it JSON: %q", payload, masked)
		}
	}
}

// Nested objects and lists keep their shapes while every secret in them is masked
func TestStructuredKeepsNestedShapes(t *testing.T) {
	payload := map[string]any{
		"deep": map[string]any{"inner": map[string]any{"password": "hunter2horse"}},
		"rows": []any{map[string]any{"api_key": "abc123def456ghi"}, []any{"x-api-key: abc123"}},
		"pair": []string{"ACME_API_KEY=sk-abcdefghijklmnopqrst", "plain"},
	}
	out := Structured("", payload).(map[string]any)
	rows, ok := out["rows"].([]any)
	if !ok {
		t.Fatalf("rows came back as %T", out["rows"])
	}
	pair, ok := out["pair"].([]any)
	if !ok {
		t.Fatalf("pair came back as %T", out["pair"])
	}
	if out["deep"].(map[string]any)["inner"].(map[string]any)["password"] == "hunter2horse" ||
		rows[0].(map[string]any)["api_key"] == "abc123def456ghi" || rows[1].([]any)[0] == "x-api-key: abc123" ||
		pair[0] == "ACME_API_KEY=sk-abcdefghijklmnopqrst" || pair[1] != "plain" {
		t.Errorf("a nested secret survived in %v", out)
	}
	if !structuredSettled(out) {
		t.Errorf("Structured gave %v, which the redactor changes", out)
	}
}

// Values with no secret come back as they were, of the types they had
func TestStructuredKeepsBenignValues(t *testing.T) {
	payload := map[string]any{
		"summary":       "fixed the bug in run_agent.py",
		"changed_files": []any{"run_agent.py", "cli.py"},
		"nested":        map[string]any{"tuple": []any{"a", "b"}},
		"number":        12.0,
		"ratio":         0.75,
		"ok":            true,
		"nothing":       nil,
		"empty":         "",
	}
	if out := Structured("", payload); !reflect.DeepEqual(out, payload) {
		t.Errorf("Structured changed benign values to %v", out)
	}
	scalars := map[string]any{"n": 5, "f": 1.5, "b": false, "nil": nil, "big": json.Number("12345678901234567890")}
	out := Structured("", scalars).(map[string]any)
	if !reflect.DeepEqual(out, scalars) {
		t.Errorf("Structured changed scalars to %v", out)
	}
	if _, ok := out["n"].(int); !ok {
		t.Errorf("an int came back as %T", out["n"])
	}
	if _, ok := out["big"].(json.Number); !ok {
		t.Errorf("a JSON number came back as %T", out["big"])
	}
}

// The key a value sits under says it is a credential
func TestStructuredReadsTheKey(t *testing.T) {
	for _, key := range []string{"password", "api_key", "bearer", "key_material", "access_token"} {
		if got := Structured("", map[string]any{key: "abc123def456ghi"}).(map[string]any)[key]; got == "abc123def456ghi" {
			t.Errorf("the value under %s survived", key)
		}
	}
}

// A value with no JSON form, as its channel has none, whose text carries a secret
type secretCarrier struct{ Feed chan int }

func (secretCarrier) String() string { return "ACME_API_KEY=sk-abcdefghijklmnopqrst" }

// A value with no JSON form whose text carries a secret fails closed, a benign one does not stop the walk, and a struct is walked as
// the object it encodes to
func TestStructuredValuesWithNoJSONForm(t *testing.T) {
	out := Structured("", map[string]any{"obj": secretCarrier{Feed: make(chan int)}})
	if strings.Contains(pyDumps(out), "sk-abcdefghijklmnopqrst") || !structuredSettled(out) {
		t.Errorf("a value whose text carries a secret gave %v", out)
	}
	benign := Structured("", map[string]any{"s": make(chan int)})
	if !structuredSettled(benign) || benign.(map[string]any)["s"] != "chan int" {
		t.Errorf("a benign value with no JSON form gave %v", benign)
	}
	type record struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	read := Structured("", record{Name: "ok", Token: "sk-proj-abc123def456ghi789jkl012"}).(map[string]any)
	if read["name"] != "ok" || read["token"] == "sk-proj-abc123def456ghi789jkl012" {
		t.Errorf("a struct was walked as %v", read)
	}
}

// A redactor that panics is not recovered, and no raw data comes back from one that cuts its text or never settles: the marker that holds
// nothing of the payload takes its place, in the shape the payload had
func TestStructuredFailsClosed(t *testing.T) {
	keep := func(text string) string { return text }
	func() {
		defer func() {
			if got := recover(); got != "redactor unavailable" {
				t.Errorf("a panicking redactor gave %v", got)
			}
		}()
		structured(map[string]any{"tok": "sk-abcdefghijklmnopqrst"}, func(string) string { panic("redactor unavailable") }, keep)
		t.Errorf("a panicking redactor was recovered")
	}()
	cutting := func(text string) string { return text[:max(0, len(text)-6)] }
	if out := structured(map[string]any{"tok": "sk-abcdefghijklmnopqrst"}, cutting, keep); strings.Contains(pyDumps(out),
		"sk-abcdefghijklmnopqrst") {
		t.Errorf("a cutting redactor gave %v", out)
	}
	growing := func(text string) string { return text + "!" }
	for _, c := range []struct{ payload, want any }{
		{map[string]any{"tok": "sk-abcdefghijklmnopqrst"}, map[string]any{"_redaction": Unverified}},
		{[]any{"sk-abcdefghijklmnopqrst"}, []any{Unverified}},
		{[1]string{"sk-abcdefghijklmnopqrst"}, []any{Unverified}},
		{"sk-abcdefghijklmnopqrst", Unverified},
	} {
		if got := structured(c.payload, growing, keep); !reflect.DeepEqual(got, c.want) {
			t.Errorf("a redactor that never settles gave %v for %v", got, c.payload)
		}
	}
}

// A token glued to text outside ASCII is masked without erasing the fields beside it, a key of that text included
func TestStructuredMasksTokensGluedToNonASCII(t *testing.T) {
	token := "sk-" + "proj" + strings.Repeat("A", 30)
	for _, glue := range []string{string(rune(0x4e2d)), string(rune(0xe9)), string(rune(0xfc))} {
		out := Structured("", map[string]any{"note": glue + token, "safe": "keep", glue: glue + token}).(map[string]any)
		note, _ := out["note"].(string)
		if out["safe"] != "keep" || strings.Contains(pyDumps(out), token) || !strings.HasPrefix(note, glue+"sk-") || !structuredSettled(out) {
			t.Errorf("a token glued to %q gave %v", glue, out)
		}
	}
}

// An environment secret in a list item masks that item alone, however deep the list
func TestStructuredMasksOnlyTheListItem(t *testing.T) {
	secret := "DB_PASSWORD=pw1longer" + "value99"
	for _, c := range []struct{ payload, want any }{
		{map[string]any{"env": []any{secret}, "safe": "keep"}, map[string]any{"env": []any{"***"}, "safe": "keep"}},
		{map[string]any{"env": []any{[]any{secret}}, "safe": "keep"}, map[string]any{"env": []any{[]any{"***"}}, "safe": "keep"}},
		{map[string]any{"env": [1]string{secret}, "safe": "keep"}, map[string]any{"env": []any{"***"}, "safe": "keep"}},
		{[]any{secret, "keep"}, []any{"***", "keep"}},
	} {
		if got := Structured("", c.payload); !reflect.DeepEqual(got, c.want) {
			t.Errorf("Structured(%v) = %v, not %v", c.payload, got, c.want)
		}
	}
	exported := "export ACME_API_KEY=" + "sk-" + strings.Repeat("a", 30)
	out := Structured("", map[string]any{"commands_run": []any{exported, "ls"}, "summary": "done"}).(map[string]any)
	if out["summary"] != "done" || out["commands_run"].([]any)[1] != "ls" || strings.Contains(pyDumps(out), strings.Repeat("a", 30)) ||
		!structuredSettled(out) {
		t.Errorf("an export in a list item gave %v", out)
	}
}

// A secret whose first mask another rule masks again still keeps the fields beside it, as the leaf pass reaches the fixed point itself
func TestStructuredReachesTheFixedPoint(t *testing.T) {
	for _, secret := range []string{
		"curl -H 'Authorization: Bearer " + "abcdef0123456789abcdef" + "' https://api.example.com",
		"mysql --password=" + "Zq8xR2vT9pL4mN7kQwE" + " -h db",
		"TOKEN=" + "6f1d2a9c8b3e4f5a6d7c8b9a0e1f2d3c",
		"db.password=" + "hunter2verylongpassword",
	} {
		out := Structured("", map[string]any{"cmd": secret, "argv": []any{secret}, "summary": "keep"}).(map[string]any)
		if out["summary"] != "keep" || out["cmd"] == secret || out["argv"].([]any)[0] == secret || !structuredSettled(out) {
			t.Errorf("%q gave %v", secret, out)
		}
	}
}

// A credential used as a key is masked without erasing the fields beside it
func TestStructuredMasksCredentialKeys(t *testing.T) {
	token := "ghp_" + strings.Repeat("A", 40)
	out := Structured("", map[string]any{"counts": map[string]any{token: "one call"}, "summary": "keep"}).(map[string]any)
	counts, _ := out["counts"].(map[string]any)
	var values []any
	for _, value := range counts {
		values = append(values, value)
	}
	if out["summary"] != "keep" || !reflect.DeepEqual(values, []any{"one call"}) || strings.Contains(pyDumps(out), token) ||
		!structuredSettled(out) {
		t.Errorf("a credential key gave %v", out)
	}
}

// A credential a config file holds as a number, which YAML reads as one
const numericSecretValue = 918273645546372819

// A credential written as a number is masked under a key that names one, in both passes, and every other number keeps its value and type
func TestStructuredMasksNumericCredentials(t *testing.T) {
	for _, extra := range []map[string]any{{}, {"cmd": "psql; export DB_PASSWORD=pw1longervalue99"}} {
		payload := map[string]any{"api_key": int64(numericSecretValue), "provider": map[string]any{"password": 123456, "client_secret": 3.14159},
			"max_tokens": 4096, "port": 8080.0, "ratio": 0.5, "token": true, "access_key": json.Number("918273645546372819")}
		for key, value := range extra {
			payload[key] = value
		}
		out := Structured("", payload).(map[string]any)
		dumped := pyDumps(out)
		if strings.Contains(dumped, "918273645546372819") || strings.Contains(dumped, "123456") || strings.Contains(dumped, "3.14159") {
			t.Errorf("a numeric credential survived in %s", dumped)
		}
		if out["max_tokens"] != 4096 || out["port"] != 8080.0 || out["ratio"] != 0.5 || out["token"] != true {
			t.Errorf("a number that is no credential changed in %v", out)
		}
	}
}

// A list under a plural key that names a credential holds that credential, nested lists too, while ports and token ids keep their numbers
func TestStructuredMasksNumbersInCredentialLists(t *testing.T) {
	secret := int64(numericSecretValue)
	payload := map[string]any{"api_keys": []any{secret, []any{secret, map[string]any{"port": 8080}}}, "password": []any{secret},
		"ports": []any{8080, 443}, "stop_tokens": []any{50256, 2}}
	want := map[string]any{"api_keys": []any{"***", []any{"***", map[string]any{"port": 8080}}}, "password": []any{"***"},
		"ports": []any{8080, 443}, "stop_tokens": []any{50256, 2}}
	if got := Structured("", payload); !reflect.DeepEqual(got, want) {
		t.Errorf("Structured(%v) = %v, not %v", payload, got, want)
	}
}

// A number equal to a value the vault filled for the profile is masked, the numbers beside it kept
func TestStructuredMasksANumberHeldForTheProfile(t *testing.T) {
	profile := "structured-numbers"
	t.Cleanup(func() { Forget(profile) })
	Fill(profile, "123456")
	if got, want := Structured(profile, map[string]any{"value": 123456, "port": 8080}), map[string]any{"value": "***", "port": 8080}; !reflect.DeepEqual(got,
		want) {
		t.Errorf("a held number gave %v, not %v", got, want)
	}
}

// An integer too long to write as text is masked whatever its key, without a panic
func TestStructuredMasksAnIntegerTooLongToWrite(t *testing.T) {
	long := json.Number("1" + strings.Repeat("0", 5000))
	want := map[string]any{"api_key": "***", "count": "***", "port": json.Number("8080")}
	if got := Structured("", map[string]any{"api_key": long, "count": long, "port": json.Number("8080")}); !reflect.DeepEqual(got, want) {
		t.Errorf("a long integer gave %v", got)
	}
}

// A tree deeper than WalkDepth, or one that holds itself, has what is past the limit replaced by WalkMarker, its secrets never handed
// back
func TestStructuredStopsAtTheWalkDepth(t *testing.T) {
	var deep any = "sk-abcdefghijklmnopqrst"
	for range WalkDepth + 20 {
		deep = []any{deep}
	}
	out := Structured("", deep)
	dumped := pyDumps(out)
	if strings.Contains(dumped, "sk-abcdefghijklmnopqrst") || !strings.Contains(dumped, WalkMarker) {
		t.Errorf("a deep tree gave %s", dumped)
	}
	cycle := map[string]any{"safe": "keep"}
	cycle["self"] = cycle
	if got := pyDumps(Structured("", cycle)); !strings.Contains(got, WalkMarker) || !strings.Contains(got, `"safe": "keep"`) {
		t.Errorf("a tree that holds itself gave %s", got)
	}
}

// A number is checked and serialized as Python writes it: a float by its repr, a JSON number as json.loads reads it, and a JSON number
// that is not valid is a text. A number equal to a held value in that form is masked
func TestStructuredWritesNumbersAsPythonDoes(t *testing.T) {
	for _, c := range []struct {
		value any
		want  string
	}{
		{8080.0, "8080.0"}, {1e16, "1e+16"}, {1e15, "1000000000000000.0"}, {0.0001, "0.0001"}, {0.00001, "1e-05"},
		{math.Copysign(0, -1), "-0.0"}, {123456789012345678.0, "1.2345678901234568e+17"}, {1.5e300, "1.5e+300"}, {0.1, "0.1"},
		{math.NaN(), "NaN"}, {math.Inf(-1), "-Infinity"}, {float32(0.1), "0.1"}, {int64(-42), "-42"}, {uint8(7), "7"},
		{json.Number("-0"), "0"}, {json.Number("1E3"), "1000.0"}, {json.Number("1e400"), "Infinity"}, {json.Number("-1.50"), "-1.5"},
		{json.Number("12345678901234567890"), "12345678901234567890"},
	} {
		if got, ok := numberLiteral(c.value); !ok || got != c.want {
			t.Errorf("numberLiteral(%v) = %q, %v, not %q", c.value, got, ok, c.want)
		}
	}
	if _, ok := numberLiteral(json.Number("12abc")); ok {
		t.Errorf("an invalid JSON number was read as a number")
	}
	if got, want := pyDumps(Structured("", map[string]any{"bad": json.Number("12abc"), "port": 8080.0})), `{"bad": "12abc", "port": 8080.0}`; got != want {
		t.Errorf("Structured serialized as %s, not %s", got, want)
	}
	profile := "structured-floats"
	t.Cleanup(func() { Forget(profile) })
	Fill(profile, "1234.0")
	got := Structured(profile, map[string]any{"value": 1234.0, "written": json.Number("1.234e3"), "port": 8080.0})
	if want := map[string]any{"value": "***", "written": "***", "port": 8080.0}; !reflect.DeepEqual(got, want) {
		t.Errorf("a float held as Python writes it gave %v, not %v", got, want)
	}
}

// Bare numbers under credential keys are masked in JSON, in JSON inside a JSON string and in a Python mapping repr, while counts stay and
// the JSON stays parseable; a key whose opening run of backslashes is longer than its closing one is masked at the depth it has; and a run
// of backslashes is read in time linear in its length
func TestTextMasksBareNumericCredentialFields(t *testing.T) {
	const fields = `{"api_key": 918273645546372819, "DB_PASSWORD": 123456, "max_tokens": 4096, "token_count": 7}`
	nested := `{"output": "` + jsonText(fields, false) + `"}`
	const repr = `{'api_key': 918273645546372819, 'DB_PASSWORD': 123456, 'max_tokens': 4096, 'token_count': 7}`
	maxTokens, tokenCount := regexp.MustCompile(`max_tokens\\*["']: 4096\b`), regexp.MustCompile(`token_count\\*["']: 7\b`)
	for _, text := range []string{fields, nested, repr} {
		out := Text("", text, Mode{Force: true})
		if strings.Contains(out, "918273645546372819") || strings.Contains(out, "123456") || !maxTokens.MatchString(out) ||
			!tokenCount.MatchString(out) {
			t.Errorf("Text(%q) gave %q", text, out)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(Text("", fields, Mode{Force: true})), &parsed); err != nil || parsed["max_tokens"] != 4096.0 {
		t.Errorf("the masked JSON reads as %v, %v", parsed, err)
	}
	for _, text := range []string{`\\\"api_key\": 918273645546372819`, `x\\"api_key\": 918273645546372819`, `{\"api_key\": 918273645546372819}`} {
		out := Text("", text, Mode{Force: true})
		if strings.Contains(out, "918273645546372819") || !strings.HasSuffix(out, `\"***\"`) && !strings.HasSuffix(out, `\"***\"}`) {
			t.Errorf("Text(%q) gave %q", text, out)
		}
	}
	backslashes := strings.Repeat(`\`, 100000) + ":"
	linearRun(t, "every pass over a run of 100,000 backslashes", func() { Text("", backslashes, Mode{Force: true}) })
}
