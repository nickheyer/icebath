package tools

import (
	"context"
	"strings"
	"testing"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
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
