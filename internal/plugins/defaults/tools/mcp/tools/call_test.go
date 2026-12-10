package tools

import "testing"

// TestMaskHidesSecretArgumentsOnly verifies that mask redacts credential fields and secret headers while preserving empty and non-secret values.
func TestMaskHidesSecretArgumentsOnly(t *testing.T) {
	got, ok := mask(map[string]any{"api_key": "sk-secret-123", "token": "abc", "query": "safe", "X-Goog-Api-Key": "k",
		"x-access-token": "t", "max_tokens": 5.0, "session_id": "s", "password": "", "nested": map[string]any{"clientSecret": "c"}}).(map[string]any)
	if !ok {
		t.Fatal("mask did not return a map")
	}
	for _, key := range []string{"api_key", "token", "X-Goog-Api-Key", "x-access-token"} {
		if got[key] != "***" {
			t.Errorf("%s argument = %v, want ***", key, got[key])
		}
	}
	if got["query"] != "safe" || got["max_tokens"] != 5.0 || got["session_id"] != "s" || got["password"] != "" {
		t.Errorf("non-secret argument was masked: %v", got)
	}
	if nested, _ := got["nested"].(map[string]any); nested == nil || nested["clientSecret"] != "***" {
		t.Errorf("nested credential = %v, want ***", got["nested"])
	}
}
