package redact

import (
	"fmt"
	"strings"
	"testing"
)

// Config secrets written key = value have only their value masked: quoted and unquoted, INI sections, TOML dotted keys with a comment
// after, a line number gutter with a CRLF ending, the one blank of api key, a dotted key after a plain word, and export
func TestSpacedMasksConfigSecrets(t *testing.T) {
	mask := func(string) string { return "MASK" }
	for text, want := range map[string]string{
		"password = \"hunter2\"\n":                               "password = \"MASK\"\n",
		"[database]\npassword = 'x9Kp2LmQ'\n":                    "[database]\npassword = 'MASK'\n",
		"[server]\ndb.password = \"S3cretVal\"  # prod\n":        "[server]\ndb.password = \"MASK\"  # prod\n",
		"  5|password = \"abc123def456\"\r\n":                    "  5|password = \"MASK\"\r\n",
		"secret = a1b2c3d4e5f6a7b8c9d0e1f2\n":                    "secret = MASK\n",
		"[vendor]\nAPI Key = 9f8e7d6c5b4a39281706f5e4d3c2b1a0\n": "[vendor]\nAPI Key = MASK\n",
		"service.API Key = a1b2c3d4e5f6a7b8c9d0e1f2\n":           "service.API Key = MASK\n",
		"api db.password = \"hunter2\"\n":                        "api db.password = \"MASK\"\n",
		"password = \"hunter 2 horse\"\n":                        "password = \"MASK\"\n",
		"db_password = \"hunter 2 horse\"\n":                     "db_password = \"MASK\"\n",
		"DB_PASSWORD = \"hunter 2 horse\"\n":                     "DB_PASSWORD = \"MASK\"\n",
		"client_secret = \"hunter 2 horse\"\n":                   "client_secret = \"MASK\"\n",
		"db.password = Sup3rS3cret!\npassword = \"An0therS3cret!\"\nexport password = Th1rdS3cret!\n": "db.password = MASK\n" +
			"password = \"MASK\"\nexport password = MASK\n",
		"token = 9f8e7d6c5b4a39281706f5e4d3c2b1a0 ; ini comment\n": "token = MASK ; ini comment\n",
		"password=\"x\" = \"y\"":                                   "password=\"x\" = \"y\"",
	} {
		if got := spaced(text, mask); got != want {
			t.Errorf("spaced(%q) = %q, not %q", text, got, want)
		}
	}
}

// Through the shapes a spaced config secret is masked at a boundary that forces masking and in a read of a file that holds secrets, and
// a quoted value with blanks inside is masked whole; the keys stay
func TestSpacedThroughShapes(t *testing.T) {
	for text, secret := range map[string]string{
		"password = \"hunter2\"\n":                               "hunter2",
		"[database]\npassword = 'x9Kp2LmQ'\n":                    "x9Kp2LmQ",
		"[server]\ndb.password = \"S3cretVal\"  # prod\n":        "S3cretVal",
		"  5|password = \"abc123def456\"\r\n":                    "abc123def456",
		"secret = a1b2c3d4e5f6a7b8c9d0e1f2\n":                    "a1b2c3d4e5f6a7b8c9d0e1f2",
		"[vendor]\nAPI Key = 9f8e7d6c5b4a39281706f5e4d3c2b1a0\n": "9f8e7d6c5b4a39281706f5e4d3c2b1a0",
		"service.API Key = a1b2c3d4e5f6a7b8c9d0e1f2\n":           "a1b2c3d4e5f6a7b8c9d0e1f2",
		"api db.password = \"hunter2\"\n":                        "hunter2",
	} {
		for _, m := range []Mode{{Force: true}, {Secret: true}} {
			if got := Shapes(text, m); strings.Contains(got, secret) {
				t.Errorf("Shapes(%q, %+v) = %q", text, m, got)
			}
		}
	}
	for _, key := range []string{"password", "db_password", "DB_PASSWORD", "client_secret"} {
		if got := Shapes(key+" = \"hunter 2 horse\"\n", Mode{}); strings.Contains(got, "hunter") || strings.Contains(got, "horse") {
			t.Errorf("the quoted value of %s kept a word: %q", key, got)
		}
	}
	out := Shapes("db.password = Sup3rS3cret!\npassword = \"An0therS3cret!\"\nexport password = Th1rdS3cret!\n", Mode{})
	for _, secret := range []string{"Sup3rS3cret!", "An0therS3cret!", "Th1rdS3cret!"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q is left in %q", secret, out)
		}
	}
	if !strings.Contains(out, "db.password") {
		t.Errorf("the dotted key is gone from %q", out)
	}
}

