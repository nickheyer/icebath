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

// sourceKey builds a deterministic synthetic PEM key with 64-character base64 body lines.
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

// Published sets preserve initial registration order on republish, move to the end after removal, and preserve ties in order.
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
		t.Errorf("republish changed order: %q", got)
	}
	Publish(profile, "z-first", nil, Least)
	Publish(profile, "z-first", map[string]string{"A_TOKEN": "Abcd1234Efgh"}, Least)
	if got, want := Sources(profile), []string{"Wxyz9876Qrst", "Abcd1234Efgh"}; !slices.Equal(got, want) {
		t.Errorf("re-added set gave %q, want %q", got, want)
	}
	renamed := profile + "-renamed"
	t.Cleanup(func() { Forget(renamed) })
	Rename(profile, renamed)
	if got, want := Sources(renamed), []string{"Wxyz9876Qrst", "Abcd1234Efgh"}; !slices.Equal(got, want) {
		t.Errorf("renamed profile Sources = %q, want %q", got, want)
	}
	overlap := profile + "-overlap"
	t.Cleanup(func() { Forget(overlap) })
	Publish(overlap, "sudo-password:0123456789abcdef", map[string]string{"SUDO_PASSWORD": "hunter2x"}, KnownLeast)
	Publish(overlap, SourcesOrigin, map[string]string{"DB_PASSWORD": "unter2xy"}, Least)
	if got, want := Filled(overlap, "hunter2xy"), SourceMark+"y"; got != want {
		t.Errorf("overlapping values of one length gave %q, not %q", got, want)
	}
	if got, want := sourcesAny(), Sources(overlap); !slices.Equal(got[len(got)-len(want):], want) {
		t.Errorf("sourcesAny trailing entries = %q, want %q", got, want)
	}
}

// pyJSON matches Python json.loads (handling NaN, Infinity, -Infinity, and huge numbers) and extracts escaped PEM key lines.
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
			t.Errorf("pyJSON(%q) ok = %v, want %v", c.text, ok, c.ok)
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

// Published PEM key body lines remain masked across shell pipelines and 64 vault fills without affecting other profiles.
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
		t.Errorf("other profile scrubbed unowned key line: %q", got)
	}
}

// Ordinary config settings and non-secret service account JSON fields stay unmasked while companion PEM keys still register.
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
		t.Errorf("ordinary settings or service account fields were modified: %q", got)
	}
	shapeLeaks(t, Text(profile, "x "+sshBody[0], Mode{}), sshBody[0])
}

// Revoked keys stop scrubbing old body lines while newly rotated keys take effect immediately.
func TestARevokedKeyIsUnmaskedAndItsReplacementMasked(t *testing.T) {
	sshKey, sshBody := sourceKey("ssh", "OPENSSH PRIVATE KEY", 6)
	rotated, rotatedBody := sourceKey("rotated", "OPENSSH PRIVATE KEY", 6)
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"SSH_KEY": sshKey}, Least)
	shapeLeaks(t, Text(profile, sshBody[1], Mode{}), sshBody[1])
	Publish(profile, SourcesOrigin, map[string]string{"DEBUG_MODE": "verbose"}, Least)
	if got := Text(profile, sshBody[1], Mode{}); got != sshBody[1] {
		t.Errorf("revoked key line is still scrubbed: %q", got)
	}
	Publish(profile, SourcesOrigin, map[string]string{"SSH_KEY": rotated}, Least)
	if got := Text(profile, sshBody[1], Mode{}); got != sshBody[1] {
		t.Errorf("pre-rotation key line is still scrubbed: %q", got)
	}
	shapeLeaks(t, Text(profile, rotatedBody[1], Mode{}), rotatedBody[1])
}

// Compact and pretty-printed service account JSON keys register decoded PEM body lines while keeping project names readable.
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
			t.Errorf("project name was modified: %q", got)
		}
	}
}

// Short multiline values do not register a newline-joined variant when below the minimum joined length.
func TestAShortMultiLineValueDoesNotRegisterItsJoinedForm(t *testing.T) {
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"REGION_LIST_SECRET": "us-east\neu-west"}, Least)
	const text = "deploy to us-easteu-west later"
	if got := Text(profile, text, Mode{Force: true}); got != text {
		t.Errorf("short multiline joined form was scrubbed: %q", got)
	}
}

// Double-escaped JSON private keys register their expanded PEM body lines.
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

// Values stored for another profile never influence Worth classification for the current profile's settings.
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
			t.Errorf("with %s active on other profile, setting was scrubbed: %q", registry, got)
		}
		if got := Sources(other); len(got) != 0 {
			t.Errorf("with %s active on other profile, setting registered %q", registry, got)
		}
	}
}

// Published source values scrub across printenv, Mode.Off (while shape rules respect Mode.Off), and origin replacements.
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
		t.Errorf("republished set gave %q, want %q", got, want)
	}
}
