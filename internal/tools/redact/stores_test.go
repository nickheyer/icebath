package redact

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Synthetic weak password lacking a vendor prefix or high entropy, caught only by store passes.
const storeWeak = "hunter2weak"

// storeStars replaces matched store secrets with "***" to verify exact masked spans.
func storeStars(string) string { return "***" }

// storeRendered adds 1-based line gutters matching file-read tool formatting.
func storeRendered(text string) string {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strconv.Itoa(i+1) + "|" + line
	}
	return strings.Join(lines, "\n")
}

// storeOutputs runs text through numbered file-read, raw file-read, and secret terminal-read modes.
func storeOutputs(text string) []string {
	return []string{
		Shapes(storeRendered(text), Mode{Force: true, Read: true, Secret: true}),
		Shapes(text, Mode{Force: true, Read: true, Secret: true}),
		Shapes(text, Mode{Force: true, Secret: true}),
	}
}

// All credential store formats mask weak passwords across direct storeLines calls, file reads, and terminal reads.
func TestStoreLinesMaskEveryStore(t *testing.T) {
	for body, want := range map[string]string{
		"[default]\naws_access_key_id = AKIAIOSFODNN7EXAMPLE\naws_secret_access_key = " + storeWeak + "\n": "[default]\naws_access_key_id = AKIAIOSFODNN7EXAMPLE\naws_secret_access_key = ***\n",
		"machine api.example.com\n  login bob\n  password " + storeWeak + "\n":                             "machine api.example.com\n  login bob\n  password ***\n",
		"machine api.example.com login bob password " + storeWeak + "\n":                                   "machine api.example.com login bob password ***\n",
		"db.example.com:5432:app:bob:" + storeWeak + "\n":                                                  "db.example.com:5432:app:bob:***\n",
		"//registry.npmjs.org/:_authToken=" + storeWeak + "\n":                                             "//registry.npmjs.org/:_authToken=***\n",
		"[pypi]\nusername = __token__\npassword = " + storeWeak + "\n":                                     "[pypi]\nusername = __token__\npassword = ***\n",
	} {
		if got := storeLines(body, storeStars); got != want {
			t.Errorf("storeLines(%q) = %q, not %q", body, got, want)
		}
		if got := storeLines(storeRendered(body), storeStars); got != storeRendered(want) {
			t.Errorf("storeLines(numbered %q) = %q, want %q", body, got, storeRendered(want))
		}
	}
	for _, body := range []string{
		"[default]\naws_access_key_id = AKIAIOSFODNN7EXAMPLE\naws_secret_access_key = " + storeWeak + "\n",
		"[work]\naws_secret_access_key=" + storeWeak + "\n",
		"machine api.example.com\n  login bob\n  password " + storeWeak + "\n",
		"machine api.example.com login bob password " + storeWeak + "\n",
		"db.example.com:5432:app:bob:" + storeWeak + "\n",
		"//registry.npmjs.org/:_authToken=" + storeWeak + "\n",
		"[pypi]\nusername = __token__\npassword = " + storeWeak + "\n",
		"https://bob:" + storeWeak + "@github.com\n",
	} {
		for _, out := range storeOutputs(body) {
			if strings.Contains(out, storeWeak) {
				t.Errorf("store %q leaked secret in %q", body, out)
			}
		}
	}
}

// Quoted netrc values and INI values containing spaces mask completely regardless of spacing around '=' or ':'.
func TestStoreLinesMaskQuotedAndSpacedValuesWhole(t *testing.T) {
	for body, want := range map[string]string{
		`machine h login bob password "a b ` + storeWeak + `"` + "\n": "machine h login bob password ***\n",
		"[pypi]\npassword = correct horse " + storeWeak + "\n":        "[pypi]\npassword = ***\n",
		"[pypi]\npassword=correct horse " + storeWeak + "\n":          "[pypi]\npassword=***\n",
		"[pypi]\npassword =correct horse " + storeWeak + "\n":         "[pypi]\npassword =***\n",
		"[pypi]\npassword : correct horse " + storeWeak + "\n":        "[pypi]\npassword : ***\n",
		"[pypi]\npassword: correct horse " + storeWeak + "\n":         "[pypi]\npassword: ***\n",
		"[pypi]\npassword:correct horse " + storeWeak + "\n":          "[pypi]\npassword:***\n",
		"[profile x]\naws_session_token = " + storeWeak + "\n":        "[profile x]\naws_session_token = ***\n",
		"password = correct horse " + storeWeak + "\n":                "password = ***\n",
	} {
		if got := storeLines(body, storeStars); got != want {
			t.Errorf("storeLines(%q) = %q, not %q", body, got, want)
		}
		for _, out := range storeOutputs(body) {
			if strings.Contains(out, storeWeak) {
				t.Errorf("store line %q leaked secret in %q", body, out)
			}
		}
	}
	if got := storeLines("machine h login bob password "+storeWeak+"\n", storeStars); got != "machine h login bob password ***\n" {
		t.Errorf("_netrc line redacted as %q", got)
	}
}

