package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Sample phone number and its expected masked form (first and last four characters around four asterisks).
const (
	samplePhone = "+12345678912"
	maskedPhone = "+123****8912"
)

// Synthetic secret fixture and the substring that must be redacted (or full text when body is empty).
type sampleSecret struct {
	text, body string
	chatOnly   bool
}

// left returns the secret substring that must not appear after redaction.
func (s sampleSecret) left() string {
	if s.body != "" {
		return s.body
	}
	return s.text
}

// declaredKey matches the made-up key that stands in for what a plugin declares for the service it speaks to. It belongs to no real
// service and has the structure of a key no fixed prefix marks: an account number, an exclamation mark and a secret.
var declaredKey = regexp2.MustCompile(`(?<![A-Za-z_\d])(\d{8,})!([-A-Za-z0-9_]{30,})`, regexp2.None)

// maskDeclared masks the secret of every made-up declared key in text and keeps its number, the way a plugin's own mask does.
func maskDeclared(text string, _ func(string) string) string {
	if !strings.Contains(text, "!") {
		return text
	}
	return redact.Replace(declaredKey, text, func(m *regexp2.Match) string { return m.GroupByNumber(1).String() + "!***" })
}

// Representative secret fixtures by category. The masker knows the declared key only from the declaration redacting hands it.
var sampleSecrets = map[string]sampleSecret{
	"an API key":          {text: "sk-" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0", body: "a1B2c3D4e5F6g7H8i9J0"},
	"a GitHub token":      {text: "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"},
	"a declared key":      {text: "1234567890!" + strings.Repeat("AAH", 13) + "x", body: strings.Repeat("AAH", 13) + "x"},
	"an opaque bearer":    {text: "Bearer " + "Zq8Xw7Vu6Ts5Rq4Po3Nm2Lk1Ji0Hg9Fe8Dc7", body: "Zq8Xw7Vu6Ts5Rq4Po3Nm", chatOnly: true},
	"a JWT":               {text: "eyJhbGciOiJIUzI1NiJ9." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0." + strings.Repeat("Sfl", 12)},
	"a database password": {text: "postgres://admin:" + strings.Repeat("Hunter2Pw", 3) + "@db.example.invalid:5432/app", body: "Hunter2PwHunter2Pw"},
	"an env assignment":   {text: "\nDB_PASSWORD=" + strings.Repeat("Tr0ub4dor", 3) + "\n", body: "Tr0ub4dorTr0ub4dor"},
	"an RSA private key": {text: "-----BEGIN RSA PRIVATE KEY-----\nMIIEow" + strings.Repeat("IBAAKCAQEA", 6) + "\n-----END RSA PRIVATE KEY-----",
		body: "IBAAKCAQEAIBAAKCAQEA"},
}

// redacting returns a default-profile config with the given tools settings, on which a credentials declaration holds the made-up
// declared key the way a plugin's does. The masker takes that declaration the way the kernel hands it over. When the test ends the
// masker goes back to the built-in shapes and the vault fills are cleaned up.
func redacting(t *testing.T, tools ...string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_REDACT_SECRETS", "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{{Title: "Made-up declared key", Loose: true, Mask: maskDeclared}}})
	masks := redact.New()
	masks.Declaring(cfg.CredentialShapes)
	masks.Refresh()
	t.Cleanup(func() { redact.New().Refresh() })
	if len(tools) > 0 {
		path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("tools:\n  "+strings.Join(tools, "\n  ")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cfg.Close()
		redact.Forget("default")
	})
	return cfg
}

// Chat redaction preserves phone numbers when configured to show them while masking all other secrets and vault values.
func TestTheChatScrubKeepsOnlyThePhoneNumbersAProfileShows(t *testing.T) {
	for name, secret := range sampleSecrets {
		if !strings.Contains(secret.text, secret.left()) {
			t.Fatalf("expected %s text to contain %q", name, secret.left())
		}
	}
	for _, secrets := range []string{"true", "false"} {
		cfg := redacting(t, "redact_phone_numbers: false", "redact_secrets: "+secrets)
		held := "vault-filled-" + strings.Repeat("Pa55word", 3)
		redact.Fill("default", held)
		for name, secret := range sampleSecrets {
			said := "Call " + samplePhone + " now. " + secret.text + " done. The page asked for " + held + "."
			streamed, _ := ChatSettled(cfg, said, "", true)
			for surface, out := range map[string]string{"message": RedactChat(cfg, said), "streamed reply": streamed} {
				if !strings.Contains(out, samplePhone) {
					t.Errorf("with redact_secrets=%s, %s with %s dropped phone number: %q", secrets, surface, name, out)
				}
				if strings.Contains(out, secret.left()) {
					t.Errorf("with redact_secrets=%s, %s leaked %s: %q", secrets, surface, name, out)
				}
				if strings.Contains(out, held) {
					t.Errorf("with redact_secrets=%s, %s leaked vault value: %q", secrets, surface, out)
				}
			}
		}
		// A complete reply with no secrets finalizes completely.
		if got, end := ChatSettled(cfg, "All done here.", "", true); got != "All done here." || end != len("All done here.") {
			t.Errorf("plain reply returned %q at offset %d", got, end)
		}
		if RedactChat(cfg, "") != "" || RedactReply(cfg, "") != "" {
			t.Error("expected empty string for empty input")
		}
	}
}

