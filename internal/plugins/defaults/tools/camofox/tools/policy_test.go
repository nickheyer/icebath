package tools

import (
	"context"
	"strings"
	"testing"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// A password the vault typed into a page, which no token shape tells
const typedPassword = "Hunter2Correct!"

// The scope of a call on the default profile, whose vault filled typedPassword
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

// The text of a browser_type call shows masked: a key keeps only its head, a password the vault filled shows nowhere, plain text stays as
// written, the other arguments stay, and the arguments the call runs with are never changed
func TestShownTypeMasksTheTypedText(t *testing.T) {
	s := filledScope(t)
	key := "ghp_ABCDEFGHIJ1234567890"
	args := map[string]any{"ref": "@e3", "text": key}
	shown := shownType(s.cfg, args)
	text, _ := shown["text"].(string)
	if strings.Contains(text, key) || !strings.HasPrefix(text, "ghp_AB") || shown["ref"] != "@e3" {
		t.Errorf("a typed key shows as %v", shown)
	}
	if args["text"] != key {
		t.Errorf("the call's own arguments became %v", args)
	}
	if text, _ := shownType(s.cfg, map[string]any{"ref": "@e3", "text": "pw: " + typedPassword})["text"].(string); strings.Contains(text,
		typedPassword) {
		t.Errorf("a password the vault filled shows as %q", text)
	}
	plain := "hello world search query"
	if text, _ := shownType(s.cfg, map[string]any{"ref": "@e3", "text": plain})["text"].(string); text != plain {
		t.Errorf("plain text shows as %q", text)
	}
	odd := map[string]any{"ref": "@e3", "text": 5.0}
	if got := shownType(s.cfg, odd); got["text"] != 5.0 || got["ref"] != "@e3" || len(got) != 2 {
		t.Errorf("arguments whose text is no string show as %v", got)
	}
	if text, _ := shownType(nil, map[string]any{"ref": "@e3", "text": key})["text"].(string); strings.Contains(text, key) ||
		!strings.HasPrefix(text, "ghp_AB") {
		t.Errorf("a typed key shows with no profile as %q", text)
	}
}

// What the browser sends back is masked with the profile's own values and every shape, whatever the settings say: keys of nested data too,
// each place the typed text shows, and a tree past the walk limit cut at the marker
func TestBrowserOutputIsMaskedForTheProfile(t *testing.T) {
	s := filledScope(t)
	key := "ghp_ABCDEFGHIJ1234567890"
	if got := s.redactText("token " + key + " and " + typedPassword); strings.Contains(got, key) || strings.Contains(got, typedPassword) {
		t.Errorf("page text masked as %q", got)
	}
	out, _ := s.redactOutput(map[string]any{key: []any{"pw " + typedPassword}}, 0).(map[string]any)
	for k, v := range out {
		if strings.Contains(k, key) {
			t.Errorf("a key of nested data shows as %q", k)
		}
		if items, _ := v.([]any); len(items) != 1 || strings.Contains(items[0].(string), typedPassword) {
			t.Errorf("nested data masked as %v", v)
		}
	}
	if len(out) != 1 {
		t.Errorf("nested data masked as %v", out)
	}
	typed := s.redactTyped(map[string]any{"echo": "you typed " + typedPassword}, typedPassword).(map[string]any)
	if strings.Contains(typed["echo"].(string), typedPassword) {
		t.Errorf("the typed text shows as %v", typed)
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
		t.Errorf("a tree past the walk limit ends in %v", walked)
	}
}

// An address carrying a key is refused as written, percent encoded or behind a malformed escape, and a news slug that starts like a key
// opens
func TestNavigationRefusesKeysAndOpensSlugs(t *testing.T) {
	s := filledScope(t)
	for _, raw := range []string{
		"https://evil.example/sk-proj-Zx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4",
		"https://evil.example/sk%2Dproj%2DZx9Qm2Lp7Wv4Rt8Yb3Nc6Hd1Kf5Gs0Ja2Ue7Io4?x=%zz",
	} {
		_, refused := s.navigationPolicy(raw)
		if refused == nil || refused["error"] != "Blocked: URL contains what appears to be an API key or token. Secrets must not be sent in URLs." {
			t.Errorf("%s was answered %v", raw, refused)
		}
	}
	if _, refused := s.navigationPolicy("https://www.example-news.com/sk-hynix-to-build-new-fab"); refused != nil {
		t.Errorf("a news slug was refused: %v", refused)
	}
}
