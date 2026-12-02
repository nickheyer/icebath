package web

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// The address of a backend a setting names by a reference is called at the address the variable names, and an error of the call says it
// as the settings write it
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
		t.Fatalf("no address comes to %s, shown as %s", used, shown)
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
		t.Fatalf("the address comes to %s, shown as %s", used, shown)
	}
	_, err = Send(context.Background(), cfg, Request{URL: used + "/search", Base: used, Shown: shown, Timeout: 5 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_BACKEND}/search") || strings.Contains(err.Error(), at) {
		t.Fatalf("a call that could not be made says %v", err)
	}
	failure := GetJSON(context.Background(), cfg, "Acme", "Acme at "+shown, Request{URL: used + "/search", Base: used, Shown: shown,
		Timeout: 5 * time.Second}, &struct{}{})
	if failure == nil || !strings.Contains(failure.Error, "${ICEBATH_TEST_BACKEND}") || strings.Contains(failure.Error, at) {
		t.Fatalf("a failed search says %+v", failure)
	}
}
