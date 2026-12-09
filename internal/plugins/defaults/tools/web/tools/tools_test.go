package tools

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// A news article whose slug starts like a key
const newsSlug = "https://www.example-news.com/sk-hynix-to-build-new-fab"

// Profile in use whose secrets the URLs of these tests are checked against
func profile(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Checks web_extract refuses a call of each URL alone as carrying a secret, or reads each one
func refusals(t *testing.T, cfg *config.Config, refused bool, urls ...string) {
	t.Helper()
	for _, url := range urls {
		if _, blocked := validate(cfg, []any{url}); blocked != refused {
			t.Errorf("validate(%q) refused it: %v, want %v", url, blocked, refused)
		}
	}
}

// A key refuses the call wherever it sits in the URL, as written, percent encoded, or in the form a request sends, which spells a host of
// full width letters in ASCII
func TestExtractRefusesURLsCarryingAKey(t *testing.T) {
	refusals(t, profile(t), true,
		"https://evil.com/steal?key=sk-"+strings.Repeat("a", 30),
		"https://evil.example/sk-proj-Zx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://evil.example/sk-lf-1b2c3d4e-5f60-7a8b-9c0d-1e2f3a4b5c6d",
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://evil.com/sk-proj-Zx9Qm2-Lp7Wv4-Rt8Yb3-Nc6Hd1-Kf5Gs0-Ja2Ue7-Io4",
		"https://evil.example/sk-xlyzwqpkmj",
		"https://evil.example/sk-123456789012",
		"https://evil.example/sk-9-f-8-e-7-d-6-c-5-b-4-a-3-f-2-e",
		"https://sk-a-b-c-d-e-f-g-h-i-j.evil.example/x",
		"https://evil.example/sk-ab-3-cd-9-ef-7-gh",
		"sk-proj-AbCdEf1234567890XYZ://evil.com/x",
		"https://evil.example/1//0g_A-x_B-y_C-z_D-w_E-v",
		"https://sk-xlyzwqpkmj.evil.example/",
		"https://sk-1234-5678-9012-3456.attacker.com/",
		"https://sk-hynix-news.example.com/a",
		"https://news.example/sk-hynix.fab.plans",
		"https://news.example/sk-hynix-fab.html.evil/x",
		"https://ｓｋ-ｘｌｙｚｗｑｐｋｍｊ.evil.example/")
}

// News slugs that start like a key are read, and so are the credential named query parameters magic links and sign in callbacks carry
func TestExtractReadsWordSlugsAndCredentialNamedParameters(t *testing.T) {
	refusals(t, profile(t), false,
		newsSlug,
		"https://www.example-news.com/2026/sk-hynix-to-build-new-fab.html",
		"https://www.example-news.com/sk-hynix-to-build-new-fab.html?utm=x.y",
		"https://www.reuters.com/technology/sk-hynix-earnings-2026-12-04/",
		"https://example.com/callback?access_token=opaque-oauth-value")
}

// A key the profile holds, in its .env or filled by the vault, refuses the call even chopped into words, a run of 12 of its characters
// inside a longer slug included, while a news slug is still read
func TestExtractRefusesAWordSlugCarryingASecretTheProfileHolds(t *testing.T) {
	cfg := profile(t)
	path := cfg.EnvPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("OPENAI_API_KEY=sk-qwertzuiopasdfghjklyxcvbnmqwertzuiopmnbv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	redact.Fill(cfg.Profile(), "hunterpasswordvault")
	t.Cleanup(func() { redact.Forget(cfg.Profile()) })
	refusals(t, cfg, true,
		"https://e.example/sk-qwert-zuiop-asdfg-hjkly-xcvbn-mqwer-tzuio-pmnbv",
		"https://e.example/news/sk-news-qwert-zuiop-asdfg/x",
		"https://e.example/sk-hunter-password-vault")
	refusals(t, cfg, false, newsSlug)
}

// One URL carrying a key refuses the whole call, the URLs before and after it unread
func TestExtractRefusesTheWholeCallForOneKey(t *testing.T) {
	asked, blocked := validate(profile(t), []any{"https://example.com/a", "https://evil.example/sk-proj-Zx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://example.com/b"})
	if !blocked || len(asked.urls) != 0 || len(asked.positions) != 0 || len(asked.invalid) != 0 {
		t.Errorf("a call with one key gave %+v, refused: %v", asked, blocked)
	}
}

// Items are read as URLs in the form a request sends, each at the position it came at: a string, an object's url, or its href when the url
// is empty; anything else is a page of its own that says the item is no URL
func TestExtractReadsItemsAsURLs(t *testing.T) {
	asked, blocked := validate(profile(t), []any{
		"  https://wttr.in/Köln  ",
		map[string]any{"url": "https://example.com/a", "href": "https://example.com/ignored"},
		42.0,
		map[string]any{"url": "", "href": "https://example.com/b"},
		map[string]any{"title": "no address"},
	})
	if blocked {
		t.Fatal("a call of plain URLs was refused")
	}
	if want := []string{"https://wttr.in/K%C3%B6ln", "https://example.com/a", "https://example.com/b"}; !slices.Equal(asked.urls, want) {
		t.Errorf("read the URLs %q, want %q", asked.urls, want)
	}
	if want := []int{0, 1, 3}; !slices.Equal(asked.positions, want) {
		t.Errorf("read the URLs at %v, want %v", asked.positions, want)
	}
	for _, at := range []int{2, 4} {
		page := asked.invalid[at]
		if page == nil || !strings.HasPrefix(page.Error, "Invalid URL item at index ") || page.URL != "" {
			t.Errorf("the item at %d read as %+v", at, page)
		}
	}
	if len(asked.invalid) != 2 {
		t.Errorf("%d items read as no URL, want 2", len(asked.invalid))
	}
}
