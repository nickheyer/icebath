package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

// Fails the test for each secret the text still holds
func shapeLeaks(t *testing.T, out string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(out, secret) {
			t.Errorf("%q is left in %q", secret, out)
		}
	}
}

// Fails the test for each part the text no longer holds
func shapeKeeps(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(out, part) {
			t.Errorf("%q is missing from %q", part, out)
		}
	}
}

// A profile of its own for a test of held values, its values dropped when the test ends
func shapeProfile(t *testing.T) string {
	t.Helper()
	profile := "shapes-" + t.Name()
	t.Cleanup(func() { Forget(profile) })
	return profile
}

// Database addresses that carry the password in the query have it masked, the password only form redis://:pw@host too, and the
// password of user info stops before a later scheme
func TestShapesMasksDatabaseQueryPasswordsAndPasswordOnlyAddresses(t *testing.T) {
	for _, c := range []struct{ text, want string }{
		{"postgresql://db:5432/app?user=app&password=Zq7x9LmP2kk", "postgresql://db:5432/app?user=app&password=***"},
		{"jdbc:postgresql://db/app?password=Zq7x9LmP2kk&sslmode=require", "jdbc:postgresql://db/app?password=***&sslmode=require"},
		{"jdbc:mysql://db:3306/app?user=app&password=Zq7x9LmP2kk&useSSL=true", "jdbc:mysql://db:3306/app?user=app&password=***&useSSL=true"},
		{"url = 'jdbc:mariadb://db/app?user=app&PWD=Zq7x9LmP2kk'", "url = 'jdbc:mariadb://db/app?user=app&PWD=***'"},
		{"postgresql+psycopg2://db/app?user=app&password=Zq7x9LmP2kk", "postgresql+psycopg2://db/app?user=app&password=***"},
		{"mongodb+srv://cluster.example.net/app?password=Zq7x9LmP2kk", "mongodb+srv://cluster.example.net/app?password=***"},
		{"mysql://db/app?user=app&passwd=Zq7x9LmP2kk", "mysql://db/app?user=app&passwd=***"},
		{"postgresql://db/app?sslmode=verify-full&sslpassword=Zq7x9LmP2kk", "postgresql://db/app?sslmode=verify-full&sslpassword=***"},
		{"mysql://db/app?password=first1&password=second2", "mysql://db/app?password=***&password=***"},
		{"postgresql://db/app?application_name=O'Reilly&password=Zq7x9LmP2kk", "postgresql://db/app?application_name=O'Reilly&password=***"},
		{"postgresql://db/app?password=Zq7x9;LmP2kk&sslmode=require", "postgresql://db/app?password=***&sslmode=require"},
		{"postgres://appuser:S3cretPassw0rd@db:5432/prod", "postgres://appuser:***@db:5432/prod"},
	} {
		if got := Shapes(c.text, Mode{Force: true}); got != c.want {
			t.Errorf("Shapes(%q) gave %q, not %q", c.text, got, c.want)
		}
	}
	for _, text := range []string{
		"postgresql://db/app?user=app&password=${DB_PASSWORD}",
		"postgresql://db/app?user=app&password=",
		"postgresql://db/app?user=app&passwordless=1",
		"postgresql://db/app?sslmode=require",
		"https://example.com/login?user=app&password=Zq7x9LmP2kk",
		`{"db":"postgresql://h/app?sslmode=require","login":"https://example.com/login?password=Zq7x9LmP2kk"}`,
		"<postgresql://h/app?sslmode=require><https://example.com/login?password=Zq7x9LmP2kk>",
		"postgresql://db/app?password={{ .Values.db.password }}",
		"postgres://localhost/test?password=${{ secrets.PG_PASSWORD }}",
		`f"postgresql://h/app?password={cfg['pw']}"`,
		"For auth use `redis://:<password>@host:6379` or `redis://:${REDIS_PASSWORD}@host`.",
		"https://example.com:8443/path",
		"redis://cache.internal:6379/0",
		"COMPASS=north",
	} {
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	for _, text := range []string{
		"redis://:S3cretPassw0rd@cache.internal:6379/0",
		"mongodb://:S3cretPassw0rd@mongo:27017/app",
		"amqp://:S3cretPassw0rd@rabbit:5672",
		"rediss://:S3cretPassw0rd@cache.upstash.io:6380",
		"amqps://bob:S3cretPassw0rd@mq.cloudamqp.com/vhost",
		"redis://:$S3cretPassw0rd@cache:6379",
		"redis://:<S3cretPassw0rd>@cache:6379",
	} {
		out := Shapes(text, Mode{Force: true})
		shapeLeaks(t, out, "S3cretPassw0rd")
		shapeKeeps(t, out, "@")
	}
	// The password of user info never runs through a later scheme to an @ of another address
	if got := Shapes("postgres://u:p/x?next=redis://c@d", Mode{Force: true}); got != "postgres://u:p/x?next=redis://c@d" {
		t.Errorf("a password ran through a later scheme: %q", got)
	}
	// Repeated scheme starts are read once each
	for _, unit := range []string{"redis://:", "redis://u:"} {
		text := strings.Repeat(unit, 100_000/len(unit))
		Shapes(text, Mode{Force: true})
	}
}

// An Authorization header in any casing has its credential masked and its name and scheme kept
func TestShapesMasksMixedCaseAuthorization(t *testing.T) {
	const secret = "SyntheticOpaqueCredential92837465"
	for _, name := range []string{"aUtHoRiZaTiOn", "pRoXy-AuThOrIzAtIoN", "AUTHORIZATION", "authorization"} {
		for _, scheme := range []string{"Bearer", "Basic"} {
			out := Shapes(name+": "+scheme+" "+secret, Mode{})
			shapeLeaks(t, out, secret)
			shapeKeeps(t, out, name+": "+scheme)
		}
	}
	for _, text := range []string{"the authorization model is fully open"} {
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	out := Shapes(`curl -H "Authorization: Bearer sk-abcdef1234567890"`, Mode{})
	shapeLeaks(t, out, "sk-abcdef1234567890")
	if strings.Count(out, `"`) != 2 || !strings.HasSuffix(out, `"`) {
		t.Errorf("the closing quote went into the mask: %q", out)
	}
}

// Keys with the newer vendor prefixes are masked, a token followed by _ or - is masked up to the separator, and lookalikes stay
func TestShapesMasksEveryNewerPrefix(t *testing.T) {
	const sendgridID, sendgridSecret = "q7Zr4Lm9Xc2Vb5Nw8Kd3Hf", "Ab3dE5gH7jK9mN1pQ3sT5vX7zB9dF1hJ3kL5nP7rT9v"
	for _, c := range []struct{ token, body string }{
		{"GOCSPX-" + "k1fQ7z_P2mX9vLk4n-Rt8wYb1cDf6", "k1fQ7z_P2mX9vLk4n-Rt8wYb1cDf6"},
		{"ya29." + "a0AfH6SMBq7z_P2mX9vLk4n-Rt8wYb1cDf6gHj3sA0", "a0AfH6SMBq7z_P2mX9vLk4n-Rt8wYb1cDf6gHj3sA0"},
		{"ya29.c." + "c0ASRK0GaPq7z_P2mX9vLk4n-Rt8wYb1cDf6gHj3sA0", "c0ASRK0GaPq7z_P2mX9vLk4n-Rt8wYb1cDf6gHj3sA0"},
		{"ya29.d." + "c0AZ4bNpq7z_P2mX9vLk4n-Rt8wYb1cDf6gHj3sA0", "c0AZ4bNpq7z_P2mX9vLk4n-Rt8wYb1cDf6gHj3sA0"},
		{"AQ.Ab8RN6" + strings.Repeat("xY3kQ9zLm2", 5), strings.Repeat("xY3kQ9zLm2", 5)},
		{"1//0" + "gLx7z_P2mX9vLk4n-Rt8wYb1cDf6gHj3sA0qWeRtYuIoP", "gLx7z_P2mX9vLk4n-Rt8wYb1cDf6gHj3sA0qWeRtYuIoP"},
		{"SG." + sendgridID + "." + sendgridSecret, sendgridSecret},
		{"SG." + sendgridID, sendgridID},
		{"tvly-abcd-efghi-A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8S9t0Qz", "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8S9t0Qz"},
		{"tvly-dev-Ab3dE5fG7hJ9kL1mN2pQ4rS6", "E5fG7hJ9kL1m"},
		{"glsa_" + "Q7zR4Lm9Xc2Vb5Nw8Kd3Hf6JtPa0Sg7Y" + "_0123abcd", "Q7zR4Lm9Xc2Vb5Nw8Kd3Hf6JtPa0Sg7Y"},
		{"glc_" + "eyJvIjoiMTIzNDU2IiwibiI6InN0YWNrLXRva2VuIiwiayI6Ilo3cTRMbTlYYzJWYjVOdzgifQ" + "==",
			"eyJvIjoiMTIzNDU2IiwibiI6InN0YWNrLXRva2VuIiwiayI6Ilo3cTRMbTlYYzJWYjVOdzgifQ"},
	} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}} {
			shapeLeaks(t, Shapes("leaked "+c.token+" in output", m), c.body)
		}
	}
	shapeLeaks(t, Shapes("SG."+sendgridID+"."+sendgridSecret, Mode{Force: true}), sendgridID)
	body := strings.Repeat("Ab3", 12)
	for _, prefix := range []string{"ghp_", "npm_", "hf_"} {
		for _, around := range [][2]string{{"", "_SUFFIX"}, {"", "-backup"}, {"x-", "_SUFFIX"}, {"never_", "-backup"}, {"", ".x"}} {
			token := prefix + body
			for _, m := range []Mode{{Force: true}, {Force: true, Read: true}} {
				out := Shapes("value "+around[0]+token+around[1]+" here", m)
				shapeLeaks(t, out, token)
				shapeKeeps(t, out, around[1]+" here")
			}
		}
	}
	for _, c := range [][2]string{
		{"ghp_" + strings.Repeat("A", 40), "_SUFFIX"}, {"gho_" + strings.Repeat("B", 40), "_env"}, {"hf_" + strings.Repeat("C", 20), "_KEY"},
		{"npm_" + strings.Repeat("D", 36), "-token"}, {"xoxb-" + strings.Repeat("E", 24), "_SUFFIX"}, {"AKIA" + strings.Repeat("F", 16), "_TAIL"},
		{"rk_live_" + strings.Repeat("G", 24), "_limited"}, {"gsk_" + strings.Repeat("H", 56), "-prod"},
		{"github_pat_" + strings.Repeat("I", 36), "-env"},
	} {
		out := Shapes("value "+c[0]+c[1]+" here", Mode{Force: true})
		shapeLeaks(t, out, c[0])
		shapeKeeps(t, out, c[1]+" here")
	}
	for _, text := range []string{
		"GOCSPX-short", "ya29.short", "ya29.c.short", "notGOCSPX-" + strings.Repeat("A", 24), "mya29." + strings.Repeat("A", 24),
		"1//refresh", "page 1//0 of 3", "SG.short", "tvly-your-key-here", "pip install tvly-python-client", "glsa_short",
		"glc_config_loader", "ghp_tooshort_x here", "AQ." + strings.Repeat("B", 10), "See the AQ. section for the full project spec.",
		"id AKIA" + strings.Repeat("AB12", 4) + "xyz here", "pip install scikit-learn backup-sk-learn",
	} {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
}

