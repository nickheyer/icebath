package tools

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	homeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
)

// Home Assistant at an address the settings name by a reference is called at the address the variable names, and every refusal and
// failure says the address as the settings write it
func TestTheAddressIsSaidAsWritten(t *testing.T) {
	t.Setenv("HASS_URL", "")
	t.Setenv("ICEBATH_TEST_HA", "homeassistant.local:8123")
	cfg := gatewaytest.Config(t, homeconfig.Register, map[string]any{homeconfig.URL: "${ICEBATH_TEST_HA}"})
	if _, err := settled(cfg); err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_HA}") ||
		strings.Contains(err.Error(), "homeassistant.local") {
		t.Fatalf("an address with no scheme says %v", err)
	}
	gone, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := gone.Addr().String()
	gone.Close()
	t.Setenv("ICEBATH_TEST_HA", "http://"+at)
	h, err := settled(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if h.base != "http://"+at || h.shown != "${ICEBATH_TEST_HA}" {
		t.Fatalf("Home Assistant is called at %s, said as %s", h.base, h.shown)
	}
	err = h.call(context.Background(), http.MethodGet, "/api/states", 2*time.Second, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_HA}/api/states") || strings.Contains(err.Error(), at) {
		t.Fatalf("a call that could not be made says %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, _, err := h.pull(ctx); err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_HA}") || strings.Contains(err.Error(), at) {
		t.Fatalf("a socket that could not be opened says %v", err)
	}
}