// Source code that spaces its = the same way stays byte for byte: calls, attribute paths, literals of code, empty and message strings,
// keys that only mention a credential, comparisons, arrows, concatenation and template references. So does prose and ==
func TestSpacedKeepsSourceCode(t *testing.T) {
	for _, line := range []string{
		`password = getpass.getpass("Password: ")`,
		"auth = HTTPBasicAuth(user, password)",
		"credentials = session.get_credentials()",
		"self.password = password",
		"this.secret = secret;",
		"  auth = None",
		`  password = ""`,
		"  password = input()",
		"token = wintypes.HANDLE()",
		"auth_store = _load_auth_store()",
		"api.token = self._access_token",
		"password = os.environ",
		`password = os.environ["DB_PASSWORD"]`,
		"secret = null",
		"token = tokens[0]",
		"auth = a or b",
		`auth_type = "oauth"`,
		`auth = "header"`,
		`no_token_msg = "no Codex OAuth token found (run: icebath model)"`,
		"password => value",
		"password =~ /re/",
		`password = "prefix-" + suffix`,
		`secret = "${SECRET}"`,
	} {
		text := "```python\n" + line + "\n```\n"
		if got := spaced(text, Ends); got != text {
			t.Errorf("spaced(%q) = %q", text, got)
		}
		for _, m := range []Mode{{}, {Force: true}} {
			if got := Shapes(text, m); got != text {
				t.Errorf("Shapes(%q, %+v) = %q", text, m, got)
			}
		}
	}
	for _, text := range []string{"I have password = foo and other things", "password == expected\nassert cfg.password == other\n"} {
		if got := spaced(text, Ends); got != text {
			t.Errorf("spaced(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
}

// Where a key names a secret: a bare key with no dot or blank but that of api.key or api key, and a dotted key with the word after a
// first part or before a later dot
func TestSpacedKey(t *testing.T) {
	for _, c := range []struct {
		name   string
		dotted bool
		want   bool
	}{
		{"password", false, true},
		{"api key", false, true},
		{"API.Key", false, true},
		{"api.token", false, false},
		{"db.password", false, false},
		{"username", false, false},
		{"a b", false, false},
		{"api key.x", false, false},
		{"db.password", true, true},
		{"password.db", true, true},
		{".password", true, false},
		{"password.", true, false},
		{"a.b.password.", true, true},
		{"app.name", true, false},
	} {
		if got := spacedKey(c.name, c.dotted); got != c.want {
			t.Errorf("spacedKey(%q, %v) = %v, not %v", c.name, c.dotted, got, c.want)
		}
	}
}

// Which unquoted values are code and which quoted ones are config secrets
func TestSpacedValueShapes(t *testing.T) {
	for _, c := range []struct {
		key, value string
		want       bool
	}{
		{"password", "password", true},
		{"self.password", "Password", true},
		{"x", "None", true},
		{"x", "nil", true},
		{"x", "undefined", true},
		{"x", "abc;", true},
		{"x", "f(x)", true},
		{"x", "a[0]", true},
		{"x", "{a}", true},
		{"token", "local", true},
		{"token", "AUTH_TOKEN_ENV_VARIABLE_NAME", true},
		{"token", "self.x1y2z3w4v5u6t7s8", true},
		{"secret", "a1b2c3d4e5f6a7b8c9d0e1f2", false},
		{"token", "a1b2c3d4e5f6a7b8c9d0", false},
		// A superscript two is a digit as Python's str.isdigit reads it, so the name holds one
		{"token", "AbCdEfGhIjKlMnOp" + string(rune(0x00b2)), false},
		{"x", "Zq8xR2vT9pL4mN7k!", false},
		{"API Key", "9f8e7d6c5b4a39281706f5e4d3c2b1a0", false},
	} {
		if got := codeExpression(c.key, c.value); got != c.want {
			t.Errorf("codeExpression(%q, %q) = %v, not %v", c.key, c.value, got, c.want)
		}
	}
	for _, c := range []struct {
		key, value string
		want       bool
	}{
		{"password", "hunter2", true},
		{"password", "hunter 2 horse", true},
		{"  5|password", "abc", true},
		{"api.token", "x", true},
		{"db-password", "x", true},
		{"password", "Password", false},
		{"auth_type", "oauth", false},
		{"auth", "header", false},
		{"no_token_msg", "no Codex OAuth token found", false},
		{"auth", "Zq8xR2vT9pL4mN7k", true},
		{"auth", "Zq8xR2vT9p L4mN7k", false},
	} {
		if got := quotedSecret(c.key, c.value); got != c.want {
			t.Errorf("quotedSecret(%q, %q) = %v, not %v", c.key, c.value, got, c.want)
		}
	}
	for _, c := range []struct {
		key    string
		dollar bool
		want   string
	}{
		{"  5|export db.password", true, "password"},
		{"a$b", true, "a$b"},
		{"a$b", false, "b"},
		{"key", true, "key"},
		{"api key", false, "key"},
		{"é.mot-clé", false, "mot-clé"},
	} {
		if got := keyTail(c.key, c.dollar); got != c.want {
			t.Errorf("keyTail(%q, %v) = %q, not %q", c.key, c.dollar, got, c.want)
		}
	}
}

// Long runs of key characters, the one blank of api key repeated, and a gutter before a long key are each tried once
func TestSpacedLinearOnLongKeywordRuns(t *testing.T) {
	for _, text := range []string{
		strings.Repeat("password", 1500) + strings.Repeat(".", 1500) + " = ",
		"a." + strings.Repeat("password", 6000) + " = ",
		"  5|" + strings.Repeat("password", 6000) + " = ",
		strings.Repeat("api key.", 10000) + " = ",
		strings.Repeat("password", 12000) + `. = "hunter2"`,
	} {
		linearRun(t, fmt.Sprintf("the spaced pass over a run of %d characters", len(text)), func() {
			if got := spaced(text, Ends); got != text {
				t.Errorf("spaced changed a run of %d characters", len(text))
			}
		})
	}
}

// Python's IGNORECASE reads the dotted capital I and the dotless i as i, so a bare key a Turkish locale cased is a key like any other. The
// one blank of api key also joins an API KEY whose I is dotted, and that key is still no api key, as Python's lower() of its API is no api
func TestSpacedReadsIAsPythonIgnorecase(t *testing.T) {
	dotted, dotless := string(rune(0x130)), string(rune(0x131))
	mask := func(string) string { return "MASK" }
	for text, want := range map[string]string{
		"SERV" + dotted + "CE_PASSWORD = \"S3cretVal\"\n":           "SERV" + dotted + "CE_PASSWORD = \"MASK\"\n",
		"  5|serv" + dotless + "ce_password = 'x9Kp2LmQ'\r\n":       "  5|serv" + dotless + "ce_password = 'MASK'\r\n",
		"AP" + dotted + " KEY = 9f8e7d6c5b4a39281706f5e4d3c2b1a0\n": "AP" + dotted + " KEY = 9f8e7d6c5b4a39281706f5e4d3c2b1a0\n",
		// The key word gate of the config passes reads the dotted capital I of API as an i too
		"AP" + dotted + "_KEY = 9f8e7d6c5b4a39281706f5e4d3c2b1a0\n": "AP" + dotted + "_KEY = MASK\n",
	} {
		if got := spaced(text, mask); got != want {
			t.Errorf("spaced(%q) = %q, not %q", text, got, want)
		}
	}
	if m, _ := spacedAnchored.FindStringMatch("AP" + dotted + " KEY = 9f8e7d6c5b4a39281706f5e4d3c2b1a0\n"); m == nil {
		t.Errorf("spacedAnchored took no key of an API KEY whose I is dotted")
	} else if name, _, _ := group(m, "name"); name != "AP"+dotted+" KEY" {
		t.Errorf("spacedAnchored took %q as the key of an API KEY whose I is dotted", name)
	}
	got := Shapes("SERV"+dotted+"CE_PASSWORD = \"hunter 2 horse\"\n", Mode{})
	if strings.Contains(got, "hunter") || strings.Contains(got, "horse") {
		t.Errorf("the quoted value of a Turkish cased key kept a word: %q", got)
	}
}
