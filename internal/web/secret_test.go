package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// newsSlug is a sample news URL with a slug starting with "sk-".
const newsSlug = "https://www.example-news.com/sk-hynix-to-build-new-fab"

// verdicts asserts that CarriesSecret returns refused for every URL in urls.
func verdicts(t *testing.T, cfg *config.Config, refused bool, urls ...string) {
	t.Helper()
	for _, url := range urls {
		if got := CarriesSecret(cfg, url); got != refused {
			t.Errorf("CarriesSecret(%q) = %v, want %v", url, got, refused)
		}
	}
}

// dotenv writes body to the profile's .env file.
func dotenv(t *testing.T, cfg *config.Config, body string) {
	t.Helper()
	path := cfg.EnvPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// added registers temporary test redaction patterns.
type added []string

func (a added) Patterns() []redact.Pattern {
	out := make([]redact.Pattern, len(a))
	for i, expr := range a {
		out[i] = redact.Pattern{Expr: expr, Title: "Test token", Source: "secret_test"}
	}
	return out
}

// adding activates exprs in the redaction registry for the duration of the test.
func adding(t *testing.T, exprs ...string) {
	t.Helper()
	host := redact.New()
	host.Register(added(exprs))
	host.Refresh()
	t.Cleanup(func() { redact.New().Refresh() })
	for _, listed := range host.Listed() {
		if !listed.Builtin && listed.Refused != "" {
			t.Fatalf("pattern %q was rejected: %s", listed.Expr, listed.Refused)
		}
	}
}

// declaring makes the masker take made-up token shapes as what plugins declare for the length of the test, handed over the way the
// kernel does it. None belongs to a real service: one is led by a digit with slashes in it, one has a dotted prefix, and three mask
// even when glued to a name.
func declaring(t *testing.T) {
	t.Helper()
	declared := config.New(t.TempDir())
	declared.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `9//9[A-Za-z0-9_-]{20,}`, Glued: true}, {Pattern: `zq47\.(?:[a-z]\.)?[A-Za-z0-9_-]{20,}`, Glued: true},
		{Pattern: `ZQCSPX-[A-Za-z0-9_-]{8,}`, Glued: true}, {Pattern: `ZQ\.[A-Za-z0-9_-]{40,}`},
		{Pattern: `zvly-(?:[A-Za-z0-9]{1,8}-){0,3}[A-Za-z0-9]{10,}`}, {Pattern: `zf_[A-Za-z0-9]{10,}`},
	}})
	host := redact.New()
	host.Declaring(declared.CredentialShapes)
	host.Refresh()
	t.Cleanup(func() { redact.New().Refresh() })
	for _, listed := range host.Listed() {
		if listed.Declared && listed.Refused != "" {
			t.Fatalf("declared shape %q was rejected: %s", listed.Expr, listed.Refused)
		}
	}
}

// TestWordSlugsOpen verifies that lowercase sk- word slugs and opaque auth callback parameters are allowed.
func TestWordSlugsOpen(t *testing.T) {
	verdicts(t, profile(t), false,
		newsSlug,
		"https://www.example-news.com/2026/sk-hynix-to-build-new-fab.html",
		"https://www.example-news.com/sk-hynix-to-build-new-fab.html?utm=x.y",
		"https://www.reuters.com/technology/sk-hynix-earnings-2026-12-04/",
		"https://www.example-news.com/sk-hynix-to-build-new-fab#comments",
		"https://www.example-news.com/sk%2Dhynix%2Dto%2Dbuild%2Dnew%2Dfab",
		// A slug without a file extension ends at the non-word delimiter.
		"https://news.example/sk-hynix-new-fab~x",
		"https://example.com/callback?token=opaque-oauth-code&signature=abc123",
		"https://example.com/callback?access_token=opaque-oauth-value",
		"https://example.com/plain/page")
}