// Phone numbers stay masked unless redact_phone_numbers is false; invalid values fall back to masked.
func TestPhoneNumbersStayMaskedUnlessTheProfileTurnsThemOff(t *testing.T) {
	for line, want := range map[string]struct{ shown, invalid bool }{
		"":                            {},
		"redact_phone_numbers: true":  {},
		"redact_phone_numbers: maybe": {invalid: true},
		"redact_phone_numbers: 2":     {invalid: true},
		"redact_phone_numbers: false": {shown: true},
		"redact_phone_numbers: no":    {shown: true},
		"redact_phone_numbers: off":   {shown: true},
		"redact_phone_numbers: 0":     {shown: true},
	} {
		var cfg *config.Config
		if line == "" {
			cfg = redacting(t)
		} else {
			cfg = redacting(t, line)
		}
		_, setting, ok := cfg.Setting(toolsconfig.RedactPhones)
		if !ok {
			t.Fatalf("missing setting %s", toolsconfig.RedactPhones)
		}
		if invalid := cfg.Invalid(setting); invalid != want.invalid {
			t.Errorf("with %q, Invalid() = %v, want %v", line, invalid, want.invalid)
		}
		said := "Call " + samplePhone + " now."
		streamed, _ := ChatSettled(cfg, said, "", true)
		for surface, out := range map[string]string{"message": RedactChat(cfg, said), "streamed reply": streamed,
			"stored reply": RedactReply(cfg, said)} {
			switch {
			case want.shown && !strings.Contains(out, samplePhone):
				t.Errorf("with %q, %s dropped phone number: %q", line, surface, out)
			case !want.shown && (strings.Contains(out, samplePhone) || !strings.Contains(out, maskedPhone)):
				t.Errorf("with %q, %s did not mask phone number to %s: %q", line, surface, maskedPhone, out)
			}
		}
	}
}

// Stored replies follow both redact_secrets and redact_phone_numbers; vault values are always stripped.
func TestTheStoredReplyFollowsBothSwitches(t *testing.T) {
	held := "vault-filled-" + strings.Repeat("Pa55word", 3)
	for _, phones := range []string{"true", "false"} {
		cfg := redacting(t, "redact_phone_numbers: "+phones)
		redact.Fill("default", held)
		for name, secret := range sampleSecrets {
			if secret.chatOnly {
				continue
			}
			out := RedactReply(cfg, "Call "+samplePhone+" now. "+secret.text+" done. The page asked for "+held+".")
			if strings.Contains(out, secret.left()) || strings.Contains(out, held) {
				t.Errorf("stored reply leaked %s or vault value: %q", name, out)
			}
			if kept := strings.Contains(out, samplePhone); kept != (phones == "false") || !kept && !strings.Contains(out, maskedPhone) {
				t.Errorf("with redact_phone_numbers=%s, stored reply for %s = %q", phones, name, out)
			}
		}
	}
	cfg := redacting(t, "redact_secrets: false")
	redact.Fill("default", held)
	key := sampleSecrets["an API key"].text
	out := RedactReply(cfg, "Call "+samplePhone+" now. "+key+" done. The page asked for "+held+".")
	if strings.Contains(out, held) {
		t.Errorf("stored reply leaked vault value with redact_secrets=false: %q", out)
	}
	if !strings.Contains(out, key) || !strings.Contains(out, samplePhone) {
		t.Errorf("stored reply was masked with redact_secrets=false: %q", out)
	}
}

