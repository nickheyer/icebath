package redact

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A PEM shaped key of lines body lines of 64 base64 characters, made as upstream's tests make it, and its body lines: not a real key
func sourceKey(label, kind string, lines int) (string, []string) {
	var blob []byte
	for i := range lines {
		sum := sha512.Sum512([]byte(label + strconv.Itoa(i)))
		blob = append(blob, sum[:]...)
	}
	encoded := base64.StdEncoding.EncodeToString(blob)
	body := make([]string, lines)
	for i := range body {
		body[i] = encoded[i*64 : (i+1)*64]
	}
	dashes := strings.Repeat("-", 5)
	return strings.Join(slices.Concat([]string{dashes + "BEGIN " + kind + dashes}, body, []string{dashes + "END " + kind + dashes}), "\n"), body
}

// The sets of a profile are read in the order they were first registered, as Python's dict keeps them: a publish again keeps the place of
// its set, a set taken away and published again comes last, and values of one length that overlap are replaced in that order
func TestSourcesAreReadInTheOrderTheirSetsCame(t *testing.T) {
	profile := shapeProfile(t)
	Publish(profile, "z-first", map[string]string{"A_TOKEN": "Abcd1234Efgh"}, Least)
	Publish(profile, "a-second", map[string]string{"B_TOKEN": "Wxyz9876Qrst"}, Least)
	first := []string{"Abcd1234Efgh", "Wxyz9876Qrst"}
	if got := Sources(profile); !slices.Equal(got, first) {
		t.Errorf("Sources gave %q, not %q", got, first)
	}
	Publish(profile, "z-first", map[string]string{"A_TOKEN": "Abcd1234Efgh"}, Least)
	if got := Sources(profile); !slices.Equal(got, first) {
		t.Errorf("a publish again moved its set: %q", got)
	}
	Publish(profile, "z-first", nil, Least)
	Publish(profile, "z-first", map[string]string{"A_TOKEN": "Abcd1234Efgh"}, Least)
	if got, want := Sources(profile), []string{"Wxyz9876Qrst", "Abcd1234Efgh"}; !slices.Equal(got, want) {
		t.Errorf("a set published again after it was taken away gave %q, not %q", got, want)
	}
	renamed := profile + "-renamed"
	t.Cleanup(func() { Forget(renamed) })
	Rename(profile, renamed)
	if got, want := Sources(renamed), []string{"Wxyz9876Qrst", "Abcd1234Efgh"}; !slices.Equal(got, want) {
		t.Errorf("a renamed profile reads its sets as %q, not %q", got, want)
	}
	overlap := profile + "-overlap"
	t.Cleanup(func() { Forget(overlap) })
	Publish(overlap, "sudo-password:0123456789abcdef", map[string]string{"SUDO_PASSWORD": "hunter2x"}, KnownLeast)
	Publish(overlap, SourcesOrigin, map[string]string{"DB_PASSWORD": "unter2xy"}, Least)
	if got, want := Filled(overlap, "hunter2xy"), SourceMark+"y"; got != want {
		t.Errorf("overlapping values of one length gave %q, not %q", got, want)
	}
	if got, want := sourcesAny(), Sources(overlap); !slices.Equal(got[len(got)-len(want):], want) {
		t.Errorf("the sets of every profile read the last set as %q, not %q", got, want)
	}
}