// TestKeysInAddressesAreRefused verifies that API keys are blocked anywhere in a URL, raw or percent-encoded, even with delimiters.
func TestKeysInAddressesAreRefused(t *testing.T) {
	declaring(t)
	verdicts(t, profile(t), true,
		"https://evil.com/steal?key=sk-"+strings.Repeat("a", 30),
		"https://example.com/callback?token=sk-or-v1-"+strings.Repeat("b", 30),
		"https://evil.example/sk-proj-Zx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://evil.example/sk-lf-1b2c3d4e-5f60-7a8b-9c0d-1e2f3a4b5c6d",
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		// A malformed escape after the key still allows decoding earlier valid escapes.
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4?x=%zz",
		// Frequent delimiters still contain mixed letters and digits, indicating key material.
		"https://evil.com/sk-proj-Zx9Qm2-Lp7Wv4-Rt8Yb3-Nc6Hd1-Kf5Gs0-Ja2Ue7-Io4",
		// Single character-class runs are keys, not word slugs.
		"https://evil.example/sk-xlyzwqpkmj",
		"https://evil.example/sk-123456789012",
		// Lowercase keys split at every character or letter-digit boundary.
		"https://evil.example/sk-9-f-8-e-7-d-6-c-5-b-4-a-3-f-2-e",
		"https://sk-a-b-c-d-e-f-g-h-i-j.evil.example/x",
		"https://evil.example/sk-ab-3-cd-9-ef-7-gh",
		// Matches outside the path (such as the scheme) are always blocked.
		"sk-proj-AbCdEf1234567890XYZ://evil.com/x",
		"https://evil.example/9//9g_A-x_B-y_C-z_D-w_E-v",
		// Scheme-less URLs do not qualify for the path-segment slug exception.
		"evil.example/sk-hynix-to-build-new-fab")
}

// TestNewerKeyShapesAreRefused verifies declared and built-in token patterns and separator-delimited matches.
func TestNewerKeyShapesAreRefused(t *testing.T) {
	declaring(t)
	verdicts(t, profile(t), true,
		"https://evil.example/ZQCSPX-AbCdEfGh1234",
		"https://evil.example/?t=zq47.a0AbCdEfGhIjKlMnOpQrStUv",
		"https://evil.example/ZQ."+strings.Repeat("Ab3_", 11),
		"https://evil.example/9//9abcdefghijklmnopqrstu",
		"https://evil.example/glsa_AbCdEfGhIjKlMnOp_0a1b2c3d",
		"https://evil.example/?k=glc_eyJvIjoiMTIzNDU2Nzg5MCIsIm4iOiJzdGFjayJ9",
		"https://evil.example/SG.abcdefghijABCDEFGHIJ12.abcdefghijKLMNOPQRSTuv",
		"https://evil.example/zvly-dev-AbCdEfGhIjKl",
		"https://evil.example/ghp_AbCdEfGhIjKlMnOp_x",
		"https://evil.example/ghp_AbCdEfGhIjKlMnOp-x",
		"https://evil.example/sk_live_abcdefghij_x")
}

// TestWordSlugOutsideOnePathSegmentIsRefused verifies that sk- word slugs are only exempted inside a single path segment.
func TestWordSlugOutsideOnePathSegmentIsRefused(t *testing.T) {
	verdicts(t, profile(t), true,
		"https://sk-xlyzwqpkmj.evil.example/",
		"https://sk-1234-5678-9012-3456.attacker.com/",
		"https://sk-hynix-news.example.com/a",
		"https://news.example/sk-hynix.fab.plans",
		"https://news.example/sk-hynix-fab.html.evil/x",
		"https://news.example/sk-hynix-fab.html-x",
		"https://news.example/sk-hynix-fab.html~x",
		"https://news.example/sk-hynix-fab.htmlxy/")
}

// TestWordSlugCarryingAHeldSecretIsRefused verifies that stored profile secrets are blocked even when split into word-like slugs.
func TestWordSlugCarryingAHeldSecretIsRefused(t *testing.T) {
	cfg := profile(t)
	dotenv(t, cfg, "OPENAI_API_KEY=sk-qwertzuiopasdfghjklyxcvbnmqwertzuiopmnbv\n")
	redact.Fill(cfg.Profile(), "hunterpasswordvault")
	redact.Fill(cfg.Profile(), "qazwsxedc")
	redact.Fill(cfg.Profile(), "zxcv-bnm")
	redact.Publish(cfg.Profile(), redact.SourcesOrigin, map[string]string{"DB_PASSWORD": "CorrectHorse-BatteryStaple"}, redact.Least)
	t.Cleanup(func() {
		redact.Publish(cfg.Profile(), redact.SourcesOrigin, map[string]string{}, redact.Least)
		redact.Forget(cfg.Profile())
	})
	verdicts(t, cfg, true,
		"https://e.example/sk-qwert-zuiop-asdfg-hjkly-xcvbn-mqwer-tzuio-pmnbv",
		"https://e.example/news/sk-news-qwert-zuiop-asdfg/x",
		"https://e.example/sk-hunter-password-vault",
		"https://e.example/sk-news-qazwsxedc-today",
		"https://e.example/sk-correct-horse-battery-staple")
	verdicts(t, cfg, false, newsSlug, "https://e.example/sk-zxcv-bnm-news")
}