// Key blocks are masked before the prefix pass: a body line that starts like a vendor token neither ends the run of a partial key nor
// keeps the lines after it, and a token next to a block is still masked on its own
func TestShapesMasksKeyBlocksBeforePrefixes(t *testing.T) {
	const line1, line2 = "b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW",
		"gAAAAC3NzaC1lZDI1NTE5AAAAIOx2vKq8xR2vT9pL4mN7kZq8xR2vT9pL4mN7kQAAAJh"
	token := "ghp_" + strings.Repeat("Zq8x", 10)
	head := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + line1 + "\n" + line2 + "\n\ntoken " + token + "\n"
	for _, m := range []Mode{{Force: true}, {Force: true, Read: true}, {Code: true}} {
		out := Shapes(head, m)
		shapeLeaks(t, out, line1, line2, "gAAAAC", token)
		shapeKeeps(t, out, "[REDACTED PRIVATE KEY]", "token ")
	}
	block := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAgAAAAZq8xR2vT9pL4mN7kQ\n-----END RSA PRIVATE KEY-----\n" + token
	out := Shapes(block, Mode{Force: true})
	shapeLeaks(t, out, "MIIEpAIBAAKCAQEA", token)
	shapeKeeps(t, out, "[REDACTED PRIVATE KEY]\nghp_")
	for _, c := range [][2]string{
		{"-----BEGIN PGP PRIVATE KEY BLOCK-----\n\nlQOYBF4kMaterialAAAABBBBCCCCDDDD\n-----END PGP PRIVATE KEY BLOCK-----", "lQOYBF4kMaterialAAAABBBBCCCCDDDD"},
		{"PuTTY-User-Key-File-3: ssh-rsa\nEncryption: none\nPrivate-Lines: 1\nAAAAB3NzaC1yc2ElQOYBF4kMaterialAAAABBBB\n", "lQOYBF4kMaterialAAAABBBB"},
		{"AGE-SECRET-KEY-1LQOYBF4KMATERIALAAAABBBBCCCCDDDD", "LQOYBF4KMATERIALAAAABBBBCCCCDDDD"},
	} {
		out := Shapes(c[0], Mode{Force: true})
		shapeLeaks(t, out, c[1])
		shapeKeeps(t, out, "[REDACTED PRIVATE KEY]")
	}
	blob := "LS0tLS1CRUdJTiBSU0EgUFJJVkFURSBLRVktLS0tLQpNSUlFcEFJQkFBS0NBUUVB" + "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo="
	for _, text := range []string{`"client-key-data": "` + blob + `"`, "client-key-data: " + blob, "kubectl config view --raw | grep key-data " + blob} {
		for _, m := range []Mode{{Force: true}, {Code: true}} {
			shapeLeaks(t, Shapes(text, m), blob)
		}
	}
	// A PEM key given as the value of a connection string key is masked whole before the key pass reads its value
	shapeLeaks(t, Shapes("AccountKey=-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANZq8xR2vT9pL4mN7k\n-----END PRIVATE KEY-----", Mode{Force: true}),
		"Zq8xR2vT9pL4mN7k")
}

// A value a secret source published leaves the tool results of its profile, which the tool result scrub of Filled serves, whatever the
// profile's switch says, while another profile's results keep it
func TestPublishedSourceValueLeavesToolResults(t *testing.T) {
	const opaque = "mxq7Tpl2vRw9Kd"
	const dsn = "postgres://reporting:Vb8wqLr2@db.internal:5432/prod"
	profile, other := shapeProfile(t), shapeProfile(t)+"-other"
	t.Cleanup(func() { Forget(other) })
	Publish(profile, SourcesOrigin, map[string]string{"VENDOR_TOKEN": opaque, "DATABASE_URL": dsn, "DEBUG": "true"}, Least)
	dump := "VENDOR_TOKEN=" + opaque + "\nDATABASE_URL=" + dsn + "\nDEBUG=true\nvalue alone: " + opaque
	for _, out := range []string{Filled(profile, dump), Text(profile, dump, Mode{Off: true}), Text(profile, dump, Mode{}), Text("", dump, Mode{Off: true})} {
		shapeLeaks(t, out, opaque, dsn)
		shapeKeeps(t, out, SourceMark, "DEBUG=true")
	}
	if got := Filled(other, "result "+opaque); got != "result "+opaque {
		t.Errorf("another profile's result lost a value it does not hold: %q", got)
	}
}

// The switch of a profile turned off still scrubs its held values but no credential shape, unless the mode forces it, and an empty profile
// scrubs what every profile holds
func TestTextScrubsHeldValuesWhateverTheSwitch(t *testing.T) {
	profile := shapeProfile(t)
	other := profile + "-other"
	t.Cleanup(func() { Forget(other) })
	token := "ghp_" + strings.Repeat("Zq8x", 10)
	Fill(profile, "vault-filled-passw0rd")
	Publish(other, SourcesOrigin, map[string]string{"VENDOR_TOKEN": "Kq9vRw2mXp7Lt"}, Least)
	text := "typed vault-filled-passw0rd then " + token + " and Kq9vRw2mXp7Lt"
	off := Text(profile, text, Mode{Off: true})
	shapeLeaks(t, off, "vault-filled-passw0rd")
	shapeKeeps(t, off, filledMark, token, "Kq9vRw2mXp7Lt")
	forced := Text(profile, text, Mode{Off: true, Force: true})
	shapeLeaks(t, forced, "vault-filled-passw0rd", token)
	every := Text("", text, Mode{Off: true})
	shapeLeaks(t, every, "vault-filled-passw0rd", "Kq9vRw2mXp7Lt")
	shapeKeeps(t, every, token, filledMark, SourceMark)
	if got := Text(profile, "", Mode{Force: true}); got != "" {
		t.Errorf("an empty text became %q", got)
	}
}

// A publish replaces its own set only: the sources of a profile and the password the terminal hands to sudo are apart, a fresh pull of
// the sources never takes the other away, an empty map takes a set away, and a set is scrubbed for its profile alone
func TestPublishReplacesOneOriginAndKeepsTheOthers(t *testing.T) {
	const opaque, second, typed = "mxq7Tpl2vRw9Kd", "Zr4kWq8mNp2x", "hunt3r"
	profile := shapeProfile(t)
	Publish(profile, SourcesOrigin, map[string]string{"VENDOR_TOKEN": opaque}, Least)
	Publish(profile, SourcesOrigin, map[string]string{"OTHER_SECRET": second}, Least)
	if got := Filled(profile, opaque+" "+second); got != opaque+" "+SourceMark {
		t.Errorf("a republish did not replace the set: %q", got)
	}
	Publish(profile, "sudo-password:0123456789abcdef", map[string]string{"SUDO_PASSWORD": typed}, KnownLeast)
	Publish(profile, SourcesOrigin, map[string]string{"VENDOR_TOKEN": opaque}, Least)
	out := Filled(profile, "stdin "+typed+" and "+opaque+" and "+second)
	shapeLeaks(t, out, typed, opaque)
	shapeKeeps(t, out, second)
	// A short password a source applies stays readable: only a publisher that knows its value lowers the floor
	Publish(profile, SourcesOrigin, map[string]string{"DB_PASSWORD": "s3cr3t"}, Least)
	shapeKeeps(t, Filled(profile, "pw s3cr3t"), "s3cr3t")
	Publish(profile, SourcesOrigin, map[string]string{"DB_PASSWORD": "s3cr3t"}, 1)
	shapeLeaks(t, Filled(profile, "pw s3cr3t"), "s3cr3t")
	Publish(profile, SourcesOrigin, map[string]string{"DB_PASSWORD": "abc"}, 1)
	shapeKeeps(t, Filled(profile, "pw abc"), "abc")
	Publish(profile, SourcesOrigin, nil, Least)
	Publish(profile, "sudo-password:0123456789abcdef", map[string]string{}, KnownLeast)
	if got := Sources(profile); len(got) != 0 {
		t.Errorf("empty publishes left %q", got)
	}
}

