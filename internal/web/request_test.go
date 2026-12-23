package web

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// TestAnAddressIsSaidAsWritten verifies that env-var URL settings dial the expanded address while errors display the unexpanded variable.
func TestAnAddressIsSaidAsWritten(t *testing.T) {
	const key = webconfig.Key + ".test_address"
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web search", Settings: []config.Setting{
		{Key: key, Title: "Address", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if used, shown := Address(cfg, key, "https://fallback.test"); used != "https://fallback.test" || shown != used {
		t.Fatalf("fallback Address() = (%s, %s), want (https://fallback.test, https://fallback.test)", used, shown)
	}
	gone, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := gone.Addr().String()
	gone.Close()
	t.Setenv("ICEBATH_TEST_BACKEND", "http://"+at)
	if err := cfg.Set(key, "${ICEBATH_TEST_BACKEND}/"); err != nil {
		t.Fatal(err)
	}
	used, shown := Address(cfg, key, "https://fallback.test")
	if used != "http://"+at || shown != "${ICEBATH_TEST_BACKEND}" {
		t.Fatalf("Address() = (%s, %s), want (http://%s, ${ICEBATH_TEST_BACKEND})", used, shown, at)
	}
	_, err = Send(context.Background(), cfg, Request{URL: used + "/search", Base: used, Shown: shown, Timeout: 5 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_BACKEND}/search") || strings.Contains(err.Error(), at) {
		t.Fatalf("Send error = %v, want ${ICEBATH_TEST_BACKEND}/search without %s", err, at)
	}
	failure := GetJSON(context.Background(), cfg, "Acme", "Acme at "+shown, Request{URL: used + "/search", Base: used, Shown: shown,
		Timeout: 5 * time.Second}, &struct{}{})
	if failure == nil || !strings.Contains(failure.Error, "${ICEBATH_TEST_BACKEND}") || strings.Contains(failure.Error, at) {
		t.Fatalf("GetJSON failure = %+v, want ${ICEBATH_TEST_BACKEND} without %s", failure, at)
	}
}
