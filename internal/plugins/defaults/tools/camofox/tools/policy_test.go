package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	camofoxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/web"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// Synthetic password used to test vault secret redaction.
const typedPassword = "Hunter2Correct!"

// filledScope returns a test scope with typedPassword stored in the profile vault.
func filledScope(t *testing.T) *scope {
	t.Helper()
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: browserconfig.Key, Title: "Browser"}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	redact.Fill(cfg.Profile(), typedPassword)
	t.Cleanup(func() { redact.Forget(cfg.Profile()) })
	return &scope{ctx: context.Background(), cfg: cfg}
}

// TestShownTypeMasksTheTypedText verifies that browser_type masks keys and vault passwords without mutating input args.
func TestShownTypeMasksTheTypedText(t *testing.T) {
	s := filledScope(t)
	key := "ghp_ABCDEFGHIJ1234567890"
	args := map[string]any{"ref": "@e3", "text": key}
	shown := shownType(s.cfg, args)
	text, _ := shown["text"].(string)
	if strings.Contains(text, key) || !strings.HasPrefix(text, "ghp_AB") || shown["ref"] != "@e3" {
		t.Errorf("typed key shown as %v", shown)
	}
	if args["text"] != key {
		t.Errorf("input args mutated to %v", args)
	}
	if text, _ := shownType(s.cfg, map[string]any{"ref": "@e3", "text": "pw: " + typedPassword})["text"].(string); strings.Contains(text,
		typedPassword) {
		t.Errorf("vault password leaked in %q", text)
	}
	plain := "hello world search query"
	if text, _ := shownType(s.cfg, map[string]any{"ref": "@e3", "text": plain})["text"].(string); text != plain {
		t.Errorf("plain text = %q, want %q", text, plain)
	}
	odd := map[string]any{"ref": "@e3", "text": 5.0}
	if got := shownType(s.cfg, odd); got["text"] != 5.0 || got["ref"] != "@e3" || len(got) != 2 {
		t.Errorf("non-string text args = %v", got)
	}
	if text, _ := shownType(nil, map[string]any{"ref": "@e3", "text": key})["text"].(string); strings.Contains(text, key) ||
		!strings.HasPrefix(text, "ghp_AB") {
		t.Errorf("typed key without profile = %q", text)
	}
}

// TestBrowserOutputIsMaskedForTheProfile verifies forced secret redaction across text, nested maps, typed echoes, and deep trees.
func TestBrowserOutputIsMaskedForTheProfile(t *testing.T) {
	s := filledScope(t)
	key := "ghp_ABCDEFGHIJ1234567890"
	if got := s.redactText("token " + key + " and " + typedPassword); strings.Contains(got, key) || strings.Contains(got, typedPassword) {
		t.Errorf("unredacted secret in %q", got)
	}
	out, _ := s.redactOutput(map[string]any{key: []any{"pw " + typedPassword}}, 0).(map[string]any)
	for k, v := range out {
		if strings.Contains(k, key) {
			t.Errorf("unredacted map key %q", k)
		}
		if items, _ := v.([]any); len(items) != 1 || strings.Contains(items[0].(string), typedPassword) {
			t.Errorf("unredacted nested value %v", v)
		}
	}
	if len(out) != 1 {
		t.Errorf("len(out) = %d, want 1 (%v)", len(out), out)
	}
	typed := s.redactTyped(map[string]any{"echo": "you typed " + typedPassword}, typedPassword).(map[string]any)
	if strings.Contains(typed["echo"].(string), typedPassword) {
		t.Errorf("unredacted typed echo %v", typed)
	}
	var deep any = "leaf"
	for range redact.WalkDepth + 1 {
		deep = []any{deep}
	}
	walked := s.redactOutput(deep, 0)
	for range redact.WalkDepth {
		walked = walked.([]any)[0]
	}
	if walked != redact.WalkMarker {
		t.Errorf("deep tree leaf = %v, want %v", walked, redact.WalkMarker)
	}
}

// TestNavigationRefusesKeysAndOpensSlugs checks that API keys in URLs are blocked while normal article slugs are allowed.
func TestNavigationRefusesKeysAndOpensSlugs(t *testing.T) {
	s := filledScope(t)
	for _, raw := range []string{
		"https://evil.example/sk-proj-Zx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4?x=%zz",
	} {
		_, refused := s.navigationPolicy(raw)
		if refused == nil || refused["error"] != "Blocked: URL contains what appears to be an API key or token. Secrets must not be sent in URLs." {
			t.Errorf("navigationPolicy(%q) = %v, want secret-URL block", raw, refused)
		}
	}
	if _, refused := s.navigationPolicy("https://www.example-news.com/sk-hynix-to-build-new-fab"); refused != nil {
		t.Errorf("unexpectedly blocked article slug: %v", refused)
	}
}

