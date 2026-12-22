package icebath

import (
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	proxyconfig "github.com/nickheyer/icebath/v2/internal/proxy/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// TestValuesAreWrittenInTheGrammar verifies that EncodeValue writes every kind of Go value as one line the server reads back as the
// same value: text stays text whatever it reads like, empty text is BlankValue, nil resets, a duration is its text, lists and mappings
// are flow collections with their keys in order, an Encoded value goes as it is at any depth, and what cannot be written is refused.
func TestValuesAreWrittenInTheGrammar(t *testing.T) {
	type entry struct {
		URL  string `json:"url"`
		Port int    `json:"port"`
	}
	for _, c := range []struct {
		value any
		want  string
	}{
		{nil, ResetValue},
		{"", BlankValue},
		{"yes", `"yes"`},
		{"50", `"50"`},
		{"null", `"null"`},
		{"two\nlines", `"two\nlines"`},
		{"straße", `"straße"`},
		{3, "3"},
		{uint8(7), "7"},
		{2.5, "2.5"},
		{math.Inf(-1), "-.inf"},
		{true, "true"},
		{90 * time.Second, `"1m30s"`},
		{[]string{"a", "b"}, `["a", "b"]`},
		{[]string(nil), "[]"},
		{map[string]any{"b": 1, "a": []int{1, 2}}, `{"a": [1, 2], "b": 1}`},
		{map[string]any{"prod": Encoded("{url: ••••••••}")}, `{"prod": {url: ••••••••}}`},
		{Encoded("[x, y]"), "[x, y]"},
		{entry{URL: "https://example.com", Port: 443}, `{"port": 443, "url": "https://example.com"}`},
		{new(int), "0"},
		{(*int)(nil), ResetValue},
	} {
		got, err := EncodeValue(c.value)
		if err != nil || got != c.want {
			t.Errorf("EncodeValue(%#v) = (%s, %v), want %s", c.value, got, err, c.want)
		}
	}
	for _, refused := range []any{"\xff", map[int]int{1: 2}, Encoded("a\nb")} {
		if got, err := EncodeValue(refused); err == nil {
			t.Errorf("EncodeValue(%#v) = %s, want a refusal", refused, got)
		}
	}
	for _, value := range []any{"yes", "", "two\nlines", "tab\there \"quoted\" back\\slash", "  \x7f \u0085", 3, 2.5, true,
		[]any{"a", 1, false}, map[string]any{"a.b": "c", "d": []any{}}} {
		encoded, err := EncodeValue(value)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeValue(encoded)
		if err != nil || !reflect.DeepEqual(decoded, value) {
			t.Errorf("DecodeValue(EncodeValue(%#v)) = (%#v, %v) through %s", value, decoded, err, encoded)
		}
	}
	if _, err := DecodeValue("{unclosed"); err == nil {
		t.Error("DecodeValue() of a value that is no YAML succeeded")
	}
}

// TestValuesReadAsTextAndLists verifies ValueText and ValueList on the values a setting is listed with.
func TestValuesReadAsTextAndLists(t *testing.T) {
	for value, want := range map[string]string{"'yes'": "yes", "yes": "yes", "3": "3", "true": "true", "null": "", "[a]": "", "{a: 1}": "",
		BlankValue: "", "{unclosed": ""} {
		if got := ValueText(value); got != want {
			t.Errorf("ValueText(%s) = %q, want %q", value, got, want)
		}
	}
	if got := ValueList("[a, 2, true, null]"); !slices.Equal(got, []string{"a", "2", "true", ""}) {
		t.Errorf("ValueList() = %q", got)
	}
	if got := ValueList("a"); got != nil {
		t.Errorf("ValueList() of a value that is no list = %q, want nil", got)
	}
}

// TestKeysEscapeTheDotsOfAName verifies the key grammar: a segment's own dots are written "\.", an entry key joins a table, an entry
// name and a field, and KeySegments reads a key back into its segments.
func TestKeysEscapeTheDotsOfAName(t *testing.T) {
	if got := SettingKey("api", "prod.eu", "client_id"); got != `api.prod\.eu.client_id` {
		t.Errorf("SettingKey() = %s", got)
	}
	if got := EntryKey("providers", "openai", "base_url"); got != "providers.openai.base_url" {
		t.Errorf("EntryKey() = %s", got)
	}
	if got := EntryKey("mcp.servers", "docs.internal", "oauth.client_id"); got != `mcp.servers.docs\.internal.oauth.client_id` {
		t.Errorf("EntryKey() of a dotted name = %s", got)
	}
	if got := KeySegments(`api.prod\.eu.client_id`); !slices.Equal(got, []string{"api", "prod.eu", "client_id"}) {
		t.Errorf("KeySegments() = %q", got)
	}
}

// TestSettingsAreSavedTogetherAndReadBack verifies, against a server in this process, that SaveSettings writes text that reads like a
// toggle as text, a list and a toggle in one write and hands back each setting as the server stores it, that SettingText reads the text
// back, that nil resets, and that a refused value saves nothing and comes back as a typed refusal.
func TestSettingsAreSavedTogetherAndReadBack(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c := clientOf(t, srv)
	saved, err := c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: speechconfig.Prompt, Value: "yes"},
		{Key: terminalconfig.ClientEnvPassthrough, Value: []string{"SAMPLE_A", "SAMPLE_B"}}, {Key: extensionsconfig.Debug, Value: true}}})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{speechconfig.Prompt: "yes", terminalconfig.ClientEnvPassthrough: []any{"SAMPLE_A", "SAMPLE_B"},
		extensionsconfig.Debug: true} {
		setting := saved.Of(key)
		if setting == nil {
			t.Errorf("the save read %s back = nil, want it", key)
			continue
		}
		if got, err := DecodeValue(setting.GetValue()); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("the save read %s back as %s, decoded (%#v, %v), want %#v", key, setting.GetValue(), got, err, want)
		}
	}
	if text, found, err := c.SettingText(ctx, speechconfig.Prompt, ""); err != nil || !found || text != "yes" {
		t.Errorf("SettingText() = (%q, %t, %v), want yes", text, found, err)
	}

	_, err = c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: extensionsconfig.Debug, Value: false},
		{Key: proxyconfig.Enabled, Value: true}}})
	refusal, ok := RefusalOf(err)
	if !ok || refusal.Code != connect.CodeFailedPrecondition || !refusal.Marked(DetailConfigConsent) || refusal.Message == "" {
		t.Errorf("a save that turns on a toggle without consent failed with %v (%+v), want the consent refusal", err, refusal)
	}
	if text, _, err := c.SettingText(ctx, extensionsconfig.Debug, ""); err != nil || text != "true" {
		t.Errorf("after a refused save %s = (%s, %v), want it unchanged", extensionsconfig.Debug, text, err)
	}

	if _, err := c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: speechconfig.Prompt, Value: nil}}}); err != nil {
		t.Fatal(err)
	}
	if text, _, err := c.SettingText(ctx, speechconfig.Prompt, ""); err != nil || text != "" {
		t.Errorf("after a reset SettingText() = (%q, %v), want the empty default", text, err)
	}
	if saved, err := c.SaveSettings(ctx, SettingsSave{}); err != nil || saved == nil || len(saved.Settings) != 0 {
		t.Errorf("SaveSettings() with no values = (%v, %v), want nothing written", saved, err)
	}
	_, err = c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: speechconfig.Prompt, Value: "\xff"}}})
	if _, sent := errors.AsType[*connect.Error](err); err == nil || sent {
		t.Errorf("SaveSettings() of text that is no UTF-8 = %v, want a refusal before anything is sent", err)
	}
}