// A value is read as JSON the way Python's json.loads reads it, NaN, Infinity, -Infinity and numbers of any size included, so the body
// lines of a key in it register as decoded, an escaped slash read as a slash
func TestPublishReadsJSONAsPythonDoes(t *testing.T) {
	for _, c := range []struct {
		text string
		ok   bool
	}{
		{`{"a": NaN, "b": [Infinity, -Infinity], "c": 1e400, "s": "NaN Infinity"}`, true},
		{" [1, 2] \n", true},
		{`{"a": 1} x`, false},
		{`{"a": 1}}`, false},
		{`-NaN`, false},
		{`1NaN`, false},
		{``, false},
	} {
		if _, ok := pyJSON(c.text); ok != c.ok {
			t.Errorf("pyJSON(%q) read it: %v, not %v", c.text, ok, c.ok)
		}
	}
	decoded, _ := pyJSON(`{"s": "NaN \"Infinity\"", "c": 1e400}`)
	if m, _ := decoded.(map[string]any); m["s"] != `NaN "Infinity"` || m["c"] != json.Number("1e400") {
		t.Errorf("pyJSON gave %v", decoded)
	}
	const line = "Zq8x/R2vT9pL4mN7kQwErTyUiOpAsDfGh"
	value := `{"ratio": NaN, "size": 1e400, "private_key": "-----BEGIN PRIVATE KEY-----\n` + strings.ReplaceAll(line, "/", `\/`) +
		`\n-----END PRIVATE KEY-----\n"}`
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"SVC_SECRET": value}, Least)
	shapeLeaks(t, Filled(profile, "sed -n 2p: "+line), line)
}

// Upstream's case of a source that applies two keys and eighty tokens to a profile that then has sixty four vault fills: no shell
// pipeline over the environment shows a body line of a key, and another profile's output is never scrubbed of them
func TestAppliedKeyLinesStayMaskedPastAnyNumberOfValuesAndFills(t *testing.T) {
	sshKey, sshBody := sourceKey("ssh", "OPENSSH PRIVATE KEY", 6)
	rsaKey, rsaBody := sourceKey("rsa", "RSA PRIVATE KEY", 25)
	body := slices.Concat(sshBody, rsaBody)
	secrets := map[string]string{"SSH_KEY": sshKey, "RSA_KEY": rsaKey}
	for i := range 80 {
		sum := sha256.Sum256([]byte(strconv.Itoa(i)))
		secrets[fmt.Sprintf("SVC%d_API_TOKEN", i)] = hex.EncodeToString(sum[:])[:32]
	}
	profile := shapeProfile(t)
	other := profile + "-other"
	t.Cleanup(func() { Forget(other) })
	Publish(profile, SourcesOrigin, secrets, Least)
	for i := range 64 {
		Fill(profile, fmt.Sprintf("%06d", i))
	}
	var env, unkeyed, names, unarmored []string
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		env = append(env, strings.Split(name+"="+secrets[name], "\n")...)
	}
	env = append(env, "PATH=/usr/bin")
	sorted := slices.Sorted(slices.Values(env))
	for _, line := range sorted {
		if !strings.Contains(strings.ToLower(line), "key") {
			unkeyed = append(unkeyed, line)
		}
	}
	for _, line := range env {
		name, _, _ := strings.Cut(line, "=")
		names = append(names, name)
		if !strings.Contains(line, "BEGIN") && !strings.Contains(line, "END") {
			unarmored = append(unarmored, line)
		}
	}
	for command, lines := range map[string][]string{"env": env, "env | sort": sorted, "env | sort | grep -v -i key": unkeyed,
		"env | cut -d= -f1": names, "env | grep -v -e BEGIN -e END": unarmored,
		"printenv SSH_KEY | tr -d '\\n'": {strings.ReplaceAll(sshKey, "\n", "")}} {
		shapeLeaks(t, Command(profile, strings.Join(lines, "\n"), command, Mode{Force: true}, nil), body...)
	}
	if got := Text(other, sshBody[0], Mode{}); got != sshBody[0] {
		t.Errorf("another profile's output lost a body line it does not hold: %q", got)
	}
}

