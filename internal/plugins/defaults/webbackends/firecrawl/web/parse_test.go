package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	firecrawlconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// settings builds a test config with Firecrawl registered, private URLs toggled, and environment overrides cleared.
func settings(t *testing.T, private bool, values map[string]any) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(firecrawlconfig.APIKeyEnv, "")
	t.Setenv(firecrawlconfig.APIURLEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web", Settings: []config.Setting{
		{Key: webconfig.PrivateURLs, Title: "Private addresses", Default: private},
		{Key: webconfig.FakeIPRanges, Title: "Fake IP ranges", Default: []string{}},
	}}})
	firecrawlconfig.Register(cfg)
	// The masker learns what this service's keys look like the way the kernel hands the declaration over.
	masks := redact.New()
	masks.Declaring(cfg.CredentialShapes)
	masks.Refresh()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for key, value := range values {
		if err := cfg.Set(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	return cfg
}

// hidden reports whether text contains newlines or Unicode TAG characters.
func hidden(text string) bool {
	return strings.Contains(text, "\n") || strings.ContainsFunc(text, func(r rune) bool { return r >= 0xE0000 && r <= 0xE007F })
}

// TestParseRefusalShowsAHead verifies that Firecrawl Parse errors sanitize credentials and hidden characters and fall back to HTTP status codes.
func TestParseRefusalShowsAHead(t *testing.T) {
	const secret = "fc-synthetic0123456789"
	words := refusedBody("Bearer " + secret)
	quoted, err := json.Marshal(words)
	if err != nil {
		t.Fatal(err)
	}
	refused := `{"success":false,"error":` + string(quoted) + `}`
	for _, c := range []struct {
		status             int
		body, prefix, want string
	}{
		{http.StatusPaymentRequired, refused, "Firecrawl Parse is out of credits: ", mcp.BodyHead(words)},
		{http.StatusOK, refused, "Firecrawl Parse: ", mcp.BodyHead(words)},
		{http.StatusServiceUnavailable, "<html>the server is down</html>", "Firecrawl Parse: ", "HTTP 503"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		t.Cleanup(server.Close)
		cfg := settings(t, false, map[string]any{firecrawlconfig.APIKey: secret, firecrawlconfig.APIURL: server.URL})
		_, err := parse(context.Background(), cfg, []byte("%PDF-1.7"), "scan.pdf")
		text := fmt.Sprint(err)
		head, ok := strings.CutPrefix(text, c.prefix)
		if err == nil || !ok || head != c.want || utf8.RuneCountInString(head) > 300 {
			t.Errorf("%d: refusal = %q, want %q", c.status, text, c.prefix+c.want)
		}
		if strings.Contains(text, "secretvalue") || strings.Contains(text, "synthetic0123456789") || hidden(text) {
			t.Errorf("%d: refusal leaks credential or hidden character: %q", c.status, text)
		}
	}
}

// TestParseFailureSaysTheAddressAsWritten verifies that Parse errors preserve ${VAR} placeholders without expanding them.
func TestParseFailureSaysTheAddressAsWritten(t *testing.T) {
	gone, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := gone.Addr().String()
	gone.Close()
	t.Setenv("ICEBATH_TEST_FIRECRAWL", "http://"+at)
	cfg := settings(t, false, map[string]any{firecrawlconfig.APIKey: "fc-synthetic0123456789",
		firecrawlconfig.APIURL: "${ICEBATH_TEST_FIRECRAWL}"})
	_, err = parse(context.Background(), cfg, []byte("%PDF-1.7"), "scan.pdf")
	if err == nil || !strings.HasPrefix(err.Error(), "Firecrawl Parse: ") || !strings.Contains(err.Error(), "${ICEBATH_TEST_FIRECRAWL}/v2/parse") ||
		strings.Contains(err.Error(), at) {
		t.Fatalf("expected unexpanded URL in error, got %v", err)
	}
}

// TestParseRedirectsPassTheWebChecks verifies that Parse blocks cross-origin redirects to private addresses.
func TestParseRedirectsPassTheWebChecks(t *testing.T) {
	heard := new(atomic.Int32)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		io.WriteString(w, `{"success":true,"data":{"markdown":"elsewhere"}}`)
	}))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(server.Close)
	cfg := settings(t, false, map[string]any{firecrawlconfig.APIKey: "fc-synthetic0123456789", firecrawlconfig.APIURL: server.URL})
	if markdown, err := parse(context.Background(), cfg, []byte("%PDF-1.7"), "scan.pdf"); err == nil || heard.Load() != 0 {
		t.Errorf("redirect returned (%q, %v) after %d requests to target", markdown, err, heard.Load())
	}
}