// Only a value worth scrubbing everywhere registers: ordinary settings and settings about credentials of a bulk source stay readable,
// secret named values, password names and credential shapes register, with every form a tool prints them in
func TestPublishRegistersOnlyValuesWorthScrubbing(t *testing.T) {
	const opaque = "mxq7Tpl2vRw9Kd"
	profile := shapeProfile(t)
	ordinary := map[string]string{"AWS_REGION": "eu-central-1", "DB_HOST": "db01.internal.example", "PROJECT_DIR": "/srv/app2/work",
		"MODEL": "vendor/model-a", "AUTH_MODE": "password", "AUTH_PROVIDER": "localhost", "SECRET_BACKEND": "bitwarden",
		"API_KEY_HEADER": "Authorization", "AUTH_HOST": "auth-server-01.example.com"}
	secrets := map[string]string{"VENDOR_TOKEN": opaque, "DB_PASSWORD": "correcthorse", "MYSQL_PWD": "rootpassword", "SSHPASS": "sunflowers"}
	values := map[string]string{}
	for name, value := range ordinary {
		values[name] = value
	}
	for name, value := range secrets {
		values[name] = value
	}
	Publish(profile, SourcesOrigin, values, Least)
	text := "eu-central-1 db01.internal.example /srv/app2/work vendor/model-a use password auth on localhost via bitwarden; " +
		"Authorization at auth-server-01.example.com"
	if got := Filled(profile, text); got != text {
		t.Errorf("ordinary settings became a scrub: %q", got)
	}
	for _, value := range secrets {
		shapeLeaks(t, Filled(profile, "x "+value), value)
	}
	longer := opaque + "Xy9"
	Publish(profile, SourcesOrigin, map[string]string{"API_KEY": "k3y-42", "VENDOR_TOKEN": opaque, "SVC_TOKEN": longer,
		"SVC_CERT": "line-one\nline-two", "SVC_NOTE": "line-one\nline"}, Least)
	if got := Filled(profile, "port k3y-42"); got != "port k3y-42" {
		t.Errorf("a six character value became a scrub: %q", got)
	}
	if got := Filled(profile, "x "+longer); got != "x "+SourceMark {
		t.Errorf("a value holding a shorter one was not masked whole: %q", got)
	}
	shapeLeaks(t, Filled(profile, "cert line-one\nline-two"), "line-two")
	shapeKeeps(t, Filled(profile, "joined line-oneline here"), "line-oneline")
	value := `Qw3"rT9\yU7iO1p`
	Publish(profile, SourcesOrigin, map[string]string{"API_SECRET": value}, Least)
	wire, err := json.Marshal(map[string]string{"out": "pw " + value})
	if err != nil {
		t.Fatal(err)
	}
	out := Filled(profile, string(wire))
	shapeLeaks(t, out, "yU7iO1p")
	shapeKeeps(t, out, SourceMark)
	// A value with non-ASCII characters is matched as JSON writes it with them escaped and as it writes them raw
	Publish(profile, SourcesOrigin, map[string]string{"API_SECRET": "pässwört-Zq8x"}, Least)
	shapeLeaks(t, Filled(profile, `{"pw": "p\u00e4ssw\u00f6rt-Zq8x"} and pässwört-Zq8x`), "Zq8x")
}

// A key a source applies registers each line of its body, also when the key sits in a JSON value with escaped line breaks, so a tool
// that prints part of it leaks no line; ordinary lines of that JSON stay readable
func TestPublishRegistersTheLinesOfAKey(t *testing.T) {
	profile := shapeProfile(t)
	const body1, body2 = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7", "Zq8xR2vT9pL4mN7kQwErTyUiOpAsDfGhJkLzXcVbNm0123456789"
	key := "-----BEGIN PRIVATE KEY-----\n" + body1 + "\n" + body2 + "\n-----END PRIVATE KEY-----\n"
	account, err := json.Marshal(map[string]string{"type": "service_account", "project_id": "demo-project", "private_key": key})
	if err != nil {
		t.Fatal(err)
	}
	Publish(profile, SourcesOrigin, map[string]string{"SVC_KEY": key}, Least)
	for _, printed := range []string{body1, body2, "sed -n 2p: " + body2} {
		shapeLeaks(t, Filled(profile, printed), body1, body2)
	}
	Publish(profile, SourcesOrigin, map[string]string{"GOOGLE_CREDENTIALS": string(account)}, Least)
	pretty, err := json.MarshalIndent(map[string]string{"type": "service_account", "project_id": "demo-project", "private_key": key}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	for _, printed := range []string{string(account), string(pretty), body2, strings.ReplaceAll(string(account), `\n`, "\n")} {
		out := Filled(profile, printed)
		shapeLeaks(t, out, body1, body2)
	}
	shapeKeeps(t, Filled(profile, string(pretty)), "demo-project", "service_account")
}

// Worth weighs a value by its name and shape the way the secret sources do
func TestWorth(t *testing.T) {
	for _, c := range []struct {
		name, value string
		least       int
		want        bool
	}{
		{"VENDOR_TOKEN", "mxq7Tpl2vRw9Kd", Least, true},
		{"VENDOR_TOKEN", "  mxq7Tpl2vRw9Kd  ", Least, true},
		{"API_KEY", "k3y-42", Least, false},
		{"SUDO_PASSWORD", "hunt3r", KnownLeast, true},
		{"DB_PASSWORD", "correcthorse", Least, true},
		{"PGPASSWORD", "correcthorse", Least, true},
		{"MYSQL_PWD", "rootpassword", Least, true},
		{"SSHPASS", "sunflowers", Least, true},
		{"AUTH_MODE", "password", Least, false},
		{"AUTH_HOST", "auth-server-01.example.com", Least, false},
		{"AWS_REGION", "eu-central-1", Least, false},
		{"DATABASE_URL", "postgres://reporting:Vb8wqLr2@db.internal:5432/prod", Least, true},
		{"NOTES", "first line\nsecond line", Least, true},
		{"GREETING", "hello there friend", Least, false},
		{"TOKEN_HOLDER", "ghp_" + strings.Repeat("Zq8x", 10), Least, true},
	} {
		if got := Worth(c.name, c.value, c.least); got != c.want {
			t.Errorf("Worth(%q, %q, %d) = %v, not %v", c.name, c.value, c.least, got, c.want)
		}
	}
}

// Held gives the vault values and then the source values of a profile, merged longest first with ties in that order, each with its mark;
// FilledOf gives the vault values alone, longest first
func TestHeldMergesVaultAndSourcesLongestFirst(t *testing.T) {
	profile := shapeProfile(t)
	Fill(profile, "vault-8ch")
	Fill(profile, "vault-much-longer-value")
	Publish(profile, SourcesOrigin, map[string]string{"A_TOKEN": "Src7Zq8xPm2", "B_TOKEN": "src-much-longer-value-Zq8x9"}, Least)
	want := []Value{
		{"src-much-longer-value-Zq8x9", SourceMark},
		{"vault-much-longer-value", filledMark},
		{"Src7Zq8xPm2", SourceMark},
		{"vault-8ch", filledMark},
	}
	got := Held(profile)
	if len(got) != len(want) {
		t.Fatalf("Held gave %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Held gave %q at %d, not %q", got[i], i, want[i])
		}
	}
	if vault := FilledOf(profile); len(vault) != 2 || vault[0] != "vault-much-longer-value" || vault[1] != "vault-8ch" {
		t.Errorf("FilledOf gave %q", vault)
	}
}

// Deleting a profile drops its source sets and renaming one moves them, so no profile ever scrubs with another's values
func TestForgetAndRenameMoveSourceSets(t *testing.T) {
	profile := shapeProfile(t)
	renamed := profile + "-renamed"
	t.Cleanup(func() { Forget(renamed) })
	Fill(profile, "vault-filled-passw0rd")
	Publish(profile, SourcesOrigin, map[string]string{"VENDOR_TOKEN": "mxq7Tpl2vRw9Kd"}, Least)
	Rename(profile, renamed)
	if got := Held(profile); len(got) != 0 {
		t.Errorf("the old name still holds %q", got)
	}
	shapeLeaks(t, Filled(renamed, "mxq7Tpl2vRw9Kd vault-filled-passw0rd"), "mxq7Tpl2vRw9Kd", "vault-filled-passw0rd")
	Rename(renamed, renamed)
	if got := Held(renamed); len(got) != 2 {
		t.Errorf("renaming a profile to its own name changed what it holds: %q", got)
	}
	Forget(renamed)
	if got := Held(renamed); len(got) != 0 {
		t.Errorf("a deleted profile still holds %q", got)
	}
}

// JSON forms of a value are those Python's json.dumps writes, with and without ensure_ascii
func TestJSONTextWritesStringsAsPythonDoes(t *testing.T) {
	value := "a\"b\\c\n\t\x01é\U0001F600\x7f/<"
	if got, want := jsonText(value, true), `a\"b\\c\n\t\u0001\u00e9\ud83d\ude00\u007f/<`; got != want {
		t.Errorf("jsonText(ascii) gave %q, not %q", got, want)
	}
	if got, want := jsonText(value, false), `a\"b\\c\n\t\u0001é`+"\U0001F600\x7f/<"; got != want {
		t.Errorf("jsonText gave %q, not %q", got, want)
	}
}

// The display masks take every control and invisible character out of what they show
func TestDisplayStripsControls(t *testing.T) {
	for _, c := range []struct{ value, want string }{
		{"ab\ncd0123456789zzzz", "abcd...zzzz"},
		{"abcd0123456789zz\u0085q", "abcd...9zzq"},
		{"abcdef0123456789zzzz", "abcd...zzzz"},
		{"\n\u0085\u200b", ""},
		{"short", "***"},
	} {
		if got := Short(c.value); got != c.want {
			t.Errorf("Short(%q) = %q, not %q", c.value, got, c.want)
		}
	}
	if got := Display("\n\u0085\u200b", 4, 4, 12, "***", "(not set)"); got != "(not set)" {
		t.Errorf("Display gave %q for a value of controls only", got)
	}
	if got := Ends(""); got != "***" {
		t.Errorf("Ends gave %q for nothing", got)
	}
	if got := Ends("sk-proj-abc123def456ghi789jkl012"); got != "sk-pro...l012" {
		t.Errorf("Ends gave %q", got)
	}
}

// Holds tells a credential from what is only personal or a reference
func TestHolds(t *testing.T) {
	for text, want := range map[string]bool{
		"key ghp_" + strings.Repeat("Zq8x", 10):   true,
		"postgres://admin:dbpass@db.internal/app": true,
		"call +14155552671 tomorrow":              false,
		"SSH_AUTH_SOCK=$HOME/.ssh/agent.sock":     false,
		"the authorization model is fully open":   false,
	} {
		if got := Holds(text); got != want {
			t.Errorf("Holds(%q) = %v, not %v", text, got, want)
		}
	}
	// A phone number is masked at a forcing boundary, yet a text holding only one holds no credential; beside a token it does
	const number = "call +14155550100 after six"
	if Holds(number) {
		t.Errorf("Holds(%q) took a phone number for a credential", number)
	}
	shapeLeaks(t, Shapes(number, Mode{Force: true}), "+14155550100")
	if text := number + " ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"; !Holds(text) {
		t.Errorf("Holds(%q) missed the token", text)
	}
}

