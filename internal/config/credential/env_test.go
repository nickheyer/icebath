package credential

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Every value loses control characters below space, DEL, and Unicode line breaks; non-credentials retain other C1 controls and invalid UTF-8 bytes.
func TestEveryValueLosesItsControls(t *testing.T) {
	nel, pad, apc := "\xc2\x85", "\xc2\x80", "\xc2\x9f"
	for _, c := range []struct{ name, value, want string }{
		{"ICEBATH_TIMEZONE", "a\x00b\x01c\rd\ne\x1bf\x7fg" + nel + "h" + lineSep + "i" + paraSep + "j" + pad + "k" + apc + "l\x1cm",
			"abcdefghij" + pad + "k" + apc + "lm"},
		{"OPENAI_API_KEY", "sk-\x00ab\x1bc\x7fd" + lineSep + "e\r\n", "sk-abcde"},
		{"TERMINAL_CWD", "a\xffb", "a\xffb"},
	} {
		if got, warning := EnvValue(c.name, c.value, false); got != c.want || warning != "" {
			t.Errorf("EnvValue(%s, %q) gave %q and %q, not %q", c.name, c.value, got, warning, c.want)
		}
	}
}

// Tabs are kept in non-credential values and stripped from credentials (by name or secret flag).
func TestATabStaysOnlyOutsideACredential(t *testing.T) {
	for _, c := range []struct {
		name, value string
		secret      bool
		want        string
	}{
		{"TERMINAL_CWD", "a\tb", false, "a\tb"},
		{"OPENAI_API_KEY", "sk-\tabc", false, "sk-abc"},
		{"MY_DB_PASS", "pa\tss", true, "pass"},
		{"MY_DB_PASS", "pa\tss", false, "pa\tss"},
	} {
		if got, warning := EnvValue(c.name, c.value, c.secret); got != c.want || warning != "" {
			t.Errorf("EnvValue(%s, %q, %t) gave %q and %q, not %q", c.name, c.value, c.secret, got, warning, c.want)
		}
	}
}

// Non-credential values keep non-ASCII characters without warnings.
func TestANonCredentialKeepsItsUnicode(t *testing.T) {
	for name, value := range map[string]string{"TERMINAL_CWD": "/home/jürgen/Projekte/naïve",
		"TERMINAL_SSH_KEY": "/home/jörg/.ssh/id_ed25519", "ICEBATH_DISPLAY_NAME": "Zoë 世界", "SUDO_PASSWORD": "wait" + ellipsis + "1234"} {
		if got, warning := EnvValue(name, value, false); got != value || warning != "" {
			t.Errorf("EnvValue(%s, %q) gave %q and %q", name, value, got, warning)
		}
	}
}

// Credentials strip non-ASCII characters and invalid UTF-8 bytes, warning with the variable name and each stripped character.
func TestACredentialLosesWhatARequestCantCarry(t *testing.T) {
	for _, c := range []struct {
		name, value string
		secret      bool
		want, named string
	}{
		{"OPENROUTER_API_KEY", "sk-proj-abcʋdef", false, "sk-proj-abcdef", `character 12: "ʋ", U+028B`},
		{"GOOGLE_API_KEY", "AIzaSy" + zeroWidth + "abcdef", false, "AIzaSyabcdef", "character 7: " + strconv.Quote(zeroWidth) + ", U+200B"},
		{"SUDO_PASSWORD", "wait" + ellipsis + "1234", true, "wait1234", "character 5: " + strconv.Quote(ellipsis) + ", U+2026"},
		{"OPENAI_API_KEY", "sk-a\xffb", false, "sk-ab", `character 5: "\xff", invalid UTF-8 byte`},
	} {
		got, warning := EnvValue(c.name, c.value, c.secret)
		if got != c.want {
			t.Errorf("EnvValue(%s, %q) = %q, want %q", c.name, c.value, got, c.want)
		}
		if !strings.Contains(warning, c.name+" contained characters that an API key cannot use") || !strings.Contains(warning, c.named) {
			t.Errorf("EnvValue(%s, %q) warned %q, missing %q", c.name, c.value, warning, c.named)
		}
	}
}

