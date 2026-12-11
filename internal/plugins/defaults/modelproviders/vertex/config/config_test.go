package config

import "testing"

// TestAddresses verifies native address detection and the rewrite of Vertex AI addresses into their native base.
func TestAddresses(t *testing.T) {
	for address, want := range map[string]bool{
		"https://aiplatform.googleapis.com/v1beta1/publishers/google":                   true,
		"https://generativelanguage.googleapis.com/v1beta":                              true,
		"https://aiplatform.googleapis.com/v1beta1/openai/":                             false,
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi": false,
	} {
		if got := Native(address); got != want {
			t.Errorf("Native(%q) = %v, want %v", address, got, want)
		}
	}
	for address, want := range map[string]string{
		"https://aiplatform.googleapis.com":                                                          "https://aiplatform.googleapis.com/v1beta1/publishers/google",
		"https://aiplatform.googleapis.com/v1beta1/opena\u0131":                                      "https://aiplatform.googleapis.com/v1beta1/publishers/google",
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi":              "https://aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
		"https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google/": "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
	} {
		if got := Base(address); got != want {
			t.Errorf("Base(%q) = %q, want %q", address, got, want)
		}
	}
}