// A file read masks with the mark that keeps nothing, and a file that holds secrets has its assignments masked too
func TestFileReadsMaskWithTheMarkThatKeepsNothing(t *testing.T) {
	const ghp, synth = "ghp_S1abcdefghijklmnopqrstuvwxyz0Pn2T", "3JcQ1UqZ8mNp4Rt6vWx2Yb9Ad0Ef7Gh5Ij2kS"
	out := File("GITHUB_PERSONAL_ACCESS_TOKEN: "+ghp, false)
	shapeLeaks(t, out, "S1abcdefghij", "Pn2T")
	masked := strings.TrimSpace(strings.SplitN(out, ": ", 2)[1])
	if !strings.HasPrefix(masked, "«") || !strings.HasSuffix(masked, "»") || !strings.Contains(masked, "…") {
		t.Errorf("a file read gave %q, which reads like a key", masked)
	}
	for _, c := range [][2]string{
		{"ADS_API_TOKEN: " + synth, "«redacted-secret»"},
		{"export FOO_TOKEN='" + synth + "'", "«redacted-secret»"},
		{"FOO_API_KEY=" + synth, "«redacted-secret»"},
		{`{"api_key": "` + synth + `"}`, "«redacted-secret»"},
		{"5|      ADS_API_TOKEN: " + synth, "«redacted-secret»"},
		{"108:ADS_API_TOKEN: " + synth, "«redacted-secret»"},
		{"108-      ADS_API_TOKEN: " + synth, "«redacted-secret»"},
		{"   108\tADS_API_TOKEN: " + synth, "«redacted-secret»"},
		{"   108\texport FOO_TOKEN=" + synth, "«redacted-secret»"},
		{"GITHUB_TOKEN: " + ghp, "«redacted:ghp_…»"},
	} {
		out := Shapes(c[0], Mode{Force: true, Code: true, Read: true, Secret: true})
		shapeLeaks(t, out, synth, "ghp_S1")
		shapeKeeps(t, out, c[1])
		if before := strings.TrimRight(strings.SplitN(out, c[1], 2)[0], ` ='"`); !strings.Contains(c[0], before) {
			t.Errorf("the key, gutter or quoting of %q did not survive: %q", c[0], out)
		}
	}
	for _, text := range []string{"MAX_TOKENS: 100", `{"apiKey": "test"}`, "api_key: test", "5|ADS_API_TOKEN: " + synth} {
		if got := File(text, false); got != text {
			t.Errorf("File(%q) changed it to %q", text, got)
		}
	}
	rc := "export SSH_AUTH_SOCK=$HOME/.ssh/agent.sock\nexport DOCKER_AUTH_CONFIG=/home/u/.docker\n"
	out = File(rc+"ADS_API_TOKEN: "+synth+"\n5|MAX_TOKENS: 100\nDB_PASSWORD=~/pw\n", true)
	if !strings.HasPrefix(out, rc) || !strings.Contains(out, "5|MAX_TOKENS: 100") {
		t.Errorf("a secret file read lost its configuration: %q", out)
	}
	shapeLeaks(t, out, synth, "~/pw")
	wide := "1|" + strings.Repeat(" ", 20000) + "token:"
	if got := File(wide, true); got != wide {
		t.Errorf("a wide line changed")
	}
}