func policyTestScope(t *testing.T, serverURL string) *scope {
	t.Helper()
	t.Setenv(camofoxconfig.URLEnv, "")
	cfg := config.New(t.TempDir())
	browserconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	camofoxconfig.Register(cfg)
	webconfig.Register(cfg, func(*config.Config, string) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if serverURL != "" {
		if err := cfg.Set(camofoxconfig.URL, serverURL); err != nil {
			t.Fatal(err)
		}
	}
	return &scope{ctx: context.Background(), cfg: cfg, r: &registrant{sessions: map[slot]*session{}}}
}

// TestCamofoxNavigationMatchesSharedNavigation verifies that Camofox navigationPolicy produces the same verdicts as web.Navigation.
func TestCamofoxNavigationMatchesSharedNavigation(t *testing.T) {
	s := policyTestScope(t, "")
	if err := s.cfg.Set(webconfig.BlocklistEnabled, true); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Set(webconfig.BlocklistDomains, []string{"blocked.example.invalid"}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"about:blank",
		"file:///etc/passwd",
		"https:///missing-host",
		"http://169.254.169.254/latest",
		"http://intranet.internal/",
		"http://10.0.0.5/admin",
		"https://93.184.216.34/public",
		"https://blocked.example.invalid/page",
	} {
		want := web.Navigation(s.cfg, raw, web.Policy{Private: false, Remote: true})
		_, got := s.navigationPolicy(raw)
		if (want == nil) != (got == nil) {
			t.Errorf("navigationPolicy(%q) = %v, want match with web.Navigation (%v)", raw, got, want)
		} else if want != nil && got["error"] != want.Message {
			t.Errorf("navigationPolicy(%q) error = %q, want %q", raw, got["error"], want.Message)
		}
	}
}

// TestCamofoxRechecksLandedURLAfterRedirect verifies that navigate, click, and back refuse when the landed URL violates policy and reset the tab to about:blank.
func TestCamofoxRechecksLandedURLAfterRedirect(t *testing.T) {
	var mu sync.Mutex
	var resetURLs []string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tabs":
			_ = json.NewEncoder(w).Encode(map[string]any{"tabId": "tab-1", "url": "http://10.0.0.5/admin"})
		case r.Method == http.MethodPost && r.URL.Path == "/tabs/tab-1/navigate":
			if u, _ := body["url"].(string); u == "about:blank" {
				mu.Lock()
				resetURLs = append(resetURLs, u)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": "about:blank"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": "http://10.0.0.5/admin"})
		case r.Method == http.MethodPost && r.URL.Path == "/tabs/tab-1/click":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": "https://blocked.example.invalid/p"})
		case r.Method == http.MethodPost && r.URL.Path == "/tabs/tab-1/back":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": "http://10.0.0.5/back"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	t.Cleanup(stub.Close)

	s := policyTestScope(t, stub.URL)
	if err := s.cfg.Set(webconfig.BlocklistEnabled, true); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Set(webconfig.BlocklistDomains, []string{"blocked.example.invalid"}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		run  func() string
		want string
	}{
		{"navigate redirect to private", func() string { return s.navigate("https://93.184.216.34/r", "task-1") }, "private or internal"},
		{"click to blocklisted", func() string { return s.click("@e1", "task-1") }, "Blocked by website policy"},
		{"back to private", func() string { return s.back("task-1") }, "private or internal"},
	} {
		raw := tc.run()
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("%s: invalid JSON %q: %v", tc.name, raw, err)
		}
		if parsed["success"] != false || !strings.Contains(text(parsed["error"]), tc.want) {
			t.Fatalf("%s: got %v, want refusal containing %q", tc.name, parsed, tc.want)
		}
	}
	mu.Lock()
	resets := len(resetURLs)
	mu.Unlock()
	if resets != 3 {
		t.Fatalf("expected 3 resets to about:blank, got %d", resets)
	}
}

// TestEvaluationNamesTheSensitivePrimitive verifies that the restricted evaluation check names the primitive an expression
// reaches, written directly, in any letter case, or spelled across string literals.
func TestEvaluationNamesTheSensitivePrimitive(t *testing.T) {
	for expression, want := range map[string]string{
		"document.cookie":                    "document.cookie",
		"DOCUMENT . COOKIE":                  "document.cookie",
		"navigator.sendBeacon('/collect')":   "network beacon",
		`window["local" + "Storage"].length`: "web storage",
		"1 + 2":                              "",
	} {
		if got := riskyReason(expression); got != want {
			t.Errorf("riskyReason(%q) = %q, want %q", expression, got, want)
		}
	}
}

// TestCutTakesTheFooterTruncateWrites verifies that Cut splits off both truncation footers and leaves other text whole.
func TestCutTakesTheFooterTruncateWrites(t *testing.T) {
	body, left, stored := Cut("line one\n\n[... 3 more lines truncated. Full snapshot: read_file path=\"/tmp/snap.txt\" offset=2 limit=200]")
	if body != "line one" || left != 3 || stored != "/tmp/snap.txt" {
		t.Errorf("saved footer cut to %q, %d, %q", body, left, stored)
	}
	body, left, stored = Cut("line one\n\n[... 5 more lines truncated, use browser_snapshot for full content]")
	if body != "line one" || left != 5 || stored != "" {
		t.Errorf("unsaved footer cut to %q, %d, %q", body, left, stored)
	}
	if body, left, stored := Cut("line one"); body != "line one" || left != 0 || stored != "" {
		t.Errorf("text without a footer cut to %q, %d, %q", body, left, stored)
	}
}