// Colon separators only apply below an INI [section] header; "api key" is the only multiword INI key allowed.
func TestStoreLinesINIKeys(t *testing.T) {
	for body, want := range map[string]string{
		"[x]\npassword: " + storeWeak + "\n":             "[x]\npassword: ***\n",
		"[ -f ~/.x ]\npassword: " + storeWeak + "\n":     "[ -f ~/.x ]\npassword: " + storeWeak + "\n",
		"password: " + storeWeak + "\n":                  "password: " + storeWeak + "\n",
		"[openai]\napi key = Zq8xR2vT9pL4mN7kQwEr\n":     "[openai]\napi key = ***\n",
		"[openai]\nAPI Key = Zq8xR2vT9pL4mN7kQwEr\n":     "[openai]\nAPI Key = ***\n",
		"[x]\nmy key = Zq8xR2vT9pL4mN7kQwEr\n":           "[x]\nmy key = Zq8xR2vT9pL4mN7kQwEr\n",
		"[x]\ntokenizer = cl100k_base\n":                 "[x]\ntokenizer = cl100k_base\n",
		"[x]\nusername = bob smith\n":                    "[x]\nusername = bob smith\n",
		"[x]\npassword = $DB_PASSWORD_FILE\n":            "[x]\npassword = ***\n",
		"[x]\napi_token = os.getenv('API_TOKEN')\n":      "[x]\napi_token = os.getenv('API_TOKEN')\n",
		"[x]\npassword = true\n":                         "[x]\npassword = true\n",
		"password=" + storeWeak + "\n":                   "password=" + storeWeak + "\n",
		"password=correct #horse\n":                      "password=correct #horse\n",
		"5|password = " + storeWeak + "\n":               "5|password = ***\n",
		"6:password = " + storeWeak + "\n":               "6:password = ***\n",
		"7-password = " + storeWeak + "\n":               "7-password = ***\n",
		"     8\tpassword = " + storeWeak + "\n":         "     8\tpassword = ***\n",
		"  password = " + storeWeak + "  \r\n":           "  password = ***  \r\n",
		"[x]\npassword = «redacted-secret»\n":            "[x]\npassword = «redacted-secret»\n",
		"[x]\npassword = ***\n":                          "[x]\npassword = ***\n",
		"[x]\nsecret_access_key = abc def ghi jkl mno\n": "[x]\nsecret_access_key = ***\n",
		"[x]  \npassword: " + storeWeak + "\n":           "[x]  \npassword: ***\n",
		"[x] ; note\npassword: " + storeWeak + "\n":      "[x] ; note\npassword: " + storeWeak + "\n",
		"1|[x]\n2|password: " + storeWeak + "\n":         "1|[x]\n2|password: ***\n",
	} {
		if got := storeLines(body, storeStars); got != want {
			t.Errorf("storeLines(%q) = %q, not %q", body, got, want)
		}
	}
}