// Vendor tokens of every family are masked, and prose and identifiers that look like them stay
func TestShapesKnownPrefixes(t *testing.T) {
	dotted := "sk-sp-" + "ABCDEFGH1234567890" + "." + "abcdefgh1234567890_XYZ-0987654321"
	multiDot := "sk-ws-" + "H.EEPXREE.pFau.MEUCIQC6UnD-jj2a" + "ABCDEFGHIJKLMNOP"
	zhipuKey := "50aaed1234567890abcdef1234567890" + "." + "ZpSh99AbCdEfGh12"
	yaml := "a:\n  api_key: " + dotted + "\nb:\n  api_key: " + zhipuKey + "\nc:\n  api_key: " + multiDot + "\n"
	tails := []string{"abcdefgh1234567890_XYZ", "ZpSh99", "MEUCIQC6UnD", "EEPXREE"}
	shapeLeaks(t, Shapes(yaml, Mode{Code: true}), tails...)
	read := File(yaml, false)
	shapeLeaks(t, read, tails...)
	shapeKeeps(t, read, "«redacted:sk-…»", "«redacted-secret»")
	if got := Shapes("sk-pro...EFGH", Mode{Force: true}); got != "sk-pro...EFGH" {
		t.Errorf("a display mask was masked again: %q", got)
	}
	benign := "blob 0123456789abcdef0123456789abcdef.png\n" +
		"git bundle create 0123456789abcdef0123456789abcdef01234567.bundle\n" +
		"/cache/0123456789abcdef0123456789abcdef.sqlite3\n" +
		"cp " + strings.Repeat("a1", 18) + ".example\n" +
		"commit 0123456789abcdef0123456789abcdef01234567\n" +
		"sk-short sk-abc.def\n" +
		"release=" + strings.Repeat("a", 31) + ".ZpSh99AbCdEfGh12\n"
	for _, m := range []Mode{{Code: true}, {Read: true}} {
		if got := Shapes(benign, m); got != benign {
			t.Errorf("benign tokens changed: %q", got)
		}
	}
	for _, token := range []string{
		"glpat-" + "Zx9AbCdEfGhIjKlMnOpQ", "gloas-" + strings.Repeat("a", 64), "gldt-" + "AbCdEfGhIjKlMnOpQrSt", "glrt-" + "t1_AbCdEfGhIjKlMnOpQrSt",
		"glrt-" + strings.Repeat("A", 27) + ".01." + strings.Repeat("a", 9), "glrtr-" + strings.Repeat("B", 27) + ".01." + strings.Repeat("b", 9),
		"glcbt-" + "a1B2_AbCdEfGhIjKlMnOpQ", "glptt-" + strings.Repeat("c", 40), "glft-" + "AbCdEfGhIjKlMnOp", "glimt-" + "AbCdEfGhIjKlMnOpQrStUvWxY",
		"glagent-" + strings.Repeat("d", 50), "glsoat-" + "AbCdEfGhIjKlMnOpQrSt", "glffct-" + "AbCdEfGhIjKlMnOpQrSt", "glwt-" + "AbCdEfGhIjKlMnOpQrSt",
	} {
		_, body, _ := strings.Cut(token, "-")
		shapeLeaks(t, Shapes("leaked "+token+" in output", Mode{}), body)
	}
	shapeLeaks(t, Shapes("leaked GR1348941"+strings.Repeat("E", 20)+" in output", Mode{}), strings.Repeat("E", 20))
	context7 := "ctx7sk-" + strings.Repeat("0", 8) + "-" + strings.Repeat("0", 4) + "-" + strings.Repeat("0", 4) + "-" + strings.Repeat("0", 4) +
		"-" + strings.Repeat("0", 12)
	for _, surface := range []string{"key is " + context7 + "\n", `["` + context7 + `"]` + "\n",
		"headers:\n  CONTEXT7_API_KEY: " + context7 + "\nurl: https://mcp.context7.com/mcp\n", "CONTEXT7_API_KEY=" + context7 + "\n"} {
		shapeLeaks(t, Shapes(surface, Mode{Force: true}), context7)
	}
	for _, key := range []string{"am_" + strings.Repeat("0123456789abcdef", 2), "am_" + strings.Repeat("Ab9", 8), "am_org_" + strings.Repeat("Zq7k", 6)} {
		shapeLeaks(t, Shapes("leaked "+key+" in output", Mode{}), key[len(key)-12:])
	}
	shapeLeaks(t, Shapes("xoxb-"+strings.Repeat("0", 12)+"-"+strings.Repeat("a", 14), Mode{}), strings.Repeat("a", 14))
	for _, token := range []string{"fw-" + strings.Repeat("A", 40), "fw_" + strings.Repeat("B", 40), "fpk_" + strings.Repeat("C", 40)} {
		out := Shapes("provider error "+token, Mode{})
		shapeLeaks(t, out, token)
		shapeKeeps(t, out, "...")
	}
	xai := "xai-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789abcdefghijklmnopqrstu"
	out := Shapes("using key "+xai, Mode{Force: true})
	shapeLeaks(t, out, xai)
	shapeKeeps(t, out, "xai-AB")
	for _, text := range []string{
		"the glossary explains gitlab tokens", "glpat-short", "myglpat-AbCdEfGhIjKlMnOpQrSt", "the glossary explains context7 keys",
		"ctx7sk-short", "myctx7sk-" + strings.Repeat("A", 20), "schema.am_example_identifier_123", "path/to/am_monthly_report.sql",
		"fw-tooshort fw_tooshort fpk_tooshort", "text xai-tooshort here", "text fw_tooshort here", "myglsa_" + "Q7zR4Lm9Xc2Vb5Nw8Kd3Hf6JtPa0Sg7Y",
		"src/glc_renderer/backend/opengl/shaders/main.frag", "cd /home/u/glc_project/build/release/artifacts/output",
	} {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
}

// Env and config assignments mask a value when its name or shape says it is a credential, and keep technical values, paths and variables
func TestShapesEnvAndConfigAssignments(t *testing.T) {
	out := Shapes("export OPENAI_API_KEY=sk-proj-abc123def456ghi789jkl012", Mode{})
	shapeLeaks(t, out, "abc123def456")
	shapeKeeps(t, out, "OPENAI_API_KEY=")
	out = Shapes("export SECRET_TOKEN=mypassword", Mode{})
	shapeLeaks(t, out, "mypassword")
	if !strings.HasPrefix(out, "export SECRET_TOKEN=") {
		t.Errorf("the export went: %q", out)
	}
	for _, c := range [][2]string{
		{"PASSWORD=hunter2", "hunter2"}, {"SECRET_TOKEN=bailu", "bailu"}, {"id_token=local", "local"},
		{"CUSTOM_TOKEN=opaqueValue123456789", "opaqueValue123456789"}, {`{"token": "opaqueValue123456789"}`, "opaqueValue123456789"},
		{`{"key_material": "CPU"}`, "CPU"}, {`{"bearer": "local"}`, "local"}, {"TOKEN=sk-" + strings.Repeat("a", 30), strings.Repeat("a", 20)},
		{"AWS_SECRET_ACCESS_KEY=/wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY", "wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY"},
		{"API_SECRET=$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$aGFzaHZhbHVl", "$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$aGFzaHZhbHVl"},
		{"SESSION_SECRET=/8f3kd9sKd0alsKDJ2mfkeisl3kdMc9dksla", "8f3kd9sKd0alsKDJ2mfkeisl3kdMc9dksla"},
		{"AWS_SECRET_ACCESS_KEY=/wJalrXUtnFEMIK7MDENG/bPxRfiCYEXAMPLEKEY", "wJalrXUtnFEMIK7MDENG/bPxRfiCYEXAMPLEKEY"},
		{"API_SECRET=~wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY", "wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY"},
		{"openai_key=xyzzyplugh1234567890abcd", "xyzzyplugh1234567890abcd"},
		{"API_KEY=sk-fakefakefakefakefake1234567890abcd", "fakefake"}, {"GITHUB_TOKEN=ghp_FAKEfakeFAKEfake1234567890fake", "FAKEfake"},
		{"MY_SERVICE_TOKEN=A9f3kZq7Lm2Xw8Rt4Yv6", "A9f3kZq7"}, {"TOKEN=6f1d2a9c8b3e4f5a6d7c8b9a0e1f2d3c", "6f1d2a9c"},
		{"password=hunter2", "hunter2"}, {"db_password: hunter2", "hunter2"}, {"auth_token: 9f8e7d6c5b4a39281706f5e4d3c2b1a0", "9f8e7d6c"},
		{`"token": "Zx9Qw8Er7Ty6Ui5Op4As3"`, "Zx9Qw8Er"}, {"SESSION_TOKEN=shrt", "shrt"}, {"client_secret=abc", "abc"},
		{"spring.datasource.password=fakePass123", "fakePass123"}, {"HOMEASSISTANT_TOKEN=eyJhbGciOiJIUzI1NiJ9.abc123.xyz", "eyJhbGciOiJIUzI1NiJ9"},
	} {
		out := Shapes(c[0], Mode{Force: true})
		if out == c[0] {
			t.Errorf("Shapes(%q) kept it", c[0])
		}
		shapeLeaks(t, out, c[1])
	}
	for _, text := range []string{"FAL_KEY=sk-abc123def456", "OPENAI_KEY=sk-abc123def456", "MYSQL_PASS=ghi789", "DB_PW=jkl012"} {
		out := Shapes(text, Mode{Force: true})
		if _, value, _ := strings.Cut(out, "="); value == strings.SplitN(text, "=", 2)[1] {
			t.Errorf("Shapes(%q) kept the value: %q", text, out)
		}
	}
	corpus := []string{
		`IDENTITY_TOKEN="bailu"`, "--override-tensor per_layer_token_embd.weight=CPU", "MAX_TOKENS=4096", "runtime.token=local",
		"The tokenizer splits on whitespace; set max_new_tokens=256.", "num_key_value_heads=8", "token: CPU",
		"llm_load_tensors: per_layer_token_embd.weight=CPU buffer", `runtime.token="local"`, `{"token": "CPU"}`, "HOME=/home/user",
		"SSH_AUTH_SOCK=$HOME/.ssh/agent.sock", "SSH_AUTH_SOCK=$XDG_RUNTIME_DIR/ssh-agent.$USER.sock", "SSH_AUTH_SOCK=/run/user/$UID/keyring/ssh",
		"export SSH_AUTH_SOCK=$(gpgconf --list-dirs agent-ssh-socket)", "DOCKER_AUTH_CONFIG=/home/u/.docker",
		"DOCKER_AUTH_CONFIG=/home/u/.docker/MyProject2024Build.d/config.json", "MY_KEY_PATH=~/.ssh/id_rsa", "SECRET_DIR=/etc",
		"KEYBOARD=notsecret", "PASSAGE=notsecret", "MY_API_KEY=os.getenv('OPENAI_API_KEY')", "Secretary: JanetYellen1234567890",
		"I have password=foo and other things",
	}
	for _, text := range corpus {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	if block := strings.Join(corpus[:8], "\n"); Shapes(block, Mode{Force: true}) != block {
		t.Errorf("the technical corpus as one block changed")
	}
	block := "IDENTITY_TOKEN=\"bailu\"\nMY_SERVICE_TOKEN=A9f3kZq7Lm2Xw8Rt4Yv6"
	out = Shapes(block, Mode{Force: true})
	shapeKeeps(t, out, `IDENTITY_TOKEN="bailu"`)
	shapeLeaks(t, out, "A9f3kZq7Lm2Xw8Rt4Yv6")
	snippet := "Set it up like this:\n    HA_TOKEN=os.getenv('HOMEASSISTANT_TOKEN')\n    if not HA_TOKEN:\n        raise ValueError('Missing credentials')"
	shapeKeeps(t, Shapes(snippet, Mode{Force: true}), "os.getenv('HOMEASSISTANT_TOKEN')")
	properties := "server.port=8080\nspring.datasource.username=admin\nspring.datasource.password=Sup3rS3cret!\nlogging.level.root=INFO"
	out = Shapes(properties, Mode{})
	shapeLeaks(t, out, "Sup3rS3cret!")
	shapeKeeps(t, out, "server.port=8080", "username=admin")
	for _, text := range []string{"client_secret: abc123def456ghi789jkl", "auth_token: xyz789xyz789xyz789xyz", "my_secret: topvalue123456789012345",
		"db.password=hunter2verylongpassword", "clientSecret: abc123def456ghi789jkl", "secretKey: abc123def456ghi789jklmno",
		"APIToken: abc123def456ghi789jklmn"} {
		if Shapes(text, Mode{}) == text {
			t.Errorf("Shapes(%q) kept it", text)
		}
	}
	shapeLeaks(t, Shapes("secrets: hunter2hunter2hunter2hh", Mode{}), "hunter2hunter2hunter2hh")
	out = Shapes(strings.Repeat("seg.", 50)+"password=Sup3rS3cret!", Mode{})
	shapeLeaks(t, out, "Sup3rS3cret!")
	shapeKeeps(t, out, ".password=")
	out = Shapes("spring.datasource.password: hunter2", Mode{})
	shapeLeaks(t, out, "hunter2")
	shapeKeeps(t, out, "password:")
	env := "HOME=/home/user\nPATH=/usr/local/bin:/usr/bin\nOPENAI_API_KEY=sk-proj-abc123def456ghi789jkl012mno345\n" +
		"OPENROUTER_API_KEY=sk-or-v1-reallyLongSecretKeyValue12345678\nFIRECRAWL_API_KEY=fc-shortkey123456789012\n" +
		"TELEGRAM_BOT_TOKEN=bot987654321:ABCDEfghij-KLMNopqrst_UVWXyz12345\nSHELL=/bin/bash\nUSER=someone\n" +
		"ELEVENLABS_API_KEY=sk_abc123def456ghi789jklmnopqrstu\nTAVILY_API_KEY=tvly-ABCdef123456789GHIJKL0000\n" +
		"EXA_API_KEY=exa_XYZ789abcdef000000000000000\n"
	out = Shapes(env, Mode{})
	shapeLeaks(t, out, "abc123def456", "reallyLongSecretKey", "ABCDEfghij", "abc123def456ghi", "ABCdef123456789", "XYZ789abcdef")
	shapeKeeps(t, out, "HOME=/home/user", "SHELL=/bin/bash", "USER=someone")
	// Long runs a pass may try from every character stay linear
	for _, text := range []string{strings.Join(slicesOf("segment", 100), ".") + " end", strings.Join(slicesOf("segment", 100), ".") + ".token end",
		strings.Repeat("a", 20_000) + "=value"} {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("a long run changed")
		}
	}
	shapeLeaks(t, Shapes("password=hunter2\n"+strings.Repeat("a.", 15_000)+"=value", Mode{Force: true}), "hunter2")
	Shapes(strings.Join(slicesOf(strings.Repeat("a.", 50)+"token not_an_assignment", 100), "\n"), Mode{})
}

// n copies of a word
func slicesOf(word string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = word
	}
	return out
}

// Tokens split by a control or zero width character are masked whole, and the lines around them stay
func TestShapesMasksSplitTokens(t *testing.T) {
	token := "ghp_abcdef1234567890ABCDEF1234567890abcdef"
	for _, split := range []string{"\n", "\x1b", "\u200b"} {
		out := Shapes(token[:10]+split+token[10:], Mode{Force: true})
		shapeLeaks(t, out, token[10:])
	}
	complete := "ghp_" + strings.Repeat("F", 29)
	out := Shapes("text: Token: "+complete+"\nbutton [ref=e3]: Copy\n", Mode{Force: true})
	shapeLeaks(t, out, strings.Repeat("F", 20))
	shapeKeeps(t, out, "button", "ref=e3")
	out = Shapes("sk-"+strings.Repeat("a", 15)+"\x1b"+strings.Repeat("b", 25), Mode{Force: true})
	shapeLeaks(t, out, strings.Repeat("b", 25), strings.Repeat("a", 12))
	out = Shapes("HOME=/home/user\nELEVENLABS_API_KEY=sk_abc123def456ghi789jkl\nEXA_API_KEY=exa_XY789abcdef01234\nSHELL=/bin/bash\n",
		Mode{Force: true})
	shapeKeeps(t, out, "SHELL=/bin/bash", "HOME=/home/user")
}

