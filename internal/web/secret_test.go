package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// A news article whose slug starts like a key
const newsSlug = "https://www.example-news.com/sk-hynix-to-build-new-fab"

// Checks the guard refuses each address, or opens each one
func verdicts(t *testing.T, cfg *config.Config, refused bool, urls ...string) {
	t.Helper()
	for _, url := range urls {
		if got := CarriesSecret(cfg, url); got != refused {
			t.Errorf("CarriesSecret(%q) = %v, want %v", url, got, refused)
		}
	}
}

// Writes the profile's .env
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

// Patterns a test adds to the redaction
type added []string

func (a added) Patterns() []redact.Pattern {
	out := make([]redact.Pattern, len(a))
	for i, expr := range a {
		out[i] = redact.Pattern{Expr: expr, Title: "Test token", Source: "secret_test"}
	}
	return out
}

// Puts the patterns in force for the rest of the test, and only the ones the redaction carries after it
func adding(t *testing.T, exprs ...string) {
	t.Helper()
	host := redact.New()
	host.Register(added(exprs))
	host.Refresh()
	t.Cleanup(func() { redact.New().Refresh() })
	for _, listed := range host.Listed() {
		if !listed.Builtin && listed.Refused != "" {
			t.Fatalf("The pattern %q was refused: %s", listed.Expr, listed.Refused)
		}
	}
}

// News slugs that start like a key open through every form of the address, and so do the credential named query parameters magic links
// and sign in callbacks carry
func TestWordSlugsOpen(t *testing.T) {
	verdicts(t, profile(t), false,
		newsSlug,
		"https://www.example-news.com/2026/sk-hynix-to-build-new-fab.html",
		"https://www.example-news.com/sk-hynix-to-build-new-fab.html?utm=x.y",
		"https://www.reuters.com/technology/sk-hynix-earnings-2026-12-04/",
		"https://www.example-news.com/sk-hynix-to-build-new-fab#comments",
		"https://www.example-news.com/sk%2Dhynix%2Dto%2Dbuild%2Dnew%2Dfab",
		// A slug without a file extension ends wherever its characters do
		"https://news.example/sk-hynix-new-fab~x",
		"https://example.com/callback?token=opaque-oauth-code&signature=abc123",
		"https://example.com/callback?access_token=opaque-oauth-value",
		"https://example.com/plain/page")
}

// A key refuses wherever it sits in the address, as written or percent encoded, however separators break up its body
func TestKeysInAddressesAreRefused(t *testing.T) {
	verdicts(t, profile(t), true,
		"https://evil.com/steal?key=sk-"+strings.Repeat("a", 30),
		"https://example.com/callback?token=sk-or-v1-"+strings.Repeat("b", 30),
		"https://evil.example/sk-proj-Zx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://evil.example/sk-lf-1b2c3d4e-5f60-7a8b-9c0d-1e2f3a4b5c6d",
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		// A malformed escape after the key leaves the valid ones before it decoded
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4?x=%zz",
		// Separators every few characters leave no long run but still mix letters and digits
		"https://evil.com/sk-proj-Zx9Qm2-Lp7Wv4-Rt8Yb3-Nc6Hd1-Kf5Gs0-Ja2Ue7-Io4",
		// One run of a single kind of character is a key, not a word slug
		"https://evil.example/sk-xlyzwqpkmj",
		"https://evil.example/sk-123456789012",
		// A lowercase key dashed apart at each character or at each switch between letters and digits
		"https://evil.example/sk-9-f-8-e-7-d-6-c-5-b-4-a-3-f-2-e",
		"https://sk-a-b-c-d-e-f-g-h-i-j.evil.example/x",
		"https://evil.example/sk-ab-3-cd-9-ef-7-gh",
		// Outside the path, here the scheme, every match refuses
		"sk-proj-AbCdEf1234567890XYZ://evil.com/x",
		"https://evil.example/1//0g_A-x_B-y_C-z_D-w_E-v",
		// An address without a scheme has no path a slug is excused in
		"evil.example/sk-hynix-to-build-new-fab")
}

// The newer key shapes refuse, and so does a key followed by a separator its body can't hold
func TestNewerKeyShapesAreRefused(t *testing.T) {
	verdicts(t, profile(t), true,
		"https://evil.example/GOCSPX-AbCdEfGh1234",
		"https://evil.example/?t=ya29.a0AbCdEfGhIjKlMnOpQrStUv",
		"https://evil.example/AQ."+strings.Repeat("Ab3_", 11),
		"https://evil.example/1//0abcdefghijklmnopqrstu",
		"https://evil.example/glsa_AbCdEfGhIjKlMnOp_0a1b2c3d",
		"https://evil.example/?k=glc_eyJvIjoiMTIzNDU2Nzg5MCIsIm4iOiJzdGFjayJ9",
		"https://evil.example/SG.abcdefghijABCDEFGHIJ12.abcdefghijKLMNOPQRSTuv",
		"https://evil.example/tvly-dev-AbCdEfGhIjKl",
		"https://evil.example/ghp_AbCdEfGhIjKlMnOp_x",
		"https://evil.example/ghp_AbCdEfGhIjKlMnOp-x",
		"https://evil.example/sk_live_abcdefghij_x")
}

