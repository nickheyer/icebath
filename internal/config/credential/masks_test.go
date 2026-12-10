package credential

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Synthetic provider API key for tests.
var live = "sk-proj-" + strings.Repeat("a1B2c3D4", 6)

// Sample credentials keyed by environment variable name.
var samples = map[string]string{
	"OPENAI_API_KEY":     live,
	"TELEGRAM_BOT_TOKEN": "123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw",
	"SLACK_BOT_TOKEN":    "xo" + "xb-1234567890-1234567890-abcdefghijABCDEFGHIJ",
	"GITHUB_TOKEN":       "ghp_" + strings.Repeat("abcdefghij", 3) + "abcdef",
}

// Unicode characters written as byte escapes so invisible characters stay explicit in source.
const (
	ellipsis  = "\xe2\x80\xa6"
	lineSep   = "\xe2\x80\xa8"
	paraSep   = "\xe2\x80\xa9"
	zeroWidth = "\xe2\x80\x8b"
)

// shownMasks collects representative masks produced by the redactor and display helpers across .env, YAML, and headers.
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
					t.Fatalf("redactor left %s in %q", name, out)
				}
				_, value, found := strings.Cut(out, doc.cut)
				if !found {
					t.Fatalf("redactor returned %q for %q without %q", out, doc.text, doc.cut)
				}
				shown = append(shown, value)
			}
		}
	}
	return shown
}

// Every generated and hand-crafted mask is recognized as a mask and rejected on non-password keys.
func TestEveryMaskShapeIsAMask(t *testing.T) {
	for _, mask := range shownMasks(t) {
		if !Masked(mask, true) {
			t.Errorf("%q was not recognized as a mask", mask)
		}
		if !Suspect("providers.x.accounts.a.api_key", mask) || !WriteBack("providers.x.accounts.a.api_key", mask, nil) {
			t.Errorf("%q was not rejected as a write-back for a provider key", mask)
		}
	}
}

// Hidden is treated as a marker even when shapes are disabled; shorter bullet runs are not masks.
func TestTheListingMaskIsAMarker(t *testing.T) {
	for _, value := range []string{Hidden, `"` + Hidden + `"`, " " + Hidden + " ", "sk-" + Hidden, "Bearer " + Hidden} {
		if !Masked(value, false) || !Masked(value, true) {
			t.Errorf("%q was not recognized as the listing mask", value)
		}
	}
	if Masked("•••", true) {
		t.Errorf("three bullets were misclassified as a mask")
	}
	if !WriteBack("dashboard.basic_auth.password", Hidden, []any{"correct-horse-battery9"}) {
		t.Errorf("listing mask was not rejected for a password")
	}
	if !slices.Contains(Masks("correct-horse-battery9"), Hidden) {
		t.Errorf("Masks omitted Hidden: %q", Masks("correct-horse-battery9"))
	}
}

// Real keys, passwords containing "redacted", references, and non-string values are not treated as masks.
func TestAKeyThatOnlyLooksLikeAMaskIsKept(t *testing.T) {
	type word string
	text := "***"
	for _, value := range []any{"Hello...World1", "a.b.c...defgh", "correct horse battery", "Bearer-token-2024!",
		samples["TELEGRAM_BOT_TOKEN"], "${OPENAI_API_KEY}", "${env:OPENAI_API_KEY}", ` "${OPENAI_API_KEY}" `, live,
		"MyRedactedPassword123!", "Unredacted2024", "redacted-pass-99", "*redacted*", "**redacted", "**redacted*x", "Bearer", "", "   ",
		`"   "`, "sk-...ab", 42, 4.5, true, nil, []any{"***"}, map[string]any{"api_key": "***"}} {
		if Masked(value, true) {
			t.Errorf("%#v was misclassified as a mask", value)
		}
	}
	if !Masked(word("***"), true) || !Masked(&text, true) {
		t.Errorf("named string type or string pointer was not unwrapped")
	}
}

// With shapes disabled, only redaction markers match, including prefixed markers.
func TestWithoutShapesOnlyMarkersCount(t *testing.T) {
	for _, value := range []string{"Hello...2026", "p...word", "wait" + ellipsis + "1234", "****", "sk-****WXYZ", "123456789:***", "*** ***"} {
		if Masked(value, false) {
			t.Errorf("%q was misclassified as a marker", value)
		}
		if !Masked(value, true) {
			t.Errorf("%q was not recognized as a mask shape", value)
		}
	}
	for _, value := range []string{"[REDACTED]", "«redacted-secret»", "«redacted:sk-...»", "****redacted****", "xoxb-[REDACTED]",
		"[REDACTED PRIVATE KEY]", "redacted", "Bearer [redacted]"} {
		if !Masked(value, false) {
			t.Errorf("%q was not recognized as a marker", value)
		}
	}
}

