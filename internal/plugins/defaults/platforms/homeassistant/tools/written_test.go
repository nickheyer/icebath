package tools

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	homeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
)

// TestTheAddressIsSaidAsWritten verifies that env-referenced URLs are resolved for requests while errors preserve the written placeholder.
func TestTheAddressIsSaidAsWritten(t *testing.T) {
	t.Setenv("HASS_URL", "")
	t.Setenv("ICEBATH_TEST_HA", "homeassistant.local:8123")
	cfg := gatewaytest.Config(t, homeconfig.Register, map[string]any{homeconfig.URL: "${ICEBATH_TEST_HA}"})
	if _, err := settled(cfg); err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_HA}") ||
		strings.Contains(err.Error(), "homeassistant.local") {
		t.Fatalf("expected error preserving ${ICEBATH_TEST_HA}, got %v", err)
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
		t.Fatalf("expected base http://%s and shown ${ICEBATH_TEST_HA}, got %s and %s", at, h.base, h.shown)
	}
	err = h.call(context.Background(), http.MethodGet, "/api/states", 2*time.Second, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_HA}/api/states") || strings.Contains(err.Error(), at) {
		t.Fatalf("expected call error with ${ICEBATH_TEST_HA}/api/states, got %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, _, err := h.pull(ctx); err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_HA}") || strings.Contains(err.Error(), at) {
		t.Fatalf("expected WebSocket error with ${ICEBATH_TEST_HA}, got %v", err)
	}
}