// .npmrc preserves standalone ${NAME} and ${NAME?} references while masking literal secrets to the end of the line.
func TestStoreLinesNPMReferences(t *testing.T) {
	for _, value := range []string{"${NPM_TOKEN}", `"${NPM_TOKEN}"`, "${NPM_TOKEN?}", "${NPM_TOKEN}\r"} {
		text := "//registry.npmjs.org/:_authToken=" + value + "\n"
		if got := storeLines(text, storeStars); got != text {
			t.Errorf("storeLines(%q) = %q", text, got)
		}
		for _, out := range []string{
			Shapes(text, Mode{Force: true, Read: true, Secret: true}),
			Shapes(text, Mode{Force: true, Secret: true}),
		} {
			if !strings.Contains(out, value) {
				t.Errorf("reference %q was removed: %q", value, out)
			}
		}
	}
	for value, want := range map[string]string{
		"${NPM_TOKEN} " + storeWeak:  "***",
		"${NPM_TOKEN}\t" + storeWeak: "***",
		storeWeak + " tail":          "***",
		storeWeak + " tail  ":        "***  ",
	} {
		text := "//registry.npmjs.org/:_authToken=" + value + "\n"
		if got := storeLines(text, storeStars); got != "//registry.npmjs.org/:_authToken="+want+"\n" {
			t.Errorf("storeLines(%q) = %q", text, got)
		}
		for _, out := range storeOutputs(text) {
			if strings.Contains(out, storeWeak) {
				t.Errorf("npm value %q leaked secret in %q", value, out)
			}
		}
	}
	for _, key := range []string{"_auth", "_password"} {
		if got := storeLines("//r.example.com/:"+key+" = "+storeWeak+"\n", storeStars); got != "//r.example.com/:"+key+" = ***\n" {
			t.Errorf("npm key %s redacted as %q", key, got)
		}
	}
}

// Netrc handles multiple machine entries, ambiguous password tokens, and Python whitespace;
// .pgpass allows '=' and '#' in database/user fields but not host/port.
func TestStoreLinesNetrcAndPgpassEdges(t *testing.T) {
	text := "machine a login u password " + storeWeak + "1 machine b login v password " + storeWeak + "2\n"
	if got := storeLines(text, storeStars); got != "machine a login u password *** machine b login v password ***\n" {
		t.Errorf("two-machine line redacted as %q", got)
	}
	for _, out := range storeOutputs(text) {
		if strings.Contains(out, storeWeak) || !strings.Contains(out, "machine b login v password") {
			t.Errorf("two-machine line leaked secret or dropped label: %q", out)
		}
	}
	for line, want := range map[string]string{
		"machine h login password password " + storeWeak: "machine h login password password ***",
		"machine h login password " + storeWeak:          "machine h login password ***",
		"default login password " + storeWeak:            "default login password ***",
		"machine h login u password :" + storeWeak:       "machine h login u password ***",
		"machine h login u password =" + storeWeak:       "machine h login u password ***",
		"localhost:5432:app:build#bot:" + storeWeak:      "localhost:5432:app:build#bot:***",
		"localhost:5432:a=b:bob:" + storeWeak:            "localhost:5432:a=b:bob:***",
		"machine h login u password ***":                 "machine h login u password ***",
		"machine h login u password «redacted-secret»":   "machine h login u password «redacted-secret»",
		"machine h login u password =«redacted-secret»":  "machine h login u password =«redacted-secret»",
		"machine h port 443 account acme login u":        "machine h port 443 account acme login u",
		"passwordless " + storeWeak:                      "passwordless " + storeWeak,
		"# password " + storeWeak:                        "# password " + storeWeak,
		"h:5432:db:u:***":                                "h:5432:db:u:***",
		"h:5432:db:u:«redacted-secret»":                  "h:5432:db:u:«redacted-secret»",
		"export PATH=/a:/b:/c:/d:/e":                     "export PATH=/a:/b:/c:/d:/e",
		"h#x:5432:db:u:" + storeWeak:                     "h#x:5432:db:u:" + storeWeak,
		"h:54=32:db:u:" + storeWeak:                      "h:54=32:db:u:" + storeWeak,
		"machine h login password default":               "machine h login password ***",
		"password" + string(rune(0xa0)) + storeWeak:      "password" + string(rune(0xa0)) + "***",
		"password\x1c" + storeWeak:                       "password\x1c***",
		"passwordé " + storeWeak:                         "passwordé " + storeWeak,
	} {
		if got := storeLines(line+"\n", storeStars); got != want+"\n" {
			t.Errorf("storeLines(%q) = %q, not %q", line, got, want+"\n")
		}
	}
	for _, line := range []string{
		"machine h login password password " + storeWeak,
		"machine h login password " + storeWeak,
		"default login password " + storeWeak,
		"machine h login u password :" + storeWeak,
		"machine h login u password =" + storeWeak,
		"localhost:5432:app:build#bot:" + storeWeak,
		"localhost:5432:a=b:bob:" + storeWeak,
	} {
		for _, out := range storeOutputs(line + "\n") {
			if strings.Contains(out, storeWeak) {
				t.Errorf("line %q leaked secret in %q", line, out)
			}
		}
	}
}

