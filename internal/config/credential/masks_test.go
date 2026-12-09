package credential

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// A provider key of the shape a vendor hands out
var live = "sk-proj-" + strings.Repeat("a1B2c3D4", 6)

// Credentials of four kinds by the variables that hold them
var samples = map[string]string{
	"OPENAI_API_KEY":     live,
	"TELEGRAM_BOT_TOKEN": "123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw",
	"SLACK_BOT_TOKEN":    "xo" + "xb-1234567890-1234567890-abcdefghijABCDEFGHIJ",
	"GITHUB_TOKEN":       "ghp_" + strings.Repeat("abcdefghij", 3) + "abcdef",
}

// Characters written by their bytes, which a reader of the source can't see or can't tell from dots: the ellipsis, the line and paragraph
// separators and the zero width space
const (
	ellipsis  = "\xe2\x80\xa6"
	lineSep   = "\xe2\x80\xa8"
	paraSep   = "\xe2\x80\xa9"
	zeroWidth = "\xe2\x80\x8b"
)

// Every masked copy of the sample credentials the maskers and the redactor show, as a log keeps a line and as a file read shows it, in a
// .env line, a YAML line and an authorization header, beside the shapes a display or the redactor gives by hand
func shownMasks(t *testing.T) []string {
	t.Helper()
	shown := []string{"***", "sk-...", "****redacted****", "[REDACTED]", "xoxb-***", "Bearer sk-pro...WXYZ", "********", "sk-****WXYZ",
		"Bearer ***", "123456789:***", "*** ***", "*** sk-pro...WXYZ", Hidden, "[REDACTED PRIVATE KEY]", "«redacted-secret»",
		"«redacted-vault-secret»", "«redacted:secret-source»", "[redacted: nesting limit]", "[redaction-unverified]", `"***"`, " sk-p...7890 ",
		"'sk-p...7890'", "sk-pro" + ellipsis + "WXYZ", "== REDACTED ==", "##redacted#", "-- redacted --", "__REDACTED__", "Token ***", "basic ***",
		"DIGEST sk-p...7890", "<REDACTED>", "(redacted)", "redacted", "xoxb-" + Hidden, "١٢٣:***"}
	for name, secret := range samples {
		shown = append(shown, redact.Short(secret), redact.Ends(secret), redact.File(secret, true), redact.Logged(secret),
			"Bearer "+redact.Ends(secret))
		for _, doc := range []struct{ text, cut string }{
			{name + "=" + secret, "="}, {"token: " + secret, ": "}, {"Authorization: Bearer " + secret, ": "},
		} {
			for _, out := range []string{redact.Logged(doc.text), redact.File(doc.text, true)} {
				if strings.Contains(out, secret) {
					t.Fatalf("The redactor left %s in %q", name, out)
				}
				_, value, found := strings.Cut(out, doc.cut)
				if !found {
					t.Fatalf("The redactor gave %q for %q, with no %q in it", out, doc.text, doc.cut)
				}
				shown = append(shown, value)
			}
		}
	}
	return shown
}

// Every mask the redactor and the displays show is a mask of a key, whatever spaces, quotes, scheme or vendor prefix stand around it, and a
// credential that is no password refuses each one as a write-back
func TestEveryMaskShapeIsAMask(t *testing.T) {
	for _, mask := range shownMasks(t) {
		if !Masked(mask, true) {
			t.Errorf("%q is not taken for a mask", mask)
		}
		if !Suspect("providers.x.accounts.a.api_key", mask) || !WriteBack("providers.x.accounts.a.api_key", mask, nil) {
			t.Errorf("%q is not refused as a write-back of a provider key", mask)
		}
	}
}

// The listing mask is a marker, a mask even where shapes do not count, alone, in quotes and after a vendor prefix; a shorter run of its
// dots is no mask
func TestTheListingMaskIsAMarker(t *testing.T) {
	for _, value := range []string{Hidden, `"` + Hidden + `"`, " " + Hidden + " ", "sk-" + Hidden, "Bearer " + Hidden} {
		if !Masked(value, false) || !Masked(value, true) {
			t.Errorf("%q is not taken for the listing mask", value)
		}
	}
	if Masked("•••", true) {
		t.Errorf("Three dots of the listing mask were taken for a mask")
	}
	if !WriteBack("dashboard.basic_auth.password", Hidden, []any{"correct-horse-battery9"}) {
		t.Errorf("The listing mask was not refused as a password")
	}
	if !slices.Contains(Masks("correct-horse-battery9"), Hidden) {
		t.Errorf("The masks of a kept key leave out the listing mask: %q", Masks("correct-horse-battery9"))
	}
}

// Values that only look like a mask are keys or passwords: the word redacted inside a password, three dots with more than four characters
// after them, a word joined to a scheme, a real token with a bot id, a reference to a variable, and values that hold no text
func TestAKeyThatOnlyLooksLikeAMaskIsKept(t *testing.T) {
	type word string
	text := "***"
	for _, value := range []any{"Hello...World1", "a.b.c...defgh", "correct horse battery", "Bearer-token-2024!",
		samples["TELEGRAM_BOT_TOKEN"], "${OPENAI_API_KEY}", "${env:OPENAI_API_KEY}", ` "${OPENAI_API_KEY}" `, live,
		"MyRedactedPassword123!", "Unredacted2024", "redacted-pass-99", "*redacted*", "**redacted", "**redacted*x", "Bearer", "", "   ",
		`"   "`, "sk-...ab", 42, 4.5, true, nil, []any{"***"}, map[string]any{"api_key": "***"}} {
		if Masked(value, true) {
			t.Errorf("%#v was taken for a mask", value)
		}
	}
	if !Masked(word("***"), true) || !Masked(&text, true) {
		t.Errorf("Text of a named kind or behind a pointer was not looked at")
	}
}

