package tools

import "testing"

// An approval masks the value of an argument the redaction policy calls a credential or that names a secret header, and shows every
// other, an empty one and a nested one included
func TestMaskHidesSecretArgumentsOnly(t *testing.T) {
	got, ok := mask(map[string]any{"api_key": "sk-secret-123", "token": "abc", "query": "safe", "X-Goog-Api-Key": "k",
		"x-access-token": "t", "max_tokens": 5.0, "session_id": "s", "password": "", "nested": map[string]any{"clientSecret": "c"}}).(map[string]any)
	if !ok {
		t.Fatal("mask gave no map")
	}
	for _, key := range []string{"api_key", "token", "X-Goog-Api-Key", "x-access-token"} {
		if got[key] != "***" {
			t.Errorf("the %s argument showed as %v", key, got[key])
		}
	}
	if got["query"] != "safe" || got["max_tokens"] != 5.0 || got["session_id"] != "s" || got["password"] != "" {
		t.Errorf("an argument that holds no credential was masked: %v", got)
	}
	if nested, _ := got["nested"].(map[string]any); nested == nil || nested["clientSecret"] != "***" {
		t.Errorf("a nested credential showed as %v", got["nested"])
	}
}
