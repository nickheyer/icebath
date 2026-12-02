package browser

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	firecrawlconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// A Firecrawl address the settings name by a reference is asked at the address the variable names, and an error says it as written
func TestTheAddressIsSaidAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(firecrawlconfig.APIKeyEnv, "")
	t.Setenv(firecrawlconfig.APIURLEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web"}})
	firecrawlconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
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
	t.Setenv("ICEBATH_TEST_FIRECRAWL", "http://"+at)
	for key, value := range map[string]string{firecrawlconfig.APIKey: "fc-test-key", firecrawlconfig.APIURL: "${ICEBATH_TEST_FIRECRAWL}"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if base(cfg) != "http://"+at || shownBase(cfg) != "${ICEBATH_TEST_FIRECRAWL}" {
		t.Fatalf("the address is %s, shown as %s", base(cfg), shownBase(cfg))
	}
	_, err = create(context.Background(), cfg, "task")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_FIRECRAWL}/v2/browser") || strings.Contains(err.Error(), at) {
		t.Fatalf("a browser that could not be made says %v", err)
	}
}
