package config

import "testing"

// TestAddresses verifies native Google URL detection and base URL normalization for AI Studio and Vertex AI.
func TestAddresses(t *testing.T) {
	for address, want := range map[string]bool{
		"https://generativelanguage.googleapis.com/v1beta":                                           true,
		" https://generativelanguage.googleapis.com/v1beta/\x1c":                                     true,
		"https://aiplatform.googleapis.com/v1beta1/publishers/google":                                true,
		"https://generativelanguage.googleapis.com/v1beta/openai/":                                   false,
		"https://aiplatform.googleapis.com/v1beta1/openai/":                                          false,
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi":              false,
		"https://generat\u0130velanguage.googleapis.com/v1beta":                                      false,
		"https://aiplatform.us.rep.googleapis.com/v1/projects/p/locations/us/publishers/google":      true,
		"https://aiplatform.eu.rep.googleapis.com/v1/projects/p/locations/eu/endpoints/openapi":      false,
		"https://europe-west4-aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google": true,
	} {
		if got := Native(address); got != want {
			t.Errorf("Native(%q) = %v, want %v", address, got, want)
		}
	}
	for address, want := range map[string]string{
		"": "https://generativelanguage.googleapis.com/v1beta",
		"https://generativelanguage.googleapis.com/v1beta/OpenAI/":                      "https://generativelanguage.googleapis.com/v1beta",
		"https://proxy.example.test/api/opena\u0131":                                    "https://proxy.example.test/api/v1beta",
		"http://localhost:4000/api":                                                     "http://localhost:4000/api/v1beta",
		"https://proxy.example.test/v\u0661":                                            "https://proxy.example.test/v\u0661",
		"https://aiplatform.googleapis.com":                                             "https://aiplatform.googleapis.com/v1beta1/publishers/google",
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi": "https://aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
		"https://aiplatform.eu.rep.googleapis.com":                                      "https://aiplatform.eu.rep.googleapis.com/v1beta1/publishers/google",
	} {
		if got := Base(address); got != want {
			t.Errorf("Base(%q) = %q, want %q", address, got, want)
		}
	}
	for address, want := range map[string]string{
		"https://aiplatform.googleapis.com":                                                          "https://aiplatform.googleapis.com/v1beta1/publishers/google",
		"https://aiplatform.googleapis.com/v1beta1/opena\u0131":                                      "https://aiplatform.googleapis.com/v1beta1/publishers/google",
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi":              "https://aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
		"https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google/": "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
		"https://aiplatform.us.rep.googleapis.com/v1beta1/projects/p/locations/us/endpoints/openapi": "https://aiplatform.us.rep.googleapis.com/v1beta1/projects/p/locations/us/publishers/google",
	} {
		if got := VertexBase(address); got != want {
			t.Errorf("VertexBase(%q) = %q, want %q", address, got, want)
		}
	}
}

// TestVertexHostsAreReadFromTheHost verifies that VertexDomain accepts the global, regional and multi-region Vertex AI hosts and no
// address that names one only in its path or under another domain, while VertexHosted also accepts an address naming it anywhere.
func TestVertexHostsAreReadFromTheHost(t *testing.T) {
	for address, want := range map[string]struct{ domain, hosted bool }{
		"https://aiplatform.googleapis.com/v1beta1/publishers/google":                           {true, true},
		"https://US-CENTRAL1-AIPLATFORM.googleapis.com./v1/projects/p/locations/l":              {true, true},
		"https://aiplatform.eu.rep.googleapis.com/v1/projects/p/locations/eu/endpoints/openapi": {true, true},
		"aiplatform.us.rep.googleapis.com":                                                      {true, true},
		"https://proxy.example.test/aiplatform.googleapis.com/v1":                               {false, true},
		"https://aiplatform.googleapis.com.example.test/v1":                                     {false, true},
		"https://evil-aiplatform.example.test/v1":                                               {false, false},
		"https://googleapis.com/aiplatform":                                                     {false, false},
		"https://generativelanguage.googleapis.com/v1beta":                                      {false, false},
		"": {false, false},
	} {
		if got := VertexDomain(address); got != want.domain {
			t.Errorf("VertexDomain(%q) = %v, want %v", address, got, want.domain)
		}
		if got := VertexHosted(address); got != want.hosted {
			t.Errorf("VertexHosted(%q) = %v, want %v", address, got, want.hosted)
		}
	}
}