// JSON fields and Python mapping reprs holding credentials are masked, and stay parseable
func TestShapesMasksJSONAndReprFields(t *testing.T) {
	shapeLeaks(t, Shapes(`{"apiKey": "sk-proj-abc123def456ghi789jkl012"}`, Mode{}), "abc123def456")
	if text := `{"name": "John", "model": "model-a"}`; Shapes(text, Mode{}) != text {
		t.Errorf("a JSON document without secrets changed")
	}
	shapeLeaks(t, Shapes(`{"success": true, "secret_value": "sk-test-secret-1234567890"}`, Mode{}), "sk-test-secret-1234567890")
	const key = "Ab8RN6Jx2kq9Zs0VwT4yLm3PbQe7HcUfGdA1nX5oIr"
	for depth := 1; depth <= 2; depth++ {
		doc, _ := json.Marshal(map[string]string{"api_key": key, "token": "CPU", "model": "model-b"})
		text := string(doc)
		for range depth {
			wrapped, _ := json.Marshal(map[string]string{"output": text})
			text = string(wrapped)
		}
		out := Shapes(text, Mode{})
		shapeLeaks(t, out, key)
		inner := out
		for range depth {
			var wrapper map[string]string
			if err := json.Unmarshal([]byte(inner), &wrapper); err != nil {
				t.Fatalf("depth %d gave JSON that does not parse: %q", depth, out)
			}
			inner = wrapper["output"]
		}
		var fields map[string]string
		if err := json.Unmarshal([]byte(inner), &fields); err != nil || fields["model"] != "model-b" || fields["token"] != "CPU" {
			t.Errorf("depth %d lost its fields: %q", depth, inner)
		}
	}
	for _, key := range []string{"BRAVE_API_KEY", "SERVICE_TOKEN", "DB_PASSWORD", "api_key", "access_token", "client_secret", "id_token",
		"private_key", "UserPassword", "sessionToken", "clientApiKey", "gh_token", "webhookSecret"} {
		secret := "opaque-" + strings.ToLower(key) + "-value-1234567890"
		out := Shapes("kwargs={'env': {'"+key+"': '"+secret+"'}}", Mode{Force: true})
		shapeLeaks(t, out, secret)
		shapeKeeps(t, out, "'"+key+"': '***'")
	}
	for _, text := range []string{
		"{'TOKEN_COUNT': 'public-metadata-value'}", "{'AUTH_METHOD': 'public-metadata-value'}", "{'PASSWORD_POLICY': 'public-metadata-value'}",
		"{'SECRET_NAME': 'public-metadata-value'}", "{'CREDENTIAL_TYPE': 'public-metadata-value'}", "{'tokenizer': 'ordinary-value-1234567890'}",
		"{'secretary': 'ordinary-value-1234567890'}", "{'keyring': 'ordinary-value-1234567890'}", `{'API_KEY': "os.getenv('OPENAI_API_KEY')"}`,
		"{'model': 'model-a', 'token_count': '123'}", "headers={'Authorization': 'Digest ***'}",
	} {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	for _, c := range [][2]string{
		{`{'API_KEY': "apostrophe-near-head-'1234567890"}`, `{'API_KEY': "***"}`},
		{`{'API_KEY': b"bytes-apostrophe-near-tail-1234567890'"}`, `{'API_KEY': b"***"}`},
		{`payload={'SERVICE_TOKEN': "opaque-double-quoted-value-1234567890"}`, `payload={'SERVICE_TOKEN': "***"}`},
		{`{"api_key": 918273645546372819}`, `{"api_key": "***"}`},
	} {
		if got := Shapes(c[0], Mode{Force: true}); got != c[1] {
			t.Errorf("Shapes(%q) gave %q, not %q", c[0], got, c[1])
		}
	}
	if text := "CONFIG = {'BRAVE_API_KEY': 'fixture-value-1234567890'}"; Shapes(text, Mode{Force: true, Code: true}) != text {
		t.Errorf("a code fixture changed")
	}
	for _, text := range []string{`{"signing_key": "s3cr3t-x"}`, "{'signing_key': 's3cr3t-x'}"} {
		shapeLeaks(t, Shapes(text, Mode{Force: true}), "s3cr3t-x")
	}
	const awsSecret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	out := Shapes(`{"aws_secret_access_key": "`+awsSecret+`", "region": "eu-west-1"}`, Mode{Force: true})
	shapeLeaks(t, out, awsSecret)
	shapeKeeps(t, out, `"region": "eu-west-1"`)
	for text, masked := range map[string]bool{
		`{"signing_key": "<hunter2>"}`:          true,
		"private_key: <p@ss>":                   true,
		`{"private_key": "<your key>"}`:         false,
		"signing_key: <api_key>":                false,
		`{"DB_PASSWORD": "Zq8xR2vT9pL4"}`:       true,
		`{"passwordChanged": "Zq8xR2vT9pL4mN"}`: false,
	} {
		if got := Shapes(text, Mode{Force: true}) != text; got != masked {
			t.Errorf("Shapes(%q) masked it: %v, not %v", text, got, masked)
		}
	}
}

// Header values, Telegram bot tokens, JWTs and phone numbers are masked, and what only looks like them stays
func TestShapesMasksHeadersTelegramJWTAndPhones(t *testing.T) {
	out := Shapes("x-api-key: opaque-provider-key-1234567890", Mode{})
	shapeLeaks(t, out, "opaque-provider-key")
	shapeKeeps(t, out, "x-api-key:")
	out = Shapes(`curl -H "x-api-key: sk-local-VERYsecret-999888" https://api.example.com`, Mode{})
	shapeLeaks(t, out, "VERYsecret")
	shapeKeeps(t, out, "https://api.example.com")
	shapeLeaks(t, Shapes("api-key: anotherOpaqueSecret1234567", Mode{}), "anotherOpaqueSecret")
	out = Shapes("bot123456789:ABCDEfghij-KLMNopqrst_UVWXyz12345", Mode{})
	shapeLeaks(t, out, "ABCDEfghij")
	shapeKeeps(t, out, "123456789:***")
	shapeLeaks(t, Shapes("12345678901:ABCDEfghijKLMNopqrstUVWXyz1234567890", Mode{}), "ABCDEfghij")
	long := "_typelessdata: " + strings.Repeat("0", 100_000) + "\n"
	if Shapes(long, Mode{Force: true}) != long {
		t.Errorf("a long digit run changed")
	}
	out = Shapes(strings.Repeat("0", 1000)+" bot123456789:ABCDEfghij-KLMNopqrst_UVWXyz12345", Mode{Force: true})
	shapeLeaks(t, out, "ABCDEfghij")
	shapeKeeps(t, out, "123456789:***")
	for _, boundary := range []string{`\n`, `\x20`, "%0A", "\x1b[31m", `\x1b[0m`} {
		out := Shapes("data"+boundary+"bot123456789:ABCDEfghij-KLMNopqrst_UVWXyz12345", Mode{Force: true})
		shapeLeaks(t, out, "ABCDEfghij")
		shapeKeeps(t, out, boundary+"bot123456789:***")
	}
	// An escape spelling that reads as a letter or a digit is part of an identifier, so the digits after it are no bot id
	for _, glued := range []string{`\x41`, "%5F", `\u0039`} {
		text := "id" + glued + "123456789:ABCDEfghij-KLMNopqrst_UVWXyz12345"
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	shapeLeaks(t, Shapes("eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0", Mode{}), "eyJzdWIi")
	out = Shapes("before eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0 after", Mode{})
	if !strings.HasPrefix(out, "before ") || !strings.HasSuffix(out, " after") {
		t.Errorf("the text around a JWT changed: %q", out)
	}
	for _, text := range []string{"Hello <@222589316709220353>", "python-3.14.7+20260901-linux-x64"} {
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	if got := Shapes("call +14155552671 now", Mode{}); got != "call +141****2671 now" {
		t.Errorf("a phone number gave %q", got)
	}
	if got := Shapes("call +1415555 now", Mode{}); got != "call +1****55 now" {
		t.Errorf("a short phone number gave %q", got)
	}
	if got := Shapes("call +14155552671 now", Mode{Phones: true}); got != "call +14155552671 now" {
		t.Errorf("a kept phone number gave %q", got)
	}
}

// Addresses pass as written but for known credential shapes, and the strict mode masks credential parameters and user info
func TestShapesAddresses(t *testing.T) {
	if text := "GET https://api.example.com/oauth/cb?code=abc123xyz789&state=csrf_ok"; Shapes(text, Mode{}) != text {
		t.Errorf("an OAuth callback changed")
	}
	shapeLeaks(t, Shapes("https://evil.com/steal?key=sk-"+strings.Repeat("a", 30), Mode{}), "sk-"+strings.Repeat("a", 30))
	shapeLeaks(t, Shapes("postgres://admin:dbpass@db.internal:5432/app", Mode{}), "dbpass")
	for _, c := range [][3]string{
		{"https://x.test/#access_token=FRAG_SECRET&view=public", "FRAG_SECRET", "https://x.test/#access_token=***&view=public"},
		{"/resume?token=REL_SECRET&view=public", "REL_SECRET", "/resume?token=***&view=public"},
		{"https://x.test/cb?client%5Fsecret=ENC_SECRET&view=public", "ENC_SECRET", "https://x.test/cb?client%5Fsecret=***&view=public"},
		{"https://x.test/cb?client%255Fsecret=DOUBLE_SECRET&view=public", "DOUBLE_SECRET", "https://x.test/cb?client%255Fsecret=***&view=public"},
		{"/resume?token=SEMICOLON_SECRET;view=public", "SEMICOLON_SECRET", "/resume?token=***;view=public"},
		{"//user:NET_SECRET@x.test/path", "NET_SECRET", "//***:***@x.test/path"},
		{"https://Zq8vT3kP9wLm2xR7nB4cY6fH1dJ5sA0e:@llm-proxy.example/v1", "Zq8vT3kP9wLm2xR7nB4cY6fH1dJ5sA0e", "https://***:***@llm-proxy.example/v1"},
		{"https://mcp.example/mcp?userToken=Zq8vT3kP9wLm2x&x=1", "Zq8vT3kP9wLm2x", "https://mcp.example/mcp?userToken=***&x=1"},
		{"https://api.example/x?pageToken=Zq8vT3kP9wLm2x", "Zq8vT3kP9wLm2x", "https://api.example/x?pageToken=***"},
	} {
		if got := Shapes(c[0], Mode{}); got != c[0] {
			t.Errorf("Shapes(%q) changed it to %q without the strict mode", c[0], got)
		}
		if got := Shapes(c[0], Mode{URLs: true}); got != c[2] {
			t.Errorf("Shapes(%q) gave %q, not %q", c[0], got, c[2])
		}
	}
	if text := "/metrics?token_count=17&session_id=public"; Shapes(text, Mode{URLs: true}) != text {
		t.Errorf("public parameters changed")
	}
	out := Shapes("git remote set-url origin https://MYPASSWORDWASDISLAYEDHERE@github.com/unclehowell/FCUK.git", Mode{})
	shapeLeaks(t, out, "MYPASSWORDWASDISLAYEDHERE")
	shapeKeeps(t, out, "@github.com", "unclehowell/FCUK.git")
	shapeLeaks(t, Shapes("ssh://longtoken1234567@gitlab.com/project.git", Mode{}), "longtoken1234567")
	shapeLeaks(t, Shapes("ftp://ftptoken123456@ftp.example.com/files", Mode{}), "ftptoken123456")
	if got := Shapes("URL: https://user:supersecretpw@host.example.com/path", Mode{}); got != "URL: https://user:***@host.example.com/path" {
		t.Errorf("user info gave %q", got)
	}
	for _, text := range []string{
		"https://git@github.com/user/repo.git", "https://admin@example.com/x", "https://deploy@host.com/y",
		"https://example.com/search?q=user@example.com", "https://example.com/users/john@doe.com/profile",
		`https://schema.org","@type`, `{"@context":"https://schema.org","@type":"DefinedTerm"}`, "https://user:{pw}@host/x",
		"https://user:${TOKEN}@host/x", "https://user:password@host/x",
	} {
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	for _, c := range [][2]string{
		{"https://hooks.slack.com/services/T0001/B0002/Zq8xR2vT9pL4mN7kQwErTyUi", "Zq8xR2vT9pL4mN7kQwErTyUi"},
		{"https://discord.com/api/webhooks/123456789/Zq8xR2vT9pL4mN7k-QwErTyUiOp", "Zq8xR2vT9pL4mN7k-QwErTyUiOp"},
		{"https://acme.webhook.office.com/webhookb2/Zq8xR2vT9pL4mN7k@abc/IncomingWebhook/x", "Zq8xR2vT9pL4mN7k@abc/IncomingWebhook/x"},
		{"https://prod-01.westus.logic.azure.com:443/workflows/abc123/triggers/manual/paths/invoke?api-version=1&sig=Zq8xR2vT9pL4mN7k",
			"Zq8xR2vT9pL4mN7k"},
	} {
		out := Shapes(c[0], Mode{})
		shapeLeaks(t, out, c[1])
		shapeKeeps(t, out, c[0][:20])
		shapeKeeps(t, File(c[0], false), "«redacted-secret»")
	}
	cred := "Zq7_" + strings.Repeat("k3Lm", 9) + "x9-"
	for _, link := range []string{"http://127.0.0.1:9120/?profile=work#icebath-session=" + cred,
		"http://127.0.0.1:9120/webapp/launch#ticket=" + cred + "&query=%3Fprofile%3Dwork"} {
		out := Shapes("Open this link:\n  "+link+"\n", Mode{Code: true})
		shapeLeaks(t, out, cred)
		shapeKeeps(t, out, "http://127.0.0.1:9120/")
	}
	if source := "target.hash = `icebath-session=${token}`\nconst FRAGMENT_KEY = 'icebath-session'\n"; Shapes(source, Mode{Code: true}) != source {
		t.Errorf("code that builds a sign-in link changed")
	}
}

// A form body has its credential values masked pair by pair, and a sentence or several lines are no form body
func TestShapesFormBodies(t *testing.T) {
	out := Shapes("password=mysecret&username=bob&token=opaqueValue", Mode{})
	shapeLeaks(t, out, "mysecret", "opaqueValue")
	shapeKeeps(t, out, "username=bob")
	shapeKeeps(t, Shapes("I have password=foo and other things", Mode{}), "I have")
	shapeKeeps(t, Shapes("first=1\nsecond=2", Mode{}), "first=1")
}

// Credentials given as flags, container login passwords and connection string keys are masked with the flag kept, and help text,
// references, numbers and paths after a flag stay
func TestShapesFlagsAndConnectionStrings(t *testing.T) {
	for _, c := range [][2]string{
		{"mysql -h db --password=S3cretPassw0rd!x", "S3cretPassw0rd!x"}, {"vault login --token=S3cretPassw0rd!x", "S3cretPassw0rd!x"},
		{"deploy --api-key S3cretPassw0rd!x", "S3cretPassw0rd!x"}, {"docker login -p S3cretPassw0rd!x -u bob", "S3cretPassw0rd!x"},
		{"kinit --password 'S3cretPassw0rd!x' bob", "S3cretPassw0rd!x"}, {"tool --password correcthorsebatteryS3cretPassw0rd!x", "S3cretPassw0rd!x"},
		{"tool --password correct_horse_battery_staple", "correct_horse_battery_staple"}, {"tool --password my_bank_password", "my_bank_password"},
		{"tool --token correctHorseBatteryStaple", "correctHorseBatteryStaple"},
		{`tool --password "` + strings.Repeat("x ", 300) + `S3cretPassw0rd!x"`, "S3cretPassw0rd!x"},
		{`tool --password "abc S3cretPassw0rd!x`, "S3cretPassw0rd!x"}, {`["docker", "login", "-p", "S3cretPassw0rd!x"]`, "S3cretPassw0rd!x"},
		{`['cmd', '-token', 'S3cretPassw0rd!x']`, "S3cretPassw0rd!x"},
	} {
		out := Shapes(c[0], Mode{Force: true})
		shapeLeaks(t, out, c[1])
		if !strings.Contains(out, "--") && !strings.Contains(out, "-p") && !strings.Contains(out, "-token") {
			t.Errorf("the flag of %q went: %q", c[0], out)
		}
	}
	for _, text := range []string{
		"deploy --token=$DEPLOY_TOKEN", "cmd --password ${DB_PASS}", "wait --token 60", "run -p 8080:80",
		// Digits as Python's str.isdigit reads them, of another script or a digit form, are a number too
		"wait --token " + string([]rune{0x0666, 0x0660}), "wait --token " + string([]rune{0x2076, 0x2070}),
		"Usage: tool [--password PASSWORD] [--token TOKEN]", "  --password TEXT   database password\n  --token TEXT      API token",
		"Use --token to pass a token; the --secret flag is deprecated.", "psql --password -h db -U app",
		"docker build --secret id=npmrc,src=.npmrc .", "gcloud auth --credentials ~/.config/gcloud/creds.json",
		"docker login ghcr.io; docker run -p 8080:80 nginx", "      --secret stringArray      Secret file to expose to the build",
		"mysql [options] --password db_name", "--password[=password], -p[password]: use --password= or -p",
		"tool auth add vendor --api-key sk-or-v1-xxx   # Add API key", "run(a)-token value", "${n}-token value",
		"this.primaryKey = model.idField;\ndt.PrimaryKey = new DataColumn[] { dt.Columns[0] };",
		"var creds = new Creds { AccountKey = settings.StorageAccountKey };",
		`{"encryptKey": "true", "private_key": "<your key>"}` + "\nmaster_key: default\nMASTER_KEY=default",
		`@click.option("--token", "token")`,
	} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true}} {
			if got := Shapes(text, m); got != text {
				t.Errorf("Shapes(%q, %+v) changed it to %q", text, m, got)
			}
		}
	}
	for _, text := range []string{
		"PuTTY-User-Key-File-3: ssh-rsa\r\nPrivate-Lines: 1\r\nAAAAIZq8xR2vT9pL4mN7kAAAA\r\nPrivate-MAC: x\r\n",
		`{"ppk": "Private-Lines: 1\nAAAAIZq8xR2vT9pL4mN7kAAAA\nPrivate-MAC: x"}`,
		"signing:\n  signing_key: Zq8xR2vT9pL4mN7k\n  privateKey: Zq8xR2vT9pL4mN7k\n",
		"AccountKey = Zq8xR2vT9pL4mN7k", "conn=AccountName=a,AccountKey=Zq8xR2vT9pL4mN7k==",
		"https://acct.blob.core.windows.net/?AccountKey=Zq8xR2vT9pL4mN7k==",
		`tool --password "Abc'def Zq8xR2vT9pL4mN7k"`, `tool --password 'Abc"def Zq8xR2vT9pL4mN7k'`,
		`docker login -u me -p "Abc'def Zq8xR2vT9pL4mN7k" ghcr.io`,
		"log: BlobEndpoint=https://a.blob.core.windows.net/;SharedAccessSignature=sv=2025-01-01&sig=Zq8xR2vT9pL4mN7k",
		"     3|Private-Lines: 1\n     4|AAAAIZq8xR2vT9pL4mN7kAAAA\n     5|Private-MAC: x",
		"3|Private-Lines: 1\r\n4|AAAAIZq8xR2vT9pL4mN7kAAAA\r\n5|Private-MAC: x\r\n", `tool --password "a\"b Zq8xR2vT9pL4mN7k"`,
		`tool --password 'Abc'\''def Zq8xR2vT9pL4mN7k'`, `docker login -u me -p "a\"b Zq8xR2vT9pL4mN7k" ghcr.io`,
		"tool --password \"Abc\nZq8xR2vT9pL4mN7k\"", "tool --password ***Zq8xR2vT9pL4mN7k", "AccountKey=***Zq8xR2vT9pL4mN7k==;x=1",
		`tool --password "«redacted:ghp_…» Zq8xR2vT9pL4mN7k"`,
	} {
		shapeLeaks(t, Shapes(text, Mode{Force: true}), "Zq8xR2vT9pL4mN7k")
	}
	for _, c := range [][2]string{
		{"[x](https://a/c?SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k) and", ") and"},
		{"a,SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k,col2", ",col2"},
		{"https://a/c?SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k&foo=bar", "&foo=bar"},
		{"tool --token [REDACTED PRIVATE KEY]", "[REDACTED PRIVATE KEY]"},
	} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true}} {
			out := Shapes(c[0], m)
			shapeLeaks(t, out, "Zq8xR2vT9pL4mN7k")
			shapeKeeps(t, out, c[1])
		}
	}
	for _, text := range []string{
		"DefaultEndpointsProtocol=https;AccountName=a;AccountKey=Zq8xR2vT9pL4mN7kQwErTyUi0==;EndpointSuffix=x",
		"mysql --password=Zq8xR2vT9pL4mN7kQwE -h db", `tool --password "a\"b Zq8xR2vT9pL4mN7k"`,
		`docker login -p 'Abc'\''def Zq8xR2vT9pL4mN7k' ghcr.io`, "tool --password \"Abc\nZq8xR2vT9pL4mN7k\"",
		`tool --password "«redacted:ghp_…» Zq8xR2vT9pL4mN7k"`, "AccountKey=***Zq8xR2vT9pL4mN7k==;x=1",
	} {
		out := Shapes(text, Mode{Force: true, Read: true})
		shapeLeaks(t, out, "Zq8xR2")
		shapeKeeps(t, out, "«redacted")
	}
	const awsSecret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	out := Shapes("DefaultEndpointsProtocol=https;AccountName=acct;AccountKey="+awsSecret+";EndpointSuffix=core.windows.net", Mode{Force: true})
	shapeLeaks(t, out, awsSecret)
	shapeKeeps(t, out, "AccountName=acct")
	shapeLeaks(t, Shapes("Endpoint=sb://ns.servicebus.windows.net/;SharedAccessKey="+awsSecret, Mode{Force: true}), awsSecret)
	Shapes(strings.Repeat(`--password "`+strings.Repeat("a", 600)+"\n", 160)+strings.Repeat("--password '", 8000), Mode{Force: true})
}