// Upstream's case of ordinary settings and the lines of a service account file a source applies beside a key: none of them is scrubbed
// anywhere, while the key still registers
func TestOrdinaryConfigAndNonKeyLinesStayUnmasked(t *testing.T) {
	saKey, _ := sourceKey("sa", "PRIVATE KEY", 4)
	sshKey, sshBody := sourceKey("ssh", "OPENSSH PRIVATE KEY", 6)
	account, err := json.MarshalIndent(map[string]string{"type": "service_account", "project_id": "myapp-prod", "private_key": saKey + "\n",
		"token_uri": "https://oauth2.googleapis.com/token"}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"AWS_REGION": "eu-central-1", "PROJECT_DIR": "/home/user/projects/myapp",
		"API_BASE": "https://api.example.com/v1", "APP_VERSION": "v2.14.0-beta", "APP_NAME": "Payments Service 2",
		"GOOGLE_CREDENTIALS": string(account), "SSH_KEY": sshKey}, Least)
	text := strings.Join([]string{"region eu-central-1 ok", "cd /home/user/projects/myapp", "curl https://api.example.com/v1/users",
		"release v2.14.0-beta", "Payments Service 2", `  "type": "service_account",`, `  "token_uri": "https://oauth2.googleapis.com/token"`,
		`  "project_id": "myapp-prod",`}, "\n")
	if got := Text(profile, text, Mode{Force: true}); got != text {
		t.Errorf("ordinary settings and lines of a service account file changed to %q", got)
	}
	shapeLeaks(t, Text(profile, "x "+sshBody[0], Mode{}), sshBody[0])
}

// Upstream's case of a key a source stops supplying and then supplies rotated: the old key's lines are no longer scrubbed, the new one's are
func TestARevokedKeyIsUnmaskedAndItsReplacementMasked(t *testing.T) {
	sshKey, sshBody := sourceKey("ssh", "OPENSSH PRIVATE KEY", 6)
	rotated, rotatedBody := sourceKey("rotated", "OPENSSH PRIVATE KEY", 6)
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"SSH_KEY": sshKey}, Least)
	shapeLeaks(t, Text(profile, sshBody[1], Mode{}), sshBody[1])
	Publish(profile, SourcesOrigin, map[string]string{"DEBUG_MODE": "verbose"}, Least)
	if got := Text(profile, sshBody[1], Mode{}); got != sshBody[1] {
		t.Errorf("a revoked key's line is still scrubbed: %q", got)
	}
	Publish(profile, SourcesOrigin, map[string]string{"SSH_KEY": rotated}, Least)
	if got := Text(profile, sshBody[1], Mode{}); got != sshBody[1] {
		t.Errorf("the line of the key before the rotation is still scrubbed: %q", got)
	}
	shapeLeaks(t, Text(profile, rotatedBody[1], Mode{}), rotatedBody[1])
}

// Upstream's case of a service account file, compact and pretty, whose key is escaped text inside one JSON string: once something
// decodes it and prints its lines, no body line shows, and the project's name stays readable
func TestServiceAccountKeyLinesNeverLeakOnceDecoded(t *testing.T) {
	rsaKey, rsaBody := sourceKey("rsa", "RSA PRIVATE KEY", 25)
	fields := map[string]string{"type": "service_" + "account", "project_id": "demo-project", "private_key": rsaKey + "\n",
		"client_email": "svc@demo-project.iam.example"}
	compact, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	pretty, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	profile := shapeProfile(t)
	for _, account := range [][]byte{compact, pretty} {
		Publish(profile, SourcesOrigin, map[string]string{"GOOGLE_APPLICATION_CREDENTIALS_JSON": string(account)}, Least)
		var decoded map[string]string
		if err := json.Unmarshal(account, &decoded); err != nil {
			t.Fatal(err)
		}
		var shown []string
		for _, line := range strings.Split(decoded["private_key"], "\n") {
			if !strings.Contains(line, "PRIVATE") {
				shown = append(shown, line)
			}
		}
		shapeLeaks(t, Text(profile, strings.Join(shown, "\n"), Mode{Force: true}), rsaBody...)
		if got := Text(profile, "demo-project", Mode{Force: true}); got != "demo-project" {
			t.Errorf("the project's name became %q", got)
		}
	}
}

// Upstream's case of a short multi-line value: its form with the line breaks taken out is too short to tell from words, so it never
// registers
func TestAShortMultiLineValueDoesNotRegisterItsJoinedForm(t *testing.T) {
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"REGION_LIST_SECRET": "us-east\neu-west"}, Least)
	const text = "deploy to us-easteu-west later"
	if got := Text(profile, text, Mode{Force: true}); got != text {
		t.Errorf("the joined form of a short value became a scrub: %q", got)
	}
}

