package provider_test

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// TestModeForURL verifies API mode detection across known hosts, path suffixes, and spoofed lookalike URLs.
func TestModeForURL(t *testing.T) {
	for address, want := range map[string]provider.APIMode{
		"https://api.openai.com/v1":                        provider.ModeCodexResponses,
		"https://us.api.openai.com/v1":                     provider.ModeCodexResponses,
		"https://eu.api.openai.com/v1":                     provider.ModeCodexResponses,
		"api.openai.com/v1":                                provider.ModeCodexResponses,
		"https://API.OpenAI.com./v1":                       provider.ModeCodexResponses,
		"https://api.x.ai/v1":                              provider.ModeCodexResponses,
		"https://api.actual.inc/v1":                        provider.ModeChatCompletions,
		"https://api.anthropic.com":                        provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic":           provider.ModeAnthropicMessages,
		"https://gateway.example.test/Anthropic/v1/":       provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic;v=1":       provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic?x=1/":      provider.ModeAnthropicMessages,
		"https://api.kimi.com/coding/v1":                   provider.ModeAnthropicMessages,
		"https://generativelanguage.googleapis.com/v1":     provider.ModeGeminiNative,
		"https://api.anthropic.com.attacker.test/v1":       "",
		"https://api.openai.com.attacker.test/v1":          "",
		"https://proxy.example.test/api.anthropic.com/v1":  "",
		"https://proxy.example.test/api.openai.com/v1":     "",
		"https://gateway.example.test/anthropic-compat/v1": "",
		"https://gateway.example.test/anthropİc":           "",
		"https://api.kimi.com/v1":                          "",
		"https://other.example.test/coding":                "",
		"http://localhost:11434/v1":                        "",
		"":                                                 "",
	} {
		if got := provider.ModeForURL(address); got != want {
			t.Errorf("ModeForURL(%q) = %q, want %q", address, got, want)
		}
	}
}

// TestOfficialCodex verifies Codex backend URL detection against scheme, host, port, path case, and normalization edge cases.
func TestOfficialCodex(t *testing.T) {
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
		" https://chatgpt.com/backend-api/codex":              false,
		"": false,
	} {
		if got := provider.OfficialCodex(address); got != want {
			t.Errorf("OfficialCodex(%q) = %v, want %v", address, got, want)
		}
	}
}

// TestGeminiAddresses verifies native Gemini URL detection and base URL normalization.
func TestGeminiAddresses(t *testing.T) {
	for address, want := range map[string]bool{
		"https://generativelanguage.googleapis.com/v1beta":                              true,
		" https://generativelanguage.googleapis.com/v1beta/\x1c":                        true,
		"https://aiplatform.googleapis.com/v1beta1/publishers/google":                   true,
		"https://generativelanguage.googleapis.com/v1beta/openai/":                      false,
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi": false,
		"https://generatİvelanguage.googleapis.com/v1beta":                              false,
	} {
		if got := provider.NativeGemini(address); got != want {
			t.Errorf("NativeGemini(%q) = %v, want %v", address, got, want)
		}
	}
	for address, want := range map[string]string{
		"": "https://generativelanguage.googleapis.com/v1beta",
		"https://generativelanguage.googleapis.com/v1beta/OpenAI/":                      "https://generativelanguage.googleapis.com/v1beta",
		"https://proxy.example.test/gemini/openaı":                                      "https://proxy.example.test/gemini/v1beta",
		"http://localhost:4000/gemini":                                                  "http://localhost:4000/gemini/v1beta",
		"https://proxy.example.test/v١":                                                 "https://proxy.example.test/v١",
		"https://aiplatform.googleapis.com":                                             "https://aiplatform.googleapis.com/v1beta1/publishers/google",
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi": "https://aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
	} {
		if got := provider.GeminiBase(address); got != want {
			t.Errorf("GeminiBase(%q) = %q, want %q", address, got, want)
		}
	}
}