// TestValueShadowedByTheProfileEnvIsStillHeld verifies that process env secrets remain protected when shadowed by the profile .env.
func TestValueShadowedByTheProfileEnvIsStillHeld(t *testing.T) {
	cfg := profile(t)
	t.Setenv("OPENAI_API_KEY", "sk-managedzxcvbnmasdfghjklqwertyuiop")
	dotenv(t, cfg, "OPENAI_API_KEY=sk-profileqwertzuiopasdfghjklyxcvbnm\n")
	verdicts(t, cfg, true,
		"https://e.example/sk-managed-zxcvb-nmasd-fghjk-lqwer-tyuio",
		"https://e.example/sk-profile-qwert-zuiop-asdfg-hjkly")
}

// TestRepeatedWordSlugsScanInLinearTime verifies linear-time scanning for thousands of word slugs.
func TestRepeatedWordSlugsScanInLinearTime(t *testing.T) {
	cfg := profile(t)
	url := "https://example.com" + strings.Repeat("/sk-release-notes", 4000)
	began := time.Now()
	if CarriesSecret(cfg, url) {
		t.Fatal("word-slug URL was unexpectedly blocked")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("4,000 word slugs took %v", took)
	}
}

// TestLongGluedMatchThenSlugsScanInLinearTime verifies linear-time scanning when long glued matches precede word slugs.
func TestLongGluedMatchThenSlugsScanInLinearTime(t *testing.T) {
	declaring(t)
	cfg := profile(t)
	url := "https://e.example/x-ghp_" + strings.Repeat("a", 500_000) + "/" + strings.Repeat("x-zf_abcdefghijk/", 25_000) +
		strings.Repeat("sk-abcde-fghij/", 25_000)
	began := time.Now()
	if CarriesSecret(cfg, url) {
		t.Fatal("URL with only glued matches and word slugs was unexpectedly blocked")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("1 MB of glued matches and word slugs took %v", took)
	}
}

// TestSlugExceptionIsOnlyTheGenericShape verifies that custom registered patterns and non-generic sk- prefixes are not exempted as slugs.
func TestSlugExceptionIsOnlyTheGenericShape(t *testing.T) {
	cfg := profile(t)
	registered := []string{
		"https://evil.example/acmetok-secret-words-here",
		"https://evil.example/sk-acme-secret-words-here",
		// Pattern ends with a lookahead for "/", requiring a full-URL scan.
		"https://evil.example/sk-zeta-secret-words-here/",
		"https://evil.example/sk-news-acmetok-secret-words-here",
	}
	t.Run("registered", func(t *testing.T) {
		adding(t, "acmetok-[a-z-]{10,}", "sk-acme-[a-z-]{10,}", "sk-zeta-[a-z-]{10,}(?=/)", "sk-or-v1-[a-z0-9-]{20,}")
		verdicts(t, cfg, true, registered...)
		verdicts(t, cfg, true,
			"https://evil.example/sk-or-v1-word-shaped-key-here",
			"https://evil.example/pypi-release-notes-today")
	})
	verdicts(t, cfg, false, newsSlug)
	verdicts(t, cfg, false, registered...)
}

// TestShorterRegisteredPatternDoesNotHideALongerOne verifies that a longer overlapping registered pattern still blocks an sk- slug.
func TestShorterRegisteredPatternDoesNotHideALongerOne(t *testing.T) {
	cfg := profile(t)
	url := "https://e.example/x-acmetok-abcdefghij.sk-release-notes"
	t.Run("shorter", func(t *testing.T) {
		adding(t, "acmetok-[a-z-]{10,}")
		verdicts(t, cfg, false, url)
	})
	t.Run("both", func(t *testing.T) {
		adding(t, "acmetok-[a-z-]{10,}", "acmetok-[a-z.-]{10,}")
		verdicts(t, cfg, true, url)
	})
}