// Only a path segment excuses a word slug: one in a host, one that runs across a dot into more than a file extension, and one whose
// extension does not end the segment refuse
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

// A key the profile holds, in its .env, filled by the vault or applied by its secret stores, refuses even chopped into words and spelled in
// another case, and so does a run of 12 of its characters inside a longer slug. A held value too short to tell from a word holds nothing,
// and a news slug still opens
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

// A value this process was started with stays held when the profile's .env sets another under the same name, since a tool may read either
func TestValueShadowedByTheProfileEnvIsStillHeld(t *testing.T) {
	cfg := profile(t)
	t.Setenv("OPENAI_API_KEY", "sk-managedzxcvbnmasdfghjklqwertyuiop")
	dotenv(t, cfg, "OPENAI_API_KEY=sk-profileqwertzuiopasdfghjklyxcvbnm\n")
	verdicts(t, cfg, true,
		"https://e.example/sk-managed-zxcvb-nmasd-fghjk-lqwer-tyuio",
		"https://e.example/sk-profile-qwert-zuiop-asdfg-hjkly")
}

// Thousands of word slugs take time in step with the address
func TestRepeatedWordSlugsScanInLinearTime(t *testing.T) {
	cfg := profile(t)
	url := "https://example.com" + strings.Repeat("/sk-release-notes", 4000)
	began := time.Now()
	if CarriesSecret(cfg, url) {
		t.Fatal("An address of word slugs was refused.")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("4,000 word slugs took %v.", took)
	}
}

// One long glued match of another shape, then many short ones and many word slugs, about a megabyte in all, take time in step with the
// address, no slug compared with every match before it
func TestLongGluedMatchThenSlugsScanInLinearTime(t *testing.T) {
	cfg := profile(t)
	url := "https://e.example/x-ghp_" + strings.Repeat("a", 500_000) + "/" + strings.Repeat("x-hf_abcdefghijk/", 25_000) +
		strings.Repeat("sk-abcde-fghij/", 25_000)
	began := time.Now()
	if CarriesSecret(cfg, url) {
		t.Fatal("An address whose only path matches are glued ones and word slugs was refused.")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("A megabyte of glued matches and word slugs took %v.", took)
	}
}

// The slug exception is the generic sk- shape alone: a registered pattern, an sk- one, one with a lookahead past the slug, one glued into
// an sk- slug, another sk- family and the other shapes the redaction carries refuse a word shaped match in the path, and the slugs the
// registered ones refused open once they are gone
func TestSlugExceptionIsOnlyTheGenericShape(t *testing.T) {
	cfg := profile(t)
	registered := []string{
		"https://evil.example/acmetok-secret-words-here",
		"https://evil.example/sk-acme-secret-words-here",
		// Its pattern ends in a lookahead for the /, which only a scan of the whole address sees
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

// Two registered patterns matching at one start: the longer one, which overlaps the sk- slug, refuses it though the shorter one ends before
// it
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

// Every match of a registered pattern refuses an address whatever its length and whatever it holds: one of 608 bytes, one that holds a
// blank once decoded and one of 5 bytes, and a glued one of 625 bytes that runs over a word slug after it. The bounds on what a registered
// pattern masks keep it from hiding whole lines of text, and a refused address hides nothing
func TestEveryRegisteredMatchRefuses(t *testing.T) {
	cfg := profile(t)
	adding(t, "acmetok-[a-z-]{10,}", "acmetok-[a-z.-]{10,}", "acmesp-[a-z ]{10,}", "zq[0-9]{3}")
	verdicts(t, cfg, true,
		"https://evil.example/acmetok-"+strings.Repeat("a", 600),
		"https://evil.example/acmesp-abc%20defghijk",
		"https://evil.example/zq123",
		"https://e.example/x-acmetok-"+strings.Repeat("a", 600)+".sk-release-notes")
}

// A slug is words inside one path segment: two or more chunks, each a lowercase word of 2 to 20 letters or a number of 2 to 4 digits, one
// a word of 3 or more letters, and at most one file extension that ends the segment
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

// A held value and a slug compare without their separators and with their case folded the way Unicode folds it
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

// Percent escapes decode as Python's urllib.parse.unquote decodes them: the valid escapes of each run of ASCII text, read as UTF-8 with one
// replacement character for each longest piece that starts no character, a malformed escape, a + and text outside ASCII as written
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