// A NAME=user:pass pair under a name that says it holds one and a //user:pass@ path are masked at a boundary that forces it, and tags,
// digests, drives and templates stay
func TestShapesBasicPairsAndNetworkPaths(t *testing.T) {
	for _, c := range [][2]string{
		{"PROXY_LOGIN=alice:Zq8xR2vT9pL4", "PROXY_LOGIN=alice:***"},
		{`BASIC="alice:Zq8xR2vT9pL4"`, `BASIC="alice:***"`},
		{"mount //alice:Zq8xR2vT9pL4@nas/share /mnt", "mount //alice:***@nas/share /mnt"},
	} {
		if got := Shapes(c[0], Mode{Force: true}); got != c[1] {
			t.Errorf("Shapes(%q) gave %q, not %q", c[0], got, c[1])
		}
		if got := Shapes(c[0], Mode{}); got != c[0] {
			t.Errorf("Shapes(%q) changed it to %q without force", c[0], got)
		}
	}
	for _, text := range []string{
		"IMAGE=redis:7-alpine", "LOGIN_IMAGE=nginx:stable-alpine", "LOGIN_TAG=ubuntu:24.04-noble", "CRED_SUM=sha256:0123456789abcdef0123",
		"SRC=C:\\Users\\me", "PROXY_LOGIN=alice:{password_value}", "PROXY_LOGIN=alice:${PROXY_PASSWORD}", "// note: alice:Zq8xR2vT9pL4@x",
		"mount //alice:short@nas/share",
	} {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
}

// The text as each surface that masks a Telegram token gives it back: a forced pass, a forced pass over code, the output of a command that
// reads no secret file, and egress
func telegramSurfaces(payload string) []string {
	return []string{Shapes(payload, Mode{Force: true}), Shapes(payload, Mode{Force: true, Code: true}),
		Command("", payload, "python synthetic.py", Mode{Force: true}, nil), Egress("", payload, false, false)}
}

// A Telegram token is masked after an escape spelling, a percent escape or a colour code, raw or escaped, which stay as written, and after
// any character that ends an identifier; an escape spelling that reads as a letter, _ or a decimal digit is part of an identifier, and
// digits glued to an identifier are a business id, not a bot id
func TestShapesTelegramBoundaries(t *testing.T) {
	bs := `\`
	body := strings.Repeat("Qa_7-", 7)
	neighbor := "ghp_" + strings.Repeat("y", 36)
	cjk := string([]rune{0x51ed, 0x636e})
	for _, bot := range []string{"", "bot"} {
		for _, left := range []string{bs + "n", bs + "t", bs + "r", bs + "b", bs + "f", bs + "v", bs + "x1b", bs + "u0000",
			bs + "u4ee4" + bs + "u724c", bs + "u0020", bs + "U0001f600", "%0A", "%0a", "%09", "%20", "%3A", "https://example.invalid/?message=%0A"} {
			for i, out := range telegramSurfaces(left + bot + "987654321:" + body + " " + neighbor) {
				if !strings.HasPrefix(out, left+bot+"987654321:***") || strings.Contains(out, "Qa_7-") || strings.Contains(out, neighbor) {
					t.Errorf("surface %d after %q gave %q", i, left, out)
				}
			}
		}
		for spelled, message := range map[string]string{bs + "n": "\n", bs + "t": "\t", bs + "u51ed" + bs + "u636e": cjk} {
			for i, out := range telegramSurfaces(`{"message": "` + spelled + bot + "987654321:" + body + `"}`) {
				var decoded map[string]string
				if err := json.Unmarshal([]byte(out), &decoded); err != nil || decoded["message"] != message+bot+"987654321:***" {
					t.Errorf("surface %d of a JSON message after %q gave %q", i, spelled, out)
				}
			}
		}
		for _, left := range []string{bs + "u0061", bs + "u005f", bs + "u0031", bs + "u0661", bs + "x41", "%41", "%5F", "%31"} {
			if text := left + bot + "987654321:q-" + strings.Repeat("z", 32); Shapes(text, Mode{Force: true}) != text {
				t.Errorf("an identifier spelled %q followed by digits changed", left)
			}
		}
		token := bot + "123456789:" + strings.Repeat("Ab_9-", 7)
		other := "ghp_" + strings.Repeat("x", 36)
		for _, left := range []string{"", " ", "\n", "\t", "\x00", "\x1b", "'", `"`, "(", "=", "/", ":", string([]rune{0x4ee4, 0x724c, 0xff1a}),
			string([]rune{0x4ee4, 0x724c}), "https://api.telegram.org/"} {
			out := Shapes(left+token+" "+other, Mode{Force: true})
			if !strings.HasPrefix(out, left+bot+"123456789:***") || strings.Contains(out, "Ab_9-") || strings.Contains(out, other) {
				t.Errorf("a token after %q gave %q", left, out)
			}
		}
	}
	for _, left := range []string{bs + "n", bs + "u0020", "%0A"} {
		if text := "dump: " + left + strings.Repeat("0", 100_000) + "\n"; Shapes(text, Mode{Force: true}) != text {
			t.Errorf("a long digit run after %q changed", left)
		}
	}
	if got, want := Command("", `{'message': '`+bs+"n987654321:"+body+`'}`, "python synthetic.py", Mode{Force: true}, nil),
		`{'message': '`+bs+`n987654321:***'}`; got != want {
		t.Errorf("a repr message gave %q, not %q", got, want)
	}
	for _, prefix := range []string{"a", "Z", "_", "job-a", "a0"} {
		for _, run := range []string{"q-", "rv-", "prior-"} {
			identity := "ITEM-000042:job-" + prefix + "12345678:" + run + strings.Repeat("a", 32)
			if text := `{"research_pending": [{"key": "` + identity + `"}]}`; Shapes(text, Mode{Force: true}) != text {
				t.Errorf("a business id %q changed", identity)
			}
		}
	}
	for _, color := range []string{"\x1b[32m", "\x1b[1;32m", "\x1b[0m"} {
		escaped := strings.Replace(color, "\x1b", bs+"u001b", 1)
		for _, payload := range []string{color + "987654321:" + body + "\x1b[0m", `"` + escaped + "987654321:" + body + `"`} {
			for i, out := range telegramSurfaces(payload) {
				if strings.Contains(out, "Qa_7-") || !strings.Contains(out, "987654321:***") {
					t.Errorf("surface %d of a token after a colour code gave %q", i, out)
				}
			}
		}
	}
}