// Upstream's case of a key held in JSON with a second layer of escapes: the decoded string still has literal \n, and a consumer that
// expands them before printing lines shows no body line
func TestAKeyWithLiteralLineBreakEscapesMasksItsDecodedBody(t *testing.T) {
	rsaKey, rsaBody := sourceKey("rsa", "RSA PRIVATE KEY", 25)
	value, err := json.Marshal(map[string]string{"private_key": strings.ReplaceAll(rsaKey, "\n", `\n`)})
	if err != nil {
		t.Fatal(err)
	}
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"GOOGLE_APPLICATION_CREDENTIALS_JSON": string(value)}, Least)
	var decoded map[string]string
	if err := json.Unmarshal(value, &decoded); err != nil {
		t.Fatal(err)
	}
	var body []string
	for _, line := range strings.Split(strings.ReplaceAll(decoded["private_key"], `\n`, "\n"), "\n") {
		if !strings.Contains(line, "PRIVATE KEY") {
			body = append(body, line)
		}
	}
	shapeLeaks(t, Text(profile, strings.Join(body, "\n"), Mode{Force: true}), rsaBody...)
}

// Upstream's case of one profile holding a word, by its vault or its sources, while another profile publishes a setting holding that word:
// the setting is weighed by its shapes alone, never by what another profile holds, so it registers nothing
func TestAnotherProfilesValuesDoNotClassifyThisProfilesConfig(t *testing.T) {
	const path = "/srv/workspace/project"
	for _, registry := range []string{"source", "vault"} {
		profile := shapeProfile(t) + "-" + registry
		other := profile + "-other"
		t.Cleanup(func() {
			Forget(profile)
			Forget(other)
		})
		if registry == "vault" {
			Fill(profile, "workspace")
		} else {
			Publish(profile, SourcesOrigin, map[string]string{"DB_PASSWORD": "workspace"}, Least)
		}
		shapeLeaks(t, Text(profile, path, Mode{}), "workspace")
		Publish(other, SourcesOrigin, map[string]string{"PROJECT_DIR": path}, Least)
		if got := Filled(other, path); got != path {
			t.Errorf("with the %s registry of another profile live, the setting became a scrub: %q", registry, got)
		}
		if got := Sources(other); len(got) != 0 {
			t.Errorf("with the %s registry of another profile live, the setting registered %q", registry, got)
		}
	}
}

// Upstream's cases of the values a source applied leaving every path of their profile: the output of printenv, any text with the switch
// of the profile off while the shapes follow the switch, and a set published again replacing the one before it
func TestSourceValuesLeaveEveryPathOfTheirProfileWhateverTheSwitch(t *testing.T) {
	const opaque, dsn = "mxq7Tpl2vRw9Kd", "postgres://reporting:Vb8wqLr2@db.internal:5432/prod"
	key := "sk-proj-" + "abcdefghijklmnopqrstuvwx1234"
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"VENDOR_TOKEN": opaque, "DATABASE_URL": dsn, "DEBUG": "true"}, Least)
	dump := "VENDOR_TOKEN=" + opaque + "\nDATABASE_URL=" + dsn + "\nDEBUG=true\nvalue alone: " + opaque
	out := Command(profile, dump, "printenv", Mode{}, nil)
	shapeLeaks(t, out, opaque, dsn)
	shapeKeeps(t, out, "DEBUG=true")
	off := Text(profile, "bare "+opaque+" key "+key, Mode{Off: true})
	shapeLeaks(t, off, opaque)
	shapeKeeps(t, off, key)
	Publish(profile, SourcesOrigin, map[string]string{"VENDOR_TOKEN": opaque}, Least)
	Publish(profile, SourcesOrigin, map[string]string{"OTHER_SECRET": "Zr4kWq8mNp2x"}, Least)
	if got, want := Text(profile, opaque+" Zr4kWq8mNp2x", Mode{}), opaque+" "+SourceMark; got != want {
		t.Errorf("a set published again gave %q, not %q", got, want)
	}
}
