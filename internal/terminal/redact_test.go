package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// A phone number with eleven digits after its plus, and the same number as a scrub that masks it writes it: its first and last four
// characters around four stars
const (
	samplePhone = "+12345678912"
	maskedPhone = "+123****8912"
)

// A made up credential, the part of it no scrub that masks it may leave, the whole of it when body is empty, and whether only the chat
// scrub masks it, as a bearer credential standing alone outside a header
type sampleSecret struct {
	text, body string
	chatOnly   bool
}

// Part of the credential no scrub that masks it may leave
func (s sampleSecret) left() string {
	if s.body != "" {
		return s.body
	}
	return s.text
}

// One credential of each class the chat scrub masks, by what it is
var sampleSecrets = map[string]sampleSecret{
	"an API key":          {text: "sk-" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0", body: "a1B2c3D4e5F6g7H8i9J0"},
	"a GitHub token":      {text: "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"},
	"a Telegram bot":      {text: "bot1234567890:" + strings.Repeat("AAH", 13) + "x"},
	"an opaque bearer":    {text: "Bearer " + "Zq8Xw7Vu6Ts5Rq4Po3Nm2Lk1Ji0Hg9Fe8Dc7", body: "Zq8Xw7Vu6Ts5Rq4Po3Nm", chatOnly: true},
	"a JWT":               {text: "eyJhbGciOiJIUzI1NiJ9." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0." + strings.Repeat("Sfl", 12)},
	"a database password": {text: "postgres://admin:" + strings.Repeat("Hunter2Pw", 3) + "@db.example.invalid:5432/app", body: "Hunter2PwHunter2Pw"},
	"an env assignment":   {text: "\nDB_PASSWORD=" + strings.Repeat("Tr0ub4dor", 3) + "\n", body: "Tr0ub4dorTr0ub4dor"},
	"an RSA private key": {text: "-----BEGIN RSA PRIVATE KEY-----\nMIIEow" + strings.Repeat("IBAAKCAQEA", 6) + "\n-----END RSA PRIVATE KEY-----",
		body: "IBAAKCAQEAIBAAKCAQEA"},
}

// Settings of the profile default with the tools settings registered, its file holding the lines given under tools, each a key and a
// value as YAML writes them. What the vault filled for the profile is forgotten when the test ends
func redacting(t *testing.T, tools ...string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_REDACT_SECRETS", "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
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

// A profile that shows phone numbers keeps them in what is sent to a chat, as a message and as a reply streamed to its end, while every
// other credential is masked whatever its secrets switch says, the values the vault filled for it too
func TestTheChatScrubKeepsOnlyThePhoneNumbersAProfileShows(t *testing.T) {
	for name, secret := range sampleSecrets {
		if !strings.Contains(secret.text, secret.left()) {
			t.Fatalf("the part of %s the test looks for is not part of it", name)
		}
	}
	for _, secrets := range []string{"true", "false"} {
		cfg := redacting(t, "redact_phone_numbers: false", "redact_secrets: "+secrets)
		held := "vault-filled-" + strings.Repeat("Pa55word", 3)
		redact.Fill("default", held)
		for name, secret := range sampleSecrets {
			said := "Call " + samplePhone + " now. " + secret.text + " done. The page asked for " + held + "."
			streamed, _ := ChatSettled(cfg, said, "", true)
			for surface, out := range map[string]string{"a message": RedactChat(cfg, said), "a streamed reply": streamed} {
				if !strings.Contains(out, samplePhone) {
					t.Errorf("with redact_secrets %s, %s holding %s lost the phone number: %q", secrets, surface, name, out)
				}
				if strings.Contains(out, secret.left()) {
					t.Errorf("with redact_secrets %s, %s holding %s kept it: %q", secrets, surface, name, out)
				}
				if strings.Contains(out, held) {
					t.Errorf("with redact_secrets %s, %s kept what the vault filled: %q", secrets, surface, out)
				}
			}
		}
		// A reply with nothing to mask settles whole when it ends, and the settled part ends where it does
		if got, end := ChatSettled(cfg, "All done here.", "", true); got != "All done here." || end != len("All done here.") {
			t.Errorf("a plain reply settled as %q ending at %d", got, end)
		}
		if RedactChat(cfg, "") != "" || RedactReply(cfg, "") != "" {
			t.Error("an empty text came back with something in it")
		}
	}
}

// Phone numbers stay masked in chats and in the stored reply unless the profile turns them off: by false or by any word or number the
// settings read as off, as every toggle of icebath reads them. A value no toggle can take is reported as invalid and leaves the default,
// so the numbers stay masked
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
			t.Fatalf("the tools settings hold no %s", toolsconfig.RedactPhones)
		}
		if invalid := cfg.Invalid(setting); invalid != want.invalid {
			t.Errorf("with %q the setting reads as invalid %v", line, invalid)
		}
		said := "Call " + samplePhone + " now."
		streamed, _ := ChatSettled(cfg, said, "", true)
		for surface, out := range map[string]string{"a message": RedactChat(cfg, said), "a streamed reply": streamed,
			"the stored reply": RedactReply(cfg, said)} {
			switch {
			case want.shown && !strings.Contains(out, samplePhone):
				t.Errorf("with %q %s lost the phone number: %q", line, surface, out)
			case !want.shown && (strings.Contains(out, samplePhone) || !strings.Contains(out, maskedPhone)):
				t.Errorf("with %q %s did not mask the phone number to %s: %q", line, surface, maskedPhone, out)
			}
		}
	}
}

