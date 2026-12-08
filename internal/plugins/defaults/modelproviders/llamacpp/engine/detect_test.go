package engine_test

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
)

func TestOnPort(t *testing.T) {
	servers := []engine.Server{
		{Kind: engine.LlamaCpp, Port: 8080, Host: "gpu-box:8080"},
		{Kind: engine.LlamaCpp, Port: 8080},
	}
	if s, ok := engine.OnPort(servers, 8080); !ok || s.Host != "" {
		t.Fatalf("the port picks %+v, not the server of this computer", s)
	}
	if s, ok := engine.OnPort(servers[:1], 8080); !ok || s.Where() != "at gpu-box:8080" {
		t.Fatalf("the remote server is %+v, said %q", s, s.Where())
	}
}