// The warning lists the first five stripped characters by 1-based position and summarizes any remainder.
func TestTheWarningNamesTheFirstFiveCharacters(t *testing.T) {
	got, warning := EnvValue("OPENAI_API_KEY", "sk-ʋéüößabñç", false)
	if got != "sk-ab" {
		t.Errorf("EnvValue = %q, want sk-ab", got)
	}
	want := "⚠ OPENAI_API_KEY contained characters that an API key cannot use, so they were removed. This happens when a key is copied " +
		"from a PDF or\n  web page that substitutes lookalike characters.\n" +
		"  character 4: \"ʋ\", U+028B\n" +
		"  character 5: \"é\", U+00E9\n" +
		"  character 6: \"ü\", U+00FC\n" +
		"  character 7: \"ö\", U+00F6\n" +
		"  character 8: \"ß\", U+00DF\n" +
		"  and 2 more\n" +
		"  If the key is rejected, copy it again from the provider's website."
	if warning != want {
		t.Errorf("EnvValue warned\n%s\nnot\n%s", warning, want)
	}
	if _, warning := EnvValue("OPENAI_API_KEY", "sk-ʋéüöß", false); !strings.Contains(warning, "character 8") ||
		strings.Contains(warning, "more") {
		t.Errorf("Five characters taken out warned %q", warning)
	}
}

// Masked credentials retain non-ASCII characters so EnvRefusal recognizes and rejects them.
func TestAMaskKeepsItsCharactersForTheRefusal(t *testing.T) {
	for _, c := range []struct {
		name, value string
		secret      bool
	}{
		{"OPENAI_API_KEY", "«redacted:sk-...»", false},
		{"OPENAI_API_KEY", Hidden, false},
		{"OPENAI_API_KEY", "sk-pro" + ellipsis + "WXYZ", false},
		{"GITHUB_TOKEN", "Bearer «redacted-secret»", false},
		{"SUDO_PASSWORD", Hidden, true},
		{"SUDO_PASSWORD", "«redacted-secret»", true},
	} {
		got, warning := EnvValue(c.name, c.value, c.secret)
		if got != c.value || warning != "" {
			t.Errorf("EnvValue(%s, %q) gave %q and %q", c.name, c.value, got, warning)
		}
		if EnvRefusal(c.name, got, c.secret) == nil {
			t.Errorf("EnvRefusal(%s, %q) kept the mask", c.name, got)
		}
	}
}

// HeaderEnv classifies variables by suffix only.
func TestHeaderVariables(t *testing.T) {
	for name, want := range map[string]bool{"OPENAI_API_KEY": true, "github_token": true, "CLIENT_SECRET": true, "TERMINAL_SSH_KEY": false,
		"FAL_KEY": false, "SUDO_PASSWORD": false, "TOKEN_COUNT": false} {
		if got := HeaderEnv(name); got != want {
			t.Errorf("HeaderEnv(%q) gave %t, not %t", name, got, want)
		}
	}
}

// Credential variables reject all masked shapes, while real keys, empty values, and non-credentials are accepted.
func TestACredentialVariableRefusesEveryMask(t *testing.T) {
	for _, name := range []string{"OPENAI_API_KEY", "FAL_KEY"} {
		for _, mask := range append(shownMasks(t), "***\x1b", "sk-p...7890\r\n", "[REDACTED PRIVATE KEY]") {
			if EnvRefusal(name, mask, false) == nil {
				t.Errorf("%s took %q", name, mask)
			}
		}
		for _, password := range []string{"Hello...2026", "p...word", "wait" + ellipsis + "1234", "****"} {
			if EnvRefusal(name, password, false) == nil {
				t.Errorf("%s took the mask shape %q", name, password)
			}
		}
	}
	err := EnvRefusal("OPENAI_API_KEY", "sk-p...7890", false, "sk-p...7890")
	if want := "icebath did not save OPENAI_API_KEY because the value is a masked copy, not the actual key. Enter the real key, " +
		"or leave OPENAI_API_KEY unchanged."; err == nil || err.Error() != want {
		t.Errorf("EnvRefusal = %v, want %q", err, want)
	}
	for _, c := range []struct {
		name, value string
		secret      bool
	}{
		{"OPENAI_API_KEY", "sk-new-" + strings.Repeat("Z9", 20), false},
		{"TELEGRAM_ALLOWED_USERS", "***", false},
		{"FAL_KEY", "", false},
		{"MY_DB_PASS", "***", false},
		{"OPENAI_API_KEY", "${OPENAI_KEY_FROM_VAULT}", false},
	} {
		if err := EnvRefusal(c.name, c.value, c.secret); err != nil {
			t.Errorf("EnvRefusal(%s, %q) refused: %v", c.name, c.value, err)
		}
	}
	if EnvRefusal("MY_DB_PASS", "***", true) == nil {
		t.Errorf("secret variable accepted ***")
	}
}

