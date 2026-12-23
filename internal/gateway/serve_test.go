package gateway

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

func TestAddressesAnAppIsPostedAt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := config.New(dir)
	platform := Platform{Name: "hookapp", Title: "Hook App"}
	gatewayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	link := Detached(t.Context(), cfg, platform, func(Message) {}, func(error) {}, func(string) {})
	taking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "taken") })
	// Start an HTTP listener on an ephemeral port when an address is provided.
	address, err := link.Serve("127.0.0.1:0", "127.0.0.1:0", taking)
	if err != nil || address == "" || address == "127.0.0.1:0" {
		t.Fatalf("Serve ephemeral port returned %q, %v", address, err)
	}
	response, err := http.Post("http://"+address+"/hook", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	said, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(said) != "taken" {
		t.Errorf("POST response = %q", said)
	}
	// Empty listen addresses are no-ops without error (webhooks use the HTTP API listener instead).
	for _, none := range []string{"", "  "} {
		if address, err := link.Serve(none, none, taking); address != "" || err != nil {
			t.Errorf("Serve(%q) returned %q, %v", none, address, err)
		}
	}
	link.mu.Lock()
	servers := len(link.servers)
	link.mu.Unlock()
	if servers != 1 {
		t.Errorf("servers count = %d, want 1", servers)
	}
	// Listen failures report the configured expression rather than the expanded value.
	_, err = link.Serve(address, "${ICEBATH_TEST_LISTEN}", taking)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_LISTEN}") || strings.Contains(err.Error(), address) {
		t.Errorf("bind conflict error = %v", err)
	}
}