// Backslash escapes in netrc preserve escaped spaces, escaped quotes, and trailing backslashes inside the masked token.
func TestStoreLinesNetrcEscapes(t *testing.T) {
	for line, leak := range map[string]string{
		"machine example.com login bob password open\\ sesame\n":  "sesame",
		`machine h login bob password "open\"sesame tail"` + "\n": `sesame tail"`,
		"machine h login bob password open\\\n":                   "open",
	} {
		if got := storeLines(line, storeStars); strings.Contains(got, leak) {
			t.Errorf("storeLines(%q) = %q", line, got)
		}
		for _, out := range []string{
			Shapes(line, Mode{Force: true, Read: true, Secret: true}),
			Shapes(line, Mode{Force: true, Secret: true}),
		} {
			if strings.Contains(out, leak) {
				t.Errorf("line %q leaked secret in %q", line, out)
			}
		}
	}
}

// Golden outputs for netrc masking using nonreusable markers on file reads and Ends on terminal output.
func TestStoreLinesNetrcGolden(t *testing.T) {
	for _, c := range [][3]string{
		{"machine example.com login bob password hunter2weak port x\n",
			"machine example.com login bob password «redacted-secret» port x\n",
			"machine example.com login bob password *** port x\n"},
		{"machine a login u password hunter2weak1 machine b login v password hunter2weak2\n",
			"machine a login u password «redacted-secret» machine b login v password «redacted-secret»\n",
			"machine a login u password *** machine b login v password ***\n"},
		{`machine h login bob password "a b hunter2weak"` + "\n",
			"machine h login bob password «redacted-secret»\n",
			"machine h login bob password ***\n"},
		{"default login password password hunter2weak\n",
			"default login password password «redacted-secret»\n",
			"default login password password ***\n"},
		{"machine h login u password :hunter2weak\n",
			"machine h login u password «redacted-secret»\n",
			"machine h login u password ***\n"},
		{"machine h login u password hunter2weak\n",
			"machine h login u password «redacted-secret»\n",
			"machine h login u password ***\n"},
		{`machine h login bob password "open sesame tail"` + "\n",
			"machine h login bob password «redacted-secret»\n",
			`machine h login bob password "open ...ail"` + "\n"},
	} {
		if got := storeLines(c[0], nonreusable); got != c[1] {
			t.Errorf("storeLines(%q, nonreusable) = %q, not %q", c[0], got, c[1])
		}
		if got := storeLines(c[0], Ends); got != c[2] {
			t.Errorf("storeLines(%q, Ends) = %q, not %q", c[0], got, c[2])
		}
		if got := Shapes(c[0], Mode{Force: true, Read: true, Secret: true}); got != c[1] {
			t.Errorf("file read of %q = %q, want %q", c[0], got, c[1])
		}
		if got := Shapes(c[0], Mode{Force: true, Secret: true}); got != c[2] {
			t.Errorf("cat of %q = %q, want %q", c[0], got, c[2])
		}
		if got := Command("", c[0], "cat ~/.netrc", Mode{Force: true}, nil); got != c[2] {
			t.Errorf("cat ~/.netrc of %q = %q, want %q", c[0], got, c[2])
		}
	}
}