// Without shapes only the markers count, so a password a person chose may read like a mask; a marker after a vendor prefix still counts
func TestWithoutShapesOnlyMarkersCount(t *testing.T) {
	for _, value := range []string{"Hello...2026", "p...word", "wait" + ellipsis + "1234", "****", "sk-****WXYZ", "123456789:***", "*** ***"} {
		if Masked(value, false) {
			t.Errorf("%q was taken for a marker", value)
		}
		if !Masked(value, true) {
			t.Errorf("%q was not taken for a mask by its shape", value)
		}
	}
	for _, value := range []string{"[REDACTED]", "«redacted-secret»", "«redacted:sk-...»", "****redacted****", "xoxb-[REDACTED]",
		"[REDACTED PRIVATE KEY]", "redacted", "Bearer [redacted]"} {
		if !Masked(value, false) {
			t.Errorf("%q was not taken for a marker", value)
		}
	}
}

// A password refuses a marker and a masked copy of the password kept, and keeps every other value of a mask's shape, the one kept
// included; any other credential refuses every shape
func TestAPasswordRefusesOnlyAMaskOfItself(t *testing.T) {
	stored := "correct-horse-" + "battery9"
	for _, key := range []string{"SUDO_PASSWORD", "dashboard.basic_auth.password", "db-passphrase", "x.passwd", "x.password.0"} {
		if !Password(key) {
			t.Errorf("%s is not taken for a password", key)
		}
		for _, mask := range []string{redact.Short(stored), redact.Ends(stored), "***", Hidden, "[REDACTED]", "«redacted-secret»"} {
			if !Suspect(key, mask) || !WriteBack(key, mask, []any{nil, 7, stored}) {
				t.Errorf("%s keeps %q although %q is kept", key, mask, stored)
			}
		}
		for _, password := range []string{"Hello...2026", "p...word", "wait" + ellipsis + "1234", "****"} {
			if WriteBack(key, password, []any{stored}) {
				t.Errorf("%s refuses %q", key, password)
			}
			if WriteBack(key, password, []any{password}) {
				t.Errorf("%s refuses %q when it is the password kept", key, password)
			}
			if !WriteBack("OPENAI_API_KEY", password, nil) {
				t.Errorf("A provider key keeps %q", password)
			}
		}
	}
	for _, key := range []string{"mypassword", "x.passwords", "password_hint", "OPENAI_API_KEY"} {
		if Password(key) {
			t.Errorf("%s is taken for a password", key)
		}
	}
}

// A password may hold spaces and so may its masks: a masked copy of a spaced password is refused, a new spaced password with three dots
// in it is kept
func TestASpacedPasswordRefusesItsOwnMask(t *testing.T) {
	stored := "my secret password 2026"
	for _, mask := range []string{redact.Short(stored), redact.Ends(stored)} {
		if !strings.Contains(mask, " ") {
			t.Fatalf("The mask %q of a spaced password holds no space", mask)
		}
		if Masked(mask, true) {
			t.Errorf("%q is taken for a mask by its shape", mask)
		}
		if !Suspect("SUDO_PASSWORD", mask) || !WriteBack("SUDO_PASSWORD", mask, []any{stored}) {
			t.Errorf("The password keeps its own mask %q", mask)
		}
		if Suspect("OPENAI_API_KEY", mask) {
			t.Errorf("A provider key suspects %q", mask)
		}
	}
	if !Suspect("SUDO_PASSWORD", "my new pass...word 2026") || WriteBack("SUDO_PASSWORD", "my new pass...word 2026", []any{stored}) {
		t.Errorf("A new spaced password with three dots is refused")
	}
}

// The masks of a kept key are those its displays show, each once; a key kept as a reference or not kept has none
func TestMasksOfAKeptKey(t *testing.T) {
	if got, want := Masks(live), []string{"***", Hidden, redact.Short(live), redact.Ends(live)}; !slices.Equal(got, want) {
		t.Errorf("Masks gave %q, not %q", got, want)
	}
	if got, want := Masks("abc"), []string{"***", Hidden}; !slices.Equal(got, want) {
		t.Errorf("Masks of a short key gave %q, not %q", got, want)
	}
	for _, stored := range []string{"", "${OPENAI_API_KEY}", " ${env:OPENAI_API_KEY} "} {
		if masks := Masks(stored); masks != nil {
			t.Errorf("Masks of %q gave %q", stored, masks)
		}
	}
}

// The fence around the word redacted is one character, two or more before the word and one or more after it to the end
func TestFencedWord(t *testing.T) {
	for text, want := range map[string]bool{"****redacted****": true, "##redacted#": true, "== REDACTED ==": true, "--\tredacted\t-": true,
		"__ReDaCtEd__": true, "*redacted*": false, "**redacted": false, "**redacted*#": false, "**redacted* *": false, "**redactedx**": false,
		"++redacted++": false, "": false, "**": false, "-\t-redacted--": false} {
		if got := fenced(text); got != want {
			t.Errorf("fenced(%q) gave %t, not %t", text, got, want)
		}
	}
}
