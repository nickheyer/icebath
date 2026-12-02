package gateway

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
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
	// With an address the posts are taken there, at the port picked when none was named
	address, err := link.Serve("127.0.0.1:0", "127.0.0.1:0", taking)
	if err != nil || address == "" || address == "127.0.0.1:0" {
		t.Fatalf("serving at a port of the computer's choice gave %q, %v", address, err)
	}
	response, err := http.Post("http://"+address+"/hook", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	said, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(said) != "taken" {
		t.Errorf("a post at the address was answered %q", said)
	}
	// With none nothing listens, which is no failure: the posts then arrive at the address of the HTTP API alone
	for _, none := range []string{"", "  "} {
		if address, err := link.Serve(none, none, taking); address != "" || err != nil {
			t.Errorf("serving at no address gave %q, %v", address, err)
		}
	}
	link.mu.Lock()
	servers := len(link.servers)
	link.mu.Unlock()
	if servers != 1 {
		t.Errorf("%d servers listen for the app, want the one with an address", servers)
	}
	// An address that can't be taken says what to do, naming the address as the settings write it and never as the variable it names
	_, err = link.Serve(address, "${ICEBATH_TEST_LISTEN}", taking)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_LISTEN}") || strings.Contains(err.Error(), address) {
		t.Errorf("an address something listens at already says %v", err)
	}
}
