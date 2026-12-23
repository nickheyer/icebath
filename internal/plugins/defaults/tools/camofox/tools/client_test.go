package tools

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	camofoxconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/camofox/config"
)

// TestTheAddressIsSaidAsWritten verifies that ${VAR} URL placeholders are expanded for requests
// and preserved in error messages.
func TestTheAddressIsSaidAsWritten(t *testing.T) {
	t.Setenv(camofoxconfig.URLEnv, "")
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: browserconfig.Key, Title: "Browser"}})
	camofoxconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	gone, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := gone.Addr().String()
	gone.Close()
	t.Setenv("ICEBATH_TEST_CAMOFOX", "http://"+at)
	if err := cfg.Set(camofoxconfig.URL, "${ICEBATH_TEST_CAMOFOX}/"); err != nil {
		t.Fatal(err)
	}
	s := &scope{ctx: context.Background(), cfg: cfg}
	if s.url() != "http://"+at || s.shownURL() != "${ICEBATH_TEST_CAMOFOX}" {
		t.Fatalf("url() = %q, shownURL() = %q", s.url(), s.shownURL())
	}
	_, err = s.send(http.MethodGet, s.url()+"/health", nil, nil, nil, 2, true)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_CAMOFOX}/health") || strings.Contains(err.Error(), at) {
		t.Fatalf("send() error = %v, want ${ICEBATH_TEST_CAMOFOX}/health without expanded host %s", err, at)
	}
}