// Password variables allow mask-shaped literals unless they match a redaction marker or a mask of the stored password.
func TestAPasswordVariableRefusesOnlyAMaskOfItself(t *testing.T) {
	for _, password := range []string{"Hello...2026", "p...word", "wait" + ellipsis + "1234", "****"} {
		if err := EnvRefusal("SUDO_PASSWORD", password, false); err != nil {
			t.Errorf("password %q was rejected: %v", password, err)
		}
	}
	stored := "correct-horse-" + "battery9"
	for _, mask := range []string{redact.Short(stored), redact.Ends(stored), "[REDACTED]", "«redacted-secret»", "***",
		"[REDACTED PRIVATE KEY]"} {
		if EnvRefusal("SUDO_PASSWORD", mask, false, "", stored) == nil {
			t.Errorf("password accepted %q while %q is stored", mask, stored)
		}
	}
	if err := EnvRefusal("SUDO_PASSWORD", "p...word", false, "p...word"); err != nil {
		t.Errorf("re-saving stored password was rejected: %v", err)
	}
	spaced := "my secret password 2026"
	for _, mask := range []string{redact.Short(spaced), redact.Ends(spaced)} {
		if EnvRefusal("SUDO_PASSWORD", mask, false, spaced) == nil {
			t.Errorf("spaced password accepted its own mask %q", mask)
		}
	}
	if err := EnvRefusal("SUDO_PASSWORD", "my new pass...word 2026", false, spaced); err != nil {
		t.Errorf("new spaced password was rejected: %v", err)
	}
}

// Variable produces unique, valid .env variable names with a VariablePrefix, uppercased key, and 8-hex-digit SHA-256 suffix.
func TestVariableNames(t *testing.T) {
	for key, want := range map[string]string{"abc": "ICEBATH_SECRET_ABC_BA7816BF", "": "ICEBATH_SECRET_E3B0C442"} {
		if got := Variable(key); got != want {
			t.Errorf("Variable(%q) gave %q, not %q", key, got, want)
		}
	}
	key := "net.servers.three.passphrase"
	sum := sha256.Sum256([]byte(key))
	if got, want := Variable(key), VariablePrefix+"NET_SERVERS_THREE_PASSPHRASE_"+strings.ToUpper(hex.EncodeToString(sum[:4])); got != want {
		t.Errorf("Variable(%q) gave %q, not %q", key, got, want)
	}
	shape := regexp.MustCompile(`^ICEBATH_SECRET_(?:[A-Z0-9]+_)*[0-9A-F]{8}$`)
	seen := map[string]string{}
	for _, key := range []string{"a.b_c", "a_b.c", "my_task", "My_Task", "my__task", "_my_task", "my-task", `providers.my-host\.com.api_key`,
		`providers.my\.host\.com.api_key`, "x_y", "x/y", "a.com:8443", "a.com/8443", "日本", "été"} {
		name := Variable(key)
		if !shape.MatchString(name) {
			t.Errorf("Variable(%q) gave %q, which no .env takes", key, name)
		}
		if other, ok := seen[name]; ok {
			t.Errorf("%q and %q share %s", other, key, name)
		}
		seen[name] = key
		if Variable(key) != name {
			t.Errorf("Variable(%q) changed between two calls", key)
		}
	}
}
