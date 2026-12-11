package config

import "testing"

// TestIsCodexBackend verifies Codex backend URL detection against scheme, host, port, path case, and normalization edge cases.
func TestIsCodexBackend(t *testing.T) {
	for address, want := range map[string]bool{
		"https://chatgpt.com/backend-api/codex":               true,
		"https://chatgpt.com/backend-api/codex/":              true,
		"https://chatgpt.com/backend-api/codex/responses":     true,
		"HTTPS://ChatGPT.com/backend-api/codex":               true,
		"https://chatgpt.com:443/backend-api/codex":           true,
		"https://chatgpt.com:0443/backend-api/codex":          true,
		"https://chatgpt.com:/backend-api/codex":              true,
		"https://user@chatgpt.com/backend-api/codex":          true,
		"https://chatgpt.com/backend-api/codex;v=1":           true,
		"https://chatgpt.com/backend-api/codex?x=1#y":         true,
		" \x01https://chatgpt.com/backend-api/codex":          true,
		"https:/\t/chatgpt.com/backend-api/co\ndex":           true,
		"http://chatgpt.com/backend-api/codex":                false,
		"https://chatgpt.com:8443/backend-api/codex":          false,
		"https://chatgpt.com:99999/backend-api/codex":         false,
		"https://chatgpt.com:44a/backend-api/codex":           false,
		"https://chatgpt.com./backend-api/codex":              false,
		"https://chatgpt.com /backend-api/codex":              false,
		"https://chatgpt.com/Backend-API/codex":               false,
		"https://chatgpt.com/backend-api/%63odex":             false,
		"https://chatgpt.com/backend-api/codexx":              false,
		"https://chatgpt.com/backend-api/codex ":              false,
		"https://proxy.example.test/backend-api/codex":        false,
		"https://chatgpt.com.attacker.test/backend-api/codex": false,
		"https://[x]@chatgpt.com/backend-api/codex":           false,
		"chatgpt.com/backend-api/codex":                       false,
		"\u00a0https://chatgpt.com/backend-api/codex":         false,
		"": false,
	} {
		if got := IsCodexBackend(address); got != want {
			t.Errorf("IsCodexBackend(%q) = %v, want %v", address, got, want)
		}
	}
}
