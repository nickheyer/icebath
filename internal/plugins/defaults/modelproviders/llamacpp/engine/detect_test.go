package engine_test

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
)

// OLLAMA_HOST read by Ollama's own rules (envconfig.Host of github.com/ollama/ollama, fetched Dec 1, 2026), with an address that listens on
// every interface reached at this computer's loopback
func TestOllamaHost(t *testing.T) {
	cases := []struct{ value, want string }{
		{"127.0.0.1:11500", "http://127.0.0.1:11500"},
		{"0.0.0.0", "http://127.0.0.1:11434"},
		{"0.0.0.0:11434", "http://127.0.0.1:11434"},
		{"[::]:11434", "http://[::1]:11434"},
		{"gpu-box", "http://gpu-box:11434"},
		{"gpu-box:8080", "http://gpu-box:8080"},
		{"https://ollama.example.com", "https://ollama.example.com:443"},
		{"http://ollama.example.com", "http://ollama.example.com:80"},
		{"https://example.com:8443/ollama", "https://example.com:8443/ollama"},
		{"ollama.com", "https://ollama.com:443"},
		{"[fe80::1]", "http://[fe80::1]:11434"},
		{"localhost:99999", "http://localhost:11434"},
	}
	for _, c := range cases {
		got, ok := engine.OllamaHost(c.value)
		if !ok || got.String() != c.want {
			t.Errorf("%q: %v, %v; want %s", c.value, got, ok, c.want)
		}
	}
	if _, ok := engine.OllamaHost("  "); ok {
		t.Fatal("an unset OLLAMA_HOST names an address")
	}
	servers := []engine.Server{{Kind: engine.Ollama, Port: 11434, Host: "gpu-box:11434"}, {Kind: engine.LMStudio, Port: 11434}}
	if s, ok := engine.OnPort(servers, 11434); !ok || s.Host != "" {
		t.Fatalf("the port picks %+v, not the server of this computer", s)
	}
	if s, ok := engine.OnPort(servers[:1], 11434); !ok || s.Where() != "at gpu-box:11434" {
		t.Fatalf("the server OLLAMA_HOST names is %+v, said %q", s, s.Where())
	}
}