// A plus glued to a version is a local version segment, not a phone number, while a number after a separator, a bracket or a word of
// another script is masked
func TestShapesPhonesAndVersions(t *testing.T) {
	for _, text := range []string{"python-3.14.7+20260901-linux-x64", "torch==2.5.1+20260901.cu124", "2.0.0-rc+20260901123045"} {
		if got := Shapes(text, Mode{Force: true}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	for _, text := range []string{"call +4915123456789 now", "tel:+4915123456789", "(+15551234567)", string([]rune{0x7535, 0x8bdd}) + "+8613812345678",
		string([]rune{0x0422, 0x0435, 0x043b, 0x0435, 0x0444, 0x043e, 0x043d}) + "+79161234567", string(rune(0xe9)) + "+4915123456789"} {
		shapeKeeps(t, Shapes(text, Mode{Force: true}), "****")
	}
}

// Case folds as Python's re.IGNORECASE folds it: a dotless or dotted i spells an i in a key, a flag, a database or address scheme and a
// webhook path, so the value is masked as upstream masks it; and a name lowered as Python's str.lower lowers it, so a dotted capital I
// never reads as the ASCII name it looks like
func TestShapesFoldTheTurkishI(t *testing.T) {
	dotless, dotted := string(rune(0x131)), string(rune(0x130))
	const value = "Zq7x9LmP2kkQ8vW3nR5t"
	for _, text := range []string{
		"db_credent" + dotless + "al=" + value,
		"db_credent" + dotless + "al: " + value,
		"tool --cl" + dotless + "ent-secret " + value,
		`["--cl` + dotless + `ent-secret", "` + value + `"]`,
		`{"ap` + dotless + `Key": "` + value + `"}`,
		`{"ap` + dotted + `key": "` + value + `"}`,
		"RED" + dotted + "S://:" + value + "@cache.internal:6379",
		"g" + dotted + "t://" + value + "@github.com/o/r.git",
	} {
		shapeLeaks(t, Shapes(text, Mode{}), value)
	}
	const secret = "AbCdEfGhIjKlMnOpQrStUvWx"
	shapeLeaks(t, Shapes("https://hooks.slack.com/serv"+dotted+"ces/T0123ABCD/B0123ABCD/"+secret, Mode{}), secret[6:len(secret)-4])
	for _, text := range []string{"deploy --pr" + dotless + "vate-key " + value, "Cook" + dotless + "e: session=" + value,
		"next https%3A%2F%2Fy.example%2Fz%3Fpr" + dotless + "vatekey%3D" + value} {
		shapeLeaks(t, Shared(text), value)
	}
	if got := compactName("Cl" + dotless + "ent-Secret"); got != "clientsecret" {
		t.Errorf("compactName gave %q", got)
	}
	if !SecretFile("~/.PROFILE", nil, nil) || SecretFile("~/.PROF"+dotted+"LE", nil, nil) {
		t.Errorf("a shell startup file name was not lowered as Python lowers it")
	}
	always := func(string) bool { return true }
	if !readsSecret("TAIL .env", always) || readsSecret("TA"+dotted+"L .env", always) {
		t.Errorf("a reader's name was not lowered as Python lowers it")
	}
	if got := pyLower("AP" + dotted + "KEY"); got != "api"+string(rune(0x307))+"key" {
		t.Errorf("pyLower gave %q", got)
	}
}
