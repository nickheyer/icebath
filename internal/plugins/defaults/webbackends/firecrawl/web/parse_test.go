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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	firecrawlconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// settings returns the settings of a profile of the test with the Firecrawl section, the web settings that the calls read with private
// addresses allowed or not, and the values given set. The Firecrawl variables are blank, so the values decide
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

// hidden reports whether the text holds a line break or a Unicode TAG character
func hidden(text string) bool {
	return strings.Contains(text, "\n") || strings.ContainsFunc(text, func(r rune) bool { return r >= 0xE0000 && r <= 0xE007F })
}

// A refusal of Firecrawl Parse gives Firecrawl's own words the way a failed answer to the client's calls does: on one line, cut to 300
// characters and with every credential and hidden character masked, even when the words repeat the key of the call. A refusal without
// words gives its status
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
			t.Errorf("%d: the refusal reads %q, want %q", c.status, text, c.prefix+c.want)
		}
		if strings.Contains(text, "secretvalue") || strings.Contains(text, "synthetic0123456789") || hidden(text) {
			t.Errorf("%d: the refusal shows a credential or a hidden character: %q", c.status, text)
		}
	}
}

// A Parse call that could not be made names the address as the settings write it, never the address that a ${NAME} in it comes to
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
		t.Fatalf("a call that could not be made says %v", err)
	}
}

// Parse sends through the client of every call to Firecrawl: a redirect to another origin in a private network is refused, so the server
// there never gets the call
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
		t.Errorf("the redirect gave %q, %v after %d requests to the other origin", markdown, err, heard.Load())
	}
}