// AWS credential_process = commands below a [section] header stay readable while companion tokens mask.
func TestStoreLinesKeepTheAWSCredentialProcess(t *testing.T) {
	for _, sep := range []string{" = ", "="} {
		text := "[profile p]\ncredential_process" + sep + "aws-vault export prod --format=json\naws_session_token" + sep + storeWeak + "\n"
		for _, out := range storeOutputs(text) {
			if !strings.Contains(out, "credential_process"+sep+"aws-vault export prod --format=json") || strings.Contains(out, storeWeak) {
				t.Errorf("AWS store with %q redacted as %q", sep, out)
			}
		}
		if got := storeLines(text, storeStars); !strings.Contains(got, "credential_process"+sep+"aws-vault export prod --format=json") {
			t.Errorf("storeLines on AWS store with %q gave %q", sep, got)
		}
	}
	text := "[profile p]\ncredential_process = aws-vault export prod\naws_session_token = " + storeWeak + "\n"
	if got, want := storeLines(text, storeStars), "[profile p]\ncredential_process = aws-vault export prod\naws_session_token = ***\n"; got != want {
		t.Errorf("storeLines(%q) = %q, not %q", text, got, want)
	}
	// Remainder of credential_process line is mid-line so the INI pass does not treat it as a separate key.
	text = "[profile p]\ncredential_process = password: " + storeWeak + "\n"
	if got := storeLines(text, storeStars); got != text {
		t.Errorf("credential_process command was parsed as an INI line: %q", got)
	}
}

// credential_process exemption applies only to AWS INI sections, not .env, shell startup, config.yaml, or shell tests.
func TestStoreLinesScopeTheAWSExemption(t *testing.T) {
	opaque := "aB3dE5fG7hJ9" + "kL1mN3pQ5rS7tU9"
	for _, line := range []string{
		"credential_process=" + opaque,
		"credential_process: " + opaque,
		"credential_process = " + opaque,
		"[ -f ~/.x ]\ncredential_process=" + opaque,
	} {
		for _, out := range storeOutputs(line + "\n") {
			if strings.Contains(out, opaque) {
				t.Errorf("line %q leaked secret in %q", line, out)
			}
		}
	}
}

// awsProcessKeys returns spans of credential_process = keys after the first INI section header, including line gutters.
func TestAWSProcessKeys(t *testing.T) {
	for text, want := range map[string][][2]int{
		"[profile p]\ncredential_process = x\n":                            {{12, 33}},
		"credential_process = a\n[default]\ncredential_process=b\n":        {{33, 52}},
		"1|[default]\n2|credential_process = x":                            {{12, 35}},
		"[default]\ncredential_process=a\n[work]\n  credential_process =b": {{10, 29}, {38, 60}},
		"credential_process = x\n":                                         nil,
		"[ -f ~/.x ]\ncredential_process=x\n":                              nil,
		"[default]\naws_secret_access_key = x\n":                           nil,
		"[default]\nmy_credential_process = x\n":                           nil,
	} {
		got := awsProcessKeys(text)
		if len(got) != len(want) {
			t.Errorf("awsProcessKeys(%q) = %v, not %v", text, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("awsProcessKeys(%q) = %v, not %v", text, got, want)
			}
		}
	}
}

// outside transforms text between spans while preserving spans and preventing mid-line splits from matching BOL anchors.
func TestOutsideKeepsSpansAndLineStarts(t *testing.T) {
	word := regexp.MustCompile(`(?m)^([a-z]+)`)
	fn := func(text string) string { return word.ReplaceAllString(text, "<$1>") }
	for _, c := range []struct {
		text  string
		spans [][2]int
		want  string
	}{
		{"ab:cd\nef", nil, "<ab>:cd\n<ef>"},
		{"ab:cd\nef", [][2]int{{1, 3}}, "<a>b:cd\n<ef>"},
		{"ab:cd\nef:gh", [][2]int{{1, 3}, {8, 9}}, "<a>b:cd\n<ef>:gh"},
		{"ab", [][2]int{{0, 2}}, "ab"},
	} {
		if got := outside(c.text, c.spans, fn); got != c.want {
			t.Errorf("outside(%q, %v) = %q, not %q", c.text, c.spans, got, c.want)
		}
	}
}

// Non-secret shell startup lines pass through storeLines and Shapes unchanged; password lines in code mode stay unmasked.
func TestStoreLinesLeaveShellLinesAlone(t *testing.T) {
	rc := "# password manager setup\nexport PATH=/a:/b:/c:/d:/e\nexport EDITOR=vim\n"
	if got := storeLines(rc, storeStars); got != rc {
		t.Errorf("storeLines modified startup file: %q", got)
	}
	if got := Shapes(rc, Mode{Force: true, Secret: true}); got != rc {
		t.Errorf("Shapes modified startup file: %q", got)
	}
	if got := Shapes("password = "+storeWeak+"\n", Mode{Code: true}); got != "password = "+storeWeak+"\n" {
		t.Errorf("code-mode file was modified: %q", got)
	}
}