// The reply a session keeps masks every credential while the profile hides its secrets, and its phone numbers as the profile says. A
// profile that turned its secrets switch off keeps the reply as the model wrote it, the values the vault filled for it alone taken out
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
				t.Errorf("the stored reply holding %s kept it or what the vault filled: %q", name, out)
			}
			if kept := strings.Contains(out, samplePhone); kept != (phones == "false") || !kept && !strings.Contains(out, maskedPhone) {
				t.Errorf("with redact_phone_numbers %s the stored reply holding %s reads %q", phones, name, out)
			}
		}
	}
	cfg := redacting(t, "redact_secrets: false")
	redact.Fill("default", held)
	key := sampleSecrets["an API key"].text
	out := RedactReply(cfg, "Call "+samplePhone+" now. "+key+" done. The page asked for "+held+".")
	if strings.Contains(out, held) {
		t.Errorf("a profile that shows its secrets kept what the vault filled in the stored reply: %q", out)
	}
	if !strings.Contains(out, key) || !strings.Contains(out, samplePhone) {
		t.Errorf("a profile that shows its secrets had the stored reply masked: %q", out)
	}
}

// Output and command lines of a profile that hides its secrets are masked; with its switch off they are kept as written unless forced,
// and a forced scrub masks the password of a //user:password@ path too. What the vault filled for the profile goes from both whatever
// the switch says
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
		t.Errorf("an environment dump of a profile that hides its secrets reads %q", out)
	}
	if out := RedactCommand(cfg, login, false); strings.Contains(out, pat) {
		t.Errorf("a command line of a profile that hides its secrets reads %q", out)
	}

	cfg = redacting(t, "redact_secrets: false")
	redact.Fill("default", held)
	if out := Redact(cfg, dump, "env", false); out != dump {
		t.Errorf("an environment dump of a profile that shows its secrets reads %q", out)
	}
	if out := RedactCommand(cfg, login, false); out != login {
		t.Errorf("a command line of a profile that shows its secrets reads %q", out)
	}
	if out := Redact(cfg, dump, "env", true); strings.Contains(out, password) {
		t.Errorf("a forced scrub of an environment dump reads %q", out)
	}
	if out := RedactCommand(cfg, login, true); strings.Contains(out, pat) {
		t.Errorf("a forced scrub of a command line reads %q", out)
	}
	for _, out := range []string{RedactCommand(cfg, mount, true), Redact(cfg, "ran "+mount, "", true)} {
		if strings.Contains(out, password) || !strings.Contains(out, "//ada:") || !strings.Contains(out, "@files/share") {
			t.Errorf("a forced scrub of a network path reads %q", out)
		}
	}
	if out := Redact(cfg, "The page said "+held, "curl -s https://example.invalid", false); strings.Contains(out, held) {
		t.Errorf("output of a profile that shows its secrets kept what the vault filled: %q", out)
	}
	if out := RedactCommand(cfg, "login --password "+held, false); strings.Contains(out, held) {
		t.Errorf("a command line of a profile that shows its secrets kept what the vault filled: %q", out)
	}
}

// A read of the profile's own config.yaml holds secrets, so its secret named keys are masked; a project's config.yaml is read as code and
// kept as written
func TestTheProfileSettingsFileReadsAsSecret(t *testing.T) {
	cfg := redacting(t)
	password := strings.Repeat("Tr0ub4dor", 3)
	text := "database:\n  password: " + password + "\n"
	own := "cat " + filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if out := Redact(cfg, text, own, false); strings.Contains(out, password) {
		t.Errorf("a read of the profile's config.yaml reads %q", out)
	}
	project := "cat " + filepath.Join(t.TempDir(), "project", "config.yaml")
	if out := Redact(cfg, text, project, false); out != text {
		t.Errorf("a read of a project's config.yaml reads %q", out)
	}
}

// A failure is masked whatever any profile says: the values the vault filled for any profile, credentials in addresses and the values of
// secret assignments
func TestAFailureIsMaskedForEveryProfile(t *testing.T) {
	held := "vault-filled-" + strings.Repeat("Pa55word", 3)
	redact.Fill("elsewhere", held)
	t.Cleanup(func() { redact.Forget("elsewhere") })
	password := strings.Repeat("Tr0ub4dor", 3)
	out := RedactError("login as " + held + " failed at postgres://admin:" + password + "@db.example.invalid/app with API_TOKEN=" +
		strings.Repeat("Zq8Xw7Vu", 3))
	if strings.Contains(out, held) || strings.Contains(out, password) || strings.Contains(out, "Zq8Xw7VuZq8Xw7Vu") {
		t.Errorf("a failure reads %q", out)
	}
}

// Personal text loses email addresses, phone numbers written either way, every credential and a bearer one standing alone, whatever the
// profile's secrets switch says
func TestPersonalTextLosesWhatIsPersonalWhateverTheSwitch(t *testing.T) {
	cfg := redacting(t, "redact_secrets: false", "redact_phone_numbers: false")
	bearer, key := sampleSecrets["an opaque bearer"], sampleSecrets["an API key"]
	out := RedactPersonal(cfg, "Mail ada@example.com or call (555) 123-4567 or "+samplePhone+". Use "+bearer.text+" or "+key.text+".")
	for _, kept := range []string{"ada@example.com", "123-4567", samplePhone, bearer.left(), key.left()} {
		if strings.Contains(out, kept) {
			t.Errorf("personal text kept %q: %q", kept, out)
		}
	}
}
