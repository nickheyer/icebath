package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	coretools "github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestAttachedBrowserFindingShowsNoKey verifies that attached browser findings mask query keys, path tokens, and passwords while preserving the host.
func TestAttachedBrowserFindingShowsNoKey(t *testing.T) {
	const token = "k1e2y3s4e5c6r7e8t9p0a1t2h3t4o5k6e7n8x9y0"
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	host := browser.New(cfg, nil)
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
	b := tools.Register(&coretools.Registry{}, &sessions.Registry{}, &profile.Registry{}, cfg, host, nil, nil, nil, nil)
	address := "wss://user-a:pass-secret-a@cloud.example/" + token + "/devtools/browser/x?apiKey=key-secret-a"
	b.Attach(context.Background(), cfg, address, address)
	found, err := checks{tools: b, browser: host}.place(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Status != doctor.Good {
		t.Fatalf("unexpected findings: %+v", found)
	}
	text := found[0].Text
	for _, secret := range []string{"key-secret-a", "pass-secret-a", token} {
		if strings.Contains(text, secret) {
			t.Errorf("finding leaked secret %s: %s", secret, text)
		}
	}
	if !strings.HasPrefix(text, "Using attached browser at wss://") || !strings.Contains(text, "cloud.example") {
		t.Errorf("unexpected finding text: %q", text)
	}
}
