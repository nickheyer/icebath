package config

import "testing"

// TestAddresses verifies native Gemini URL detection and base URL normalization.
func TestAddresses(t *testing.T) {
	for address, want := range map[string]bool{
		"https://generativelanguage.googleapis.com/v1beta":                              true,
		" https://generativelanguage.googleapis.com/v1beta/\x1c":                        true,
		"https://aiplatform.googleapis.com/v1beta1/publishers/google":                   true,
		"https://generativelanguage.googleapis.com/v1beta/openai/":                      false,
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi": false,
		"https://generat\u0130velanguage.googleapis.com/v1beta":                         false,
	} {
		if got := Native(address); got != want {
			t.Errorf("Native(%q) = %v, want %v", address, got, want)
		}
	}
	for address, want := range map[string]string{
		"": "https://generativelanguage.googleapis.com/v1beta",
		"https://generativelanguage.googleapis.com/v1beta/OpenAI/":                      "https://generativelanguage.googleapis.com/v1beta",
		"https://proxy.example.test/gemini/opena\u0131":                                 "https://proxy.example.test/gemini/v1beta",
		"http://localhost:4000/gemini":                                                  "http://localhost:4000/gemini/v1beta",
		"https://proxy.example.test/v\u0661":                                            "https://proxy.example.test/v\u0661",
		"https://aiplatform.googleapis.com":                                             "https://aiplatform.googleapis.com/v1beta1/publishers/google",
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi": "https://aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
	} {
		if got := Base(address); got != want {
			t.Errorf("Base(%q) = %q, want %q", address, got, want)
		}
	}
}
