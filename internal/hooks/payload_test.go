package hooks

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
)

// Sample token matching redaction patterns and its masked middle substring.
var (
	keyedToken  = "ghp_Zq7" + strings.Repeat("x9K", 11)
	tokenMiddle = keyedToken[6 : len(keyedToken)-4]
)

// limitedTo creates a test Config with hooks.payload_max_chars set to limit (0 for unlimited).
func limitedTo(t *testing.T, limit int) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if limit > 0 {
		if err := cfg.Set(hooksconfig.PayloadMaxChars, limit); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

// marshaled encodes view as JSON without HTML escaping.
func marshaled(t *testing.T, view any) string {
	t.Helper()
	var out bytes.Buffer
	write := json.NewEncoder(&out)
	write.SetEscapeHTML(false)
	if err := write.Encode(view); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// Verify secrets are redacted regardless of key name while non-secret strings, structure, and large integers remain intact.
func TestHooksSeeNoSecretUnderAnyKey(t *testing.T) {
	view := Sanitize(limitedTo(t, 0), map[string]any{"method": "POST", "body": map[string]any{
		"messages":        []any{map[string]any{"role": "user", "content": "deploy with " + keyedToken}},
		"x_custom_header": keyedToken,
		keyedToken:        "a token used as a key",
		"api_key":         "plain text",
		"note":            "nothing secret here",
		"max_tokens":      int64(9007199254740993),
		"api_keys":        []any{int64(918273645546372819)},
	}})
	text := marshaled(t, view)
	if strings.Contains(text, tokenMiddle) || strings.Contains(text, "918273645546372819") {
		t.Errorf("sanitized payload leaked credential: %s", text)
	}
	for _, kept := range []string{`"api_key":"<redacted>"`, `"note":"nothing secret here"`, `"role":"user"`, `"method":"POST"`,
		`"max_tokens":9007199254740993`, "a token used as a key"} {
		if !strings.Contains(text, kept) {
			t.Errorf("sanitized payload missing %s: %s", kept, text)
		}
	}
}

// Verify secrets are masked before truncation so partial tokens cannot leak.
func TestHooksGetSecretsMaskedBeforeTheyAreCut(t *testing.T) {
	long := strings.Repeat("w", 7989) + " " + keyedToken + " " + strings.Repeat("v", 3999)
	text := marshaled(t, Sanitize(limitedTo(t, 10000), map[string]any{"content": long}))
	if !strings.Contains(text, "...[truncated ") || strings.Contains(text, keyedToken[:10]) || strings.Contains(text, tokenMiddle) {
		t.Errorf("truncated payload leaked token fragment: %s", text)
	}
}

// Verify non-JSON-serializable values fall back to redacted, length-limited strings.
func TestAValueWithNoJSONFormIsMasked(t *testing.T) {
	view := Sanitize(limitedTo(t, 0), []any{"key " + keyedToken, math.Inf(1)})
	text, ok := view.(string)
	if !ok || !strings.Contains(text, "key ") || strings.Contains(text, tokenMiddle) {
		t.Errorf("non-JSON fallback returned unexpected value %#v", view)
	}
	cut, ok := Sanitize(limitedTo(t, 1000), []any{strings.Repeat("y", 3000), math.Inf(1)}).(string)
	if !ok || len([]rune(cut)) != 1000 {
		t.Errorf("non-JSON fallback exceeded limit: got %d runes, want 1000", len([]rune(cut)))
	}
}

// Verify kindOf labels and preview fallback when payloads exceed all size bounds.
func TestKindsOfValues(t *testing.T) {
	for _, c := range []struct {
		value any
		want  string
	}{
		{json.Number("12"), "int"}, {json.Number("-3"), "int"}, {json.Number("1.5"), "float"}, {json.Number("2e10"), "float"},
		{float64(1), "float"}, {"x", "str"}, {true, "bool"}, {nil, "NoneType"}, {[]any{}, "list"}, {map[string]any{}, "dict"},
	} {
		if got := kindOf(c.value); got != c.want {
			t.Errorf("kindOf(%#v) = %s, want %s", c.value, got, c.want)
		}
	}
	view, ok := Sanitize(limitedTo(t, 1000), map[string]any{"text": strings.Repeat("x", 5000)}).(map[string]any)
	if !ok || view["_truncated"] != true || view["original_type"] != "dict" {
		t.Errorf("expected truncated preview map, got %#v", view)
	}
}
