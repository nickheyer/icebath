package tools

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Benign news URL with a slug starting with "sk-".
const newsSlug = "https://www.example-news.com/sk-hynix-to-build-new-fab"

// profile creates an isolated config profile for secret-scanning tests.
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

// refusals verifies that validate accepts or rejects each URL as expected.
func refusals(t *testing.T, cfg *config.Config, refused bool, urls ...string) {
	t.Helper()
	for _, url := range urls {
		if _, blocked := validate(cfg, []any{url}); blocked != refused {
			t.Errorf("validate(%q) blocked=%v, want %v", url, blocked, refused)
		}
	}
}

// Verify that URLs containing API key patterns (raw, percent-encoded, or fullwidth-normalized) are blocked.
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
		"https://evil.example/glpat-g_A-x_B-y_C-z_D-w_E-v",
		"https://sk-xlyzwqpkmj.evil.example/",
		"https://sk-1234-5678-9012-3456.attacker.com/",
		"https://sk-hynix-news.example.com/a",
		"https://news.example/sk-hynix.fab.plans",
		"https://news.example/sk-hynix-fab.html.evil/x",
		"https://ｓｋ-ｘｌｙｚｗｑｐｋｍｊ.evil.example/")
}

// Verify that benign news slugs and OAuth callback query parameters are allowed.
func TestExtractReadsWordSlugsAndCredentialNamedParameters(t *testing.T) {
	refusals(t, profile(t), false,
		newsSlug,
		"https://www.example-news.com/2026/sk-hynix-to-build-new-fab.html",
		"https://www.example-news.com/sk-hynix-to-build-new-fab.html?utm=x.y",
		"https://www.reuters.com/technology/sk-hynix-earnings-2026-12-04/",
		"https://example.com/callback?access_token=opaque-oauth-value")
}

// Verify that secrets from .env or the vault are blocked even when split into slug segments.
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

// Verify that a single blocked URL rejects the entire batch.
func TestExtractRefusesTheWholeCallForOneKey(t *testing.T) {
	asked, blocked := validate(profile(t), []any{"https://example.com/a", "https://evil.example/sk-proj-Zx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://example.com/b"})
	if !blocked || len(asked.urls) != 0 || len(asked.positions) != 0 || len(asked.invalid) != 0 {
		t.Errorf("validate() = (%+v, blocked=%v), want empty and blocked=true", asked, blocked)
	}
}

// Verify that URL items are normalized by position and non-URL items become per-index errors.
func TestExtractReadsItemsAsURLs(t *testing.T) {
	asked, blocked := validate(profile(t), []any{
		"  https://wttr.in/Köln  ",
		map[string]any{"url": "https://example.com/a", "href": "https://example.com/ignored"},
		42.0,
		map[string]any{"url": "", "href": "https://example.com/b"},
		map[string]any{"title": "no address"},
	})
	if blocked {
		t.Fatal("validate() unexpectedly blocked valid URLs")
	}
	if want := []string{"https://wttr.in/K%C3%B6ln", "https://example.com/a", "https://example.com/b"}; !slices.Equal(asked.urls, want) {
		t.Errorf("urls = %q, want %q", asked.urls, want)
	}
	if want := []int{0, 1, 3}; !slices.Equal(asked.positions, want) {
		t.Errorf("positions = %v, want %v", asked.positions, want)
	}
	for _, at := range []int{2, 4} {
		page := asked.invalid[at]
		if page == nil || !strings.HasPrefix(page.Error, "Invalid URL item at index ") || page.URL != "" {
			t.Errorf("invalid[%d] = %+v, want Invalid URL error", at, page)
		}
	}
	if len(asked.invalid) != 2 {
		t.Errorf("len(invalid) = %d, want 2", len(asked.invalid))
	}
}

// TestPageTextHelpersNormalizeAndStrip verifies search query normalization, cache host slugs, inline image placeholders, document
// names for extensionless URLs, and whole numbers read from text arguments.
func TestPageTextHelpersNormalizeAndStrip(t *testing.T) {
	if got := normalQuery("  Go\tGenerics \n Tutorial "); got != "go generics tutorial" {
		t.Errorf("normalized query = %q, want go generics tutorial", got)
	}
	for raw, want := range map[string]string{"https://Example.com:8443/path": "Example.com", "https://bücher.example/": "b-cher.example",
		"http://[::1]:8080/": "__1", "not a url": "page"} {
		if got := hostSlug(raw); got != want {
			t.Errorf("hostSlug(%q) = %q, want %q", raw, got, want)
		}
	}
	text := "before ![chart](data:image/png;base64,iVBORw0KGgo=) mid (data:image/gif;base64,R0lG) end data:image/jpeg;base64,/9j/4AAQ " +
		"![](data:image/png;base64,AAAA)"
	if got, want := images(text), "before [IMAGE: chart] mid [IMAGE] end [IMAGE] [IMAGE]"; got != want {
		t.Errorf("images = %q, want %q", got, want)
	}
	for raw, want := range map[string]string{"https://example.com/files/report": "report.pdf", "https://example.com/a.pdf": "a.pdf",
		"https://example.com/": "document.pdf"} {
		if got := documentName(raw, "PDF document"); got != want {
			t.Errorf("documentName(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := documentName("https://example.com/data", "SQLite database"); got != "data.sqlite" {
		t.Errorf("SQLite document name = %q, want data.sqlite", got)
	}
	if got := documentName("https://example.com/page", "HTML page"); got != "page" {
		t.Errorf("document name for a kind without an extension = %q, want page", got)
	}
	for value, want := range map[any]int{"  42 ": 42, "-7": -7, 3.0: 3, true: 1} {
		if got, ok := whole(value); !ok || got != want {
			t.Errorf("whole(%v) = %d, %v, want %d", value, got, ok, want)
		}
	}
	if _, ok := whole("4.5"); ok {
		t.Error("a decimal read as a whole number")
	}
}