// Command lines and output are masked unless redact_secrets is false and force is false; forced redaction also masks //user:password@ paths and vault values.
func TestCommandsAndTheirOutputFollowTheSwitchUnlessForced(t *testing.T) {
	password := strings.Repeat("Tr0ub4dor", 3)
	dump := "HOME=/home/ada\nDB_PASSWORD=" + password + "\n"
	pat := sampleSecrets["a GitHub token"].text
	login := "echo " + pat + " | gh auth login --with-token"
	mount := "mount -t cifs //ada:" + password + "@files/share /mnt"
	held := "vault-filled-" + strings.Repeat("Pa55word", 3)

	cfg := redacting(t)
	redact.Fill("default", held)
	if out := Redact(cfg, dump, "env", false); strings.Contains(out, password) || !strings.Contains(out, "HOME=/home/ada") {
		t.Errorf("env dump was not masked: %q", out)
	}
	if out := RedactCommand(cfg, login, false); strings.Contains(out, pat) {
		t.Errorf("command line was not masked: %q", out)
	}

	cfg = redacting(t, "redact_secrets: false")
	redact.Fill("default", held)
	if out := Redact(cfg, dump, "env", false); out != dump {
		t.Errorf("env dump was masked with redact_secrets=false: %q", out)
	}
	if out := RedactCommand(cfg, login, false); out != login {
		t.Errorf("command line was masked with redact_secrets=false: %q", out)
	}
	if out := Redact(cfg, dump, "env", true); strings.Contains(out, password) {
		t.Errorf("forced redaction did not mask env dump: %q", out)
	}
	if out := RedactCommand(cfg, login, true); strings.Contains(out, pat) {
		t.Errorf("forced redaction did not mask command line: %q", out)
	}
	for _, out := range []string{RedactCommand(cfg, mount, true), Redact(cfg, "ran "+mount, "", true)} {
		if strings.Contains(out, password) || !strings.Contains(out, "//ada:") || !strings.Contains(out, "@files/share") {
			t.Errorf("forced redaction of network path produced %q", out)
		}
	}
	if out := Redact(cfg, "The page returned "+held, "curl -s https://example.invalid", false); strings.Contains(out, held) {
		t.Errorf("command output leaked vault value: %q", out)
	}
	if out := RedactCommand(cfg, "login --password "+held, false); strings.Contains(out, held) {
		t.Errorf("command line leaked vault value: %q", out)
	}
}

// Reading the profile's config.yaml masks secret keys, while reading a project's config.yaml does not.
func TestTheProfileSettingsFileReadsAsSecret(t *testing.T) {
	cfg := redacting(t)
	password := strings.Repeat("Tr0ub4dor", 3)
	text := "database:\n  password: " + password + "\n"
	own := "cat " + filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if out := Redact(cfg, text, own, false); strings.Contains(out, password) {
		t.Errorf("profile config.yaml read was not masked: %q", out)
	}
	project := "cat " + filepath.Join(t.TempDir(), "project", "config.yaml")
	if out := Redact(cfg, text, project, false); out != text {
		t.Errorf("project config.yaml read was masked: %q", out)
	}
}

// RedactError always masks vault values from any profile, URL credentials, and secret assignments.
func TestAFailureIsMaskedForEveryProfile(t *testing.T) {
	held := "vault-filled-" + strings.Repeat("Pa55word", 3)
	redact.Fill("elsewhere", held)
	t.Cleanup(func() { redact.Forget("elsewhere") })
	password := strings.Repeat("Tr0ub4dor", 3)
	out := RedactError("login as " + held + " failed at postgres://admin:" + password + "@db.example.invalid/app with API_TOKEN=" +
		strings.Repeat("Zq8Xw7Vu", 3))
	if strings.Contains(out, held) || strings.Contains(out, password) || strings.Contains(out, "Zq8Xw7VuZq8Xw7Vu") {
		t.Errorf("RedactError leaked secret: %q", out)
	}
}

// RedactPersonal masks email addresses, phone numbers, all credentials, and standalone bearer tokens regardless of profile settings.
func TestPersonalTextLosesWhatIsPersonalWhateverTheSwitch(t *testing.T) {
	cfg := redacting(t, "redact_secrets: false", "redact_phone_numbers: false")
	bearer, key := sampleSecrets["an opaque bearer"], sampleSecrets["an API key"]
	out := RedactPersonal(cfg, "Mail ada@example.com or call (555) 123-4567 or "+samplePhone+". Use "+bearer.text+" or "+key.text+".")
	for _, kept := range []string{"ada@example.com", "123-4567", samplePhone, bearer.left(), key.left()} {
		if strings.Contains(out, kept) {
			t.Errorf("RedactPersonal leaked %q: %q", kept, out)
		}
	}
}