// Long lines of secret keywords without separators scan in linear time across storeLines, Shapes, and Command.
func TestStoreLinesScanLinear(t *testing.T) {
	text := strings.Repeat("token", 16000)
	linearRun(t, "storeLines over keyword line", func() {
		if got := storeLines(text, storeStars); got != text {
			t.Errorf("keyword line was modified")
		}
	})
	linearRun(t, "storeLines over keyword line below header", func() {
		if got := storeLines("[x]\n"+text, storeStars); got != "[x]\n"+text {
			t.Errorf("keyword line below header was modified")
		}
	})
	linearRun(t, "Shapes over keyword line in secret mode", func() {
		if got := Shapes(text, Mode{Force: true, Secret: true}); got != text {
			t.Errorf("Shapes modified keyword line")
		}
	})
	linearRun(t, "Command cat ~/.pypirc over keyword line", func() {
		if got := Command("", text, "cat ~/.pypirc", Mode{Force: true}, nil); got != text {
			t.Errorf("Command modified keyword line")
		}
	})
}

// Terminal commands reading credential stores (cat, PowerShell Get-Content/gc) trigger full store redaction.
func TestStoreLinesThroughTheTerminal(t *testing.T) {
	storeCat := func(text, command string) string { return Command("", text, command, Mode{Force: true}, nil) }
	for _, c := range []struct{ path, body string }{
		{"~/.netrc", `machine h login bob password "a b ` + storeWeak + `"` + "\n"},
		{"~/_netrc", "machine h login bob password " + storeWeak + "\n"},
		{"~/.pypirc", "[pypi]\npassword = correct horse " + storeWeak + "\n"},
		{"~/.pypirc", "[pypi]\npassword=correct horse " + storeWeak + "\n"},
		{"~/.pypirc", "[pypi]\npassword =correct horse " + storeWeak + "\n"},
		{"~/.pypirc", "[pypi]\npassword : correct horse " + storeWeak + "\n"},
		{"~/.pypirc", "[pypi]\npassword: correct horse " + storeWeak + "\n"},
		{"~/.pypirc", "[pypi]\npassword:correct horse " + storeWeak + "\n"},
		{"~/.aws/config", "[profile x]\naws_session_token = " + storeWeak + "\n"},
		{".npmrc", "//registry.npmjs.org/:_authToken=${NPM_TOKEN} " + storeWeak + "\n"},
		{".npmrc", "//registry.npmjs.org/:_authToken=${NPM_TOKEN}\t" + storeWeak + "\n"},
		{".npmrc", "//registry.npmjs.org/:_authToken=" + storeWeak + " tail\n"},
		{"~/.netrc", "machine h login password password " + storeWeak + "\n"},
		{"~/.netrc", "machine h login password " + storeWeak + "\n"},
		{"~/.netrc", "default login password " + storeWeak + "\n"},
		{"~/.netrc", "machine h login u password :" + storeWeak + "\n"},
		{"~/.netrc", "machine h login u password =" + storeWeak + "\n"},
		{"~/.netrc", "localhost:5432:app:build#bot:" + storeWeak + "\n"},
		{"~/.netrc", "localhost:5432:a=b:bob:" + storeWeak + "\n"},
	} {
		if got := storeCat(c.body, "cat "+c.path); strings.Contains(got, storeWeak) {
			t.Errorf("cat %s of %q gave %q", c.path, c.body, got)
		}
	}
	for _, value := range []string{"${NPM_TOKEN}", `"${NPM_TOKEN}"`, "${NPM_TOKEN?}", "${NPM_TOKEN}\r"} {
		if got := storeCat("//registry.npmjs.org/:_authToken="+value+"\n", "cat .npmrc"); !strings.Contains(got, value) {
			t.Errorf("cat .npmrc dropped reference %q: %q", value, got)
		}
	}
	two := "machine a login u password " + storeWeak + "1 machine b login v password " + storeWeak + "2\n"
	if got := storeCat(two, "cat ~/.netrc"); strings.Contains(got, storeWeak) || !strings.Contains(got, "machine b login v password") {
		t.Errorf("cat ~/.netrc of two-machine line gave %q", got)
	}
	for _, sep := range []string{" = ", "="} {
		text := "[profile p]\ncredential_process" + sep + "aws-vault export prod --format=json\naws_session_token" + sep + storeWeak + "\n"
		if got := storeCat(text, "cat ~/.aws/config"); !strings.Contains(got, "credential_process"+sep+"aws-vault export prod --format=json") ||
			strings.Contains(got, storeWeak) {
			t.Errorf("cat ~/.aws/config with %q gave %q", sep, got)
		}
	}
	opaque := "aB3dE5fG7hJ9" + "kL1mN3pQ5rS7tU9"
	for _, c := range []struct{ path, line string }{
		{".env", "credential_process=" + opaque},
		{"~/.zshrc", "credential_process=" + opaque},
		{"~/.icebath/config.yaml", "credential_process: " + opaque},
		{"~/.aws/config", "credential_process = " + opaque},
		{"~/.bashrc", "[ -f ~/.x ]\ncredential_process=" + opaque},
	} {
		if got := storeCat(c.line+"\n", "cat "+c.path); strings.Contains(got, opaque) {
			t.Errorf("cat %s of %q gave %q", c.path, c.line, got)
		}
	}
	for line, leak := range map[string]string{
		"machine example.com login bob password open\\ sesame\n":  "sesame",
		`machine h login bob password "open\"sesame tail"` + "\n": `sesame tail"`,
		"machine h login bob password open\\\n":                   "open",
	} {
		if got := storeCat(line, "cat ~/.netrc"); strings.Contains(got, leak) {
			t.Errorf("cat ~/.netrc of %q gave %q", line, got)
		}
	}
	netrc := "machine api.example.com login bob password " + storeWeak + "\n"
	for _, command := range []string{`gc ~\_netrc`, `GC -Raw ~\_netrc`, `Get-Content -Path:~\_netrc`, `Get-Content -LiteralPath:'C:\Users\bob\_netrc'`} {
		if got := storeCat(netrc, command); strings.Contains(got, storeWeak) || !strings.Contains(got, "machine api.example.com login bob password") {
			t.Errorf("%s gave %q", command, got)
		}
	}
}