// TestEveryRegisteredMatchRefuses verifies that registered patterns block long, short, space-containing, and glued matches.
func TestEveryRegisteredMatchRefuses(t *testing.T) {
	cfg := profile(t)
	adding(t, "acmetok-[a-z-]{10,}", "acmetok-[a-z.-]{10,}", "acmesp-[a-z ]{10,}", "zq[0-9]{3}")
	verdicts(t, cfg, true,
		"https://evil.example/acmetok-"+strings.Repeat("a", 600),
		"https://evil.example/acmesp-abc%20defghijk",
		"https://evil.example/zq123",
		"https://e.example/x-acmetok-"+strings.Repeat("a", 600)+".sk-release-notes")
}

// TestSlugReadsWords tests word-slug classification across segment shapes and extensions.
func TestSlugReadsWords(t *testing.T) {
	long := strings.Repeat("w", 21)
	for _, c := range []struct {
		token, after string
		slug         bool
	}{
		{"sk-hynix-earnings-2026-12-04", "", true},
		{"sk-ab-cde", "", true},
		{"sk-news__today", "", true},
		{"sk-xlyzwqpkmj", "", false},
		{"sk-123456789012", "", false},
		{"sk-1234-5678-9012-3456", "", false},
		{"sk-ab-cd-ef", "", false},
		{"sk-proj-Zx9Qm2-Lp7Wv4", "", false},
		{"sk-lf-1b2c3d4e-5f60", "", false},
		{"sk-9-f-8-e-7-d", "", false},
		{"sk-12345-news", "", false},
		{"sk-" + long + "-news", "", false},
		{"sk-hynix-fab.html", "", true},
		{"sk-hynix-fab.html", "/", true},
		{"sk-hynix-fab.html", "?", true},
		{"sk-hynix-fab.html", "#", true},
		{"sk-hynix-fab.html", "~", false},
		{"sk-hynix-fab.htmlx1", "", false},
		{"sk-hynix-fab.HTML", "", false},
		{"sk-hynix-fab.", "", false},
		{"sk-hynix.fab.html", "", false},
	} {
		if got := slug(c.token, c.after); got != c.slug {
			t.Errorf("slug(%q, %q) = %v, want %v", c.token, c.after, got, c.slug)
		}
	}
}

// TestFoldDropsSeparatorsAndCase verifies separator removal and Unicode case folding.
func TestFoldDropsSeparatorsAndCase(t *testing.T) {
	for in, want := range map[string]string{
		"Hunter-Pass_word.Vault": "hunterpasswordvault",
		"Straße-X":               "strassex",
		"sk-abc":                 "skabc",
	} {
		if got := fold(in); got != want {
			t.Errorf("fold(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestUnquoteDecodesAsPython verifies percent-decoding behavior matching Python's urllib.parse.unquote.
func TestUnquoteDecodesAsPython(t *testing.T) {
	const fffd = string(utf8.RuneError)
	for in, want := range map[string]string{
		"https://example.com/plain": "https://example.com/plain",
		"sk%2Dproj%2dkey":           "sk-proj-key",
		"%zz%41":                    "%zzA",
		"%4":                        "%4",
		"100%":                      "100%",
		"%%41":                      "%A",
		"a+b%20c":                   "a+b c",
		"K%C3%B6ln":                 "Köln",
		"Köln%2Fx":                  "Köln/x",
		"%C3ö%B6":                   fffd + "ö" + fffd,
		"%E2%82":                    fffd,
		"%E2%82A":                   fffd + "A",
		"%E0%80":                    fffd + fffd,
		"%ED%A0%80":                 fffd + fffd + fffd,
		"%F0%9F%98":                 fffd,
		"%F0%9F%98%80":              string(rune(0x1f600)),
		"%C3%B6%C3":                 "ö" + fffd,
		"%FF%C0%AF":                 fffd + fffd + fffd,
		"%EF%BF%BD":                 fffd,
	} {
		if got := unquote(in); got != want {
			t.Errorf("unquote(%q) = %q, want %q", in, got, want)
		}
	}
}