// Passwords reject markers and masks of their stored value while allowing other mask-shaped passwords.
func TestAPasswordRefusesOnlyAMaskOfItself(t *testing.T) {
	stored := "correct-horse-" + "battery9"
	for _, key := range []string{"SUDO_PASSWORD", "dashboard.basic_auth.password", "db-passphrase", "x.passwd", "x.password.0"} {
		if !Password(key) {
			t.Errorf("%s was not classified as a password", key)
		}
		for _, mask := range []string{redact.Short(stored), redact.Ends(stored), "***", Hidden, "[REDACTED]", "«redacted-secret»"} {
			if !Suspect(key, mask) || !WriteBack(key, mask, []any{nil, 7, stored}) {
				t.Errorf("%s accepted %q while %q is stored", key, mask, stored)
			}
		}
		for _, password := range []string{"Hello...2026", "p...word", "wait" + ellipsis + "1234", "****"} {
			if WriteBack(key, password, []any{stored}) {
				t.Errorf("%s rejected %q", key, password)
			}
			if WriteBack(key, password, []any{password}) {
				t.Errorf("%s rejected re-saving stored password %q", key, password)
			}
			if !WriteBack("OPENAI_API_KEY", password, nil) {
				t.Errorf("provider key accepted %q", password)
			}
		}
	}
	for _, key := range []string{"mypassword", "x.passwords", "password_hint", "OPENAI_API_KEY"} {
		if Password(key) {
			t.Errorf("%s was misclassified as a password", key)
		}
	}
}

// Spaced passwords reject masks of their stored value while allowing new spaced passwords containing "...".
func TestASpacedPasswordRefusesItsOwnMask(t *testing.T) {
	stored := "my secret password 2026"
	for _, mask := range []string{redact.Short(stored), redact.Ends(stored)} {
		if !strings.Contains(mask, " ") {
			t.Fatalf("mask %q of spaced password did not contain a space", mask)
		}
		if Masked(mask, true) {
			t.Errorf("%q matched as a single-shape mask", mask)
		}
		if !Suspect("SUDO_PASSWORD", mask) || !WriteBack("SUDO_PASSWORD", mask, []any{stored}) {
			t.Errorf("password accepted its own mask %q", mask)
		}
		if Suspect("OPENAI_API_KEY", mask) {
			t.Errorf("provider key flagged %q as suspect", mask)
		}
	}
	if !Suspect("SUDO_PASSWORD", "my new pass...word 2026") || WriteBack("SUDO_PASSWORD", "my new pass...word 2026", []any{stored}) {
		t.Errorf("new spaced password with '...' was rejected")
	}
}

// Masks returns unique display masks for stored secrets and nil for empty strings or variable references.
func TestMasksOfAKeptKey(t *testing.T) {
	if got, want := Masks(live), []string{"***", Hidden, redact.Short(live), redact.Ends(live)}; !slices.Equal(got, want) {
		t.Errorf("Masks = %q, want %q", got, want)
	}
	if got, want := Masks("abc"), []string{"***", Hidden}; !slices.Equal(got, want) {
		t.Errorf("Masks(short) = %q, want %q", got, want)
	}
	for _, stored := range []string{"", "${OPENAI_API_KEY}", " ${env:OPENAI_API_KEY} "} {
		if masks := Masks(stored); masks != nil {
			t.Errorf("Masks(%q) = %q, want nil", stored, masks)
		}
	}
}

// fenced requires at least two identical fence characters before "redacted" and at least one after.
func TestFencedWord(t *testing.T) {
	for text, want := range map[string]bool{"****redacted****": true, "##redacted#": true, "== REDACTED ==": true, "--\tredacted\t-": true,
		"__ReDaCtEd__": true, "*redacted*": false, "**redacted": false, "**redacted*#": false, "**redacted* *": false, "**redactedx**": false,
		"++redacted++": false, "": false, "**": false, "-\t-redacted--": false} {
		if got := fenced(text); got != want {
			t.Errorf("fenced(%q) = %t, want %t", text, got, want)
		}
	}
}