// INI key matching folds Turkish 'İ' and 'ı' to 'i' like Python IGNORECASE across keys and "api key".
func TestStoreLinesPythonCaseBlindI(t *testing.T) {
	dotless, dotted := string(rune(0x131)), string(rune(0x130))
	for body, want := range map[string]string{
		"[x]\nkullan" + dotless + "c" + dotless + "_password = " + storeWeak + "\n": "[x]\nkullan" + dotless + "c" + dotless + "_password = ***\n",
		"[x]\nG" + dotted + "ZL" + dotted + "_PASSWORD = " + storeWeak + "\n":       "[x]\nG" + dotted + "ZL" + dotted + "_PASSWORD = ***\n",
		"[openai]\nap" + dotless + " key = Zq8xR2vT9pL4mN7kQwEr\n":                  "[openai]\nap" + dotless + " key = ***\n",
		"[openai]\nAP" + dotted + " KEY = Zq8xR2vT9pL4mN7kQwEr\n":                   "[openai]\nAP" + dotted + " KEY = ***\n",
	} {
		if got := storeLines(body, storeStars); got != want {
			t.Errorf("storeLines(%q) = %q, not %q", body, got, want)
		}
	}
	ascii := Shapes("api_key = Zq7x9LmP2kkQ8vW3nR5t\n", Mode{Read: true, Secret: true})
	if got, want := Shapes("ap"+dotless+"_key = Zq7x9LmP2kkQ8vW3nR5t\n", Mode{Read: true, Secret: true}),
		strings.Replace(ascii, "api", "ap"+dotless, 1); got != want || strings.Contains(got, "Zq7x9LmP2kkQ8vW3nR5t") {
		t.Errorf("secret file read with dotless i gave %q, want %q", got, want)
	}
}
