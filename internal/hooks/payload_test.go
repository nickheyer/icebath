package hooks

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
)

// A token of a shape the redaction knows, and the part of it no masked form of it shows: all but its first six and its last four
// characters
var (
	keyedToken  = "ghp_Zq7" + strings.Repeat("x9K", 11)
	tokenMiddle = keyedToken[6 : len(keyedToken)-4]
)

// Settings of a profile of the test's own whose hooks are handed views of at most the characters given, of any length for zero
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

// The view as the JSON a hook reads, nothing in it escaped for HTML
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

// A hook sees no token, whatever key holds it: in a message, under a key of no secret name, as a key itself, and a number under a key of a
// credential. The keys the hooks always mask still read as masked whatever their values look like, the shape of the request stays, a
// safe text stays as it was, and a number that is no credential keeps every digit
func TestHooksSeeNoSecretUnderAnyKey(t *testing.T) {
	view := Sanitize(limitedTo(t, 0), map[string]any{"method": "POST", "body": map[string]any{
		"messages":        []any{map[string]any{"role": "user", "content": "deploy with " + keyedToken}},
		"x_custom_header": keyedToken,
		keyedToken:        "a token used as a key",
		"api_key":         "plain words",
		"note":            "nothing secret here",
		"max_tokens":      int64(9007199254740993),
		"api_keys":        []any{int64(918273645546372819)},
	}})
	text := marshaled(t, view)
	if strings.Contains(text, tokenMiddle) || strings.Contains(text, "918273645546372819") {
		t.Errorf("a hook sees a credential: %s", text)
	}
	for _, kept := range []string{`"api_key":"<redacted>"`, `"note":"nothing secret here"`, `"role":"user"`, `"method":"POST"`,
		`"max_tokens":9007199254740993`, "a token used as a key"} {
		if !strings.Contains(text, kept) {
			t.Errorf("the view lost %s: %s", kept, text)
		}
	}
}

// A token is masked whole before a text is cut to the bounds, so the cut never leaves a part of it no pattern knows
func TestHooksGetSecretsMaskedBeforeTheyAreCut(t *testing.T) {
	long := strings.Repeat("w", 7989) + " " + keyedToken + " " + strings.Repeat("v", 3999)
	text := marshaled(t, Sanitize(limitedTo(t, 10000), map[string]any{"content": long}))
	if !strings.Contains(text, "...[truncated ") || strings.Contains(text, keyedToken[:10]) || strings.Contains(text, tokenMiddle) {
		t.Errorf("the cut view shows a part of the token: %s", text)
	}
}

// A value with no JSON form reaches a hook as its text, masked as every other text and cut to the limit
func TestAValueWithNoJSONFormIsMasked(t *testing.T) {
	view := Sanitize(limitedTo(t, 0), []any{"key " + keyedToken, math.Inf(1)})
	text, ok := view.(string)
	if !ok || !strings.Contains(text, "key ") || strings.Contains(text, tokenMiddle) {
		t.Errorf("a value with no JSON form reached the hook as %#v", view)
	}
	cut, ok := Sanitize(limitedTo(t, 1000), []any{strings.Repeat("y", 3000), math.Inf(1)}).(string)
	if !ok || len([]rune(cut)) != 1000 {
		t.Errorf("a value with no JSON form past the limit reached the hook as %d characters", len([]rune(cut)))
	}
}

// A number is named int or float as its JSON writes it, and a view past every bound is a preview that names the kind of what it shows
func TestKindsOfValues(t *testing.T) {
	for _, c := range []struct {
		value any
		want  string
	}{
		{json.Number("12"), "int"}, {json.Number("-3"), "int"}, {json.Number("1.5"), "float"}, {json.Number("2e10"), "float"},
		{float64(1), "float"}, {"x", "str"}, {true, "bool"}, {nil, "NoneType"}, {[]any{}, "list"}, {map[string]any{}, "dict"},
	} {
		if got := kindOf(c.value); got != c.want {
			t.Errorf("%#v is named %s, not %s", c.value, got, c.want)
		}
	}
	view, ok := Sanitize(limitedTo(t, 1000), map[string]any{"text": strings.Repeat("x", 5000)}).(map[string]any)
	if !ok || view["_truncated"] != true || view["original_type"] != "dict" {
		t.Errorf("a view past every bound came out as %#v", view)
	}
}
