package doctor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func TestTargetsDefaultSOCKSPortAndSkipPortlessUnknownSchemes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	cfg := config.New(dir)
	providers := provider.New(cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	c := checks{providers: &providers.Registry}

	// Portless socks5h proxy must default to port 1080.
	if err := os.WriteFile(cfg.EnvPath(), []byte("HTTPS_PROXY=socks5h://proxy.example.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := c.targets(cfg)
	if len(got) != 1 || !got[0].proxy || got[0].host != "proxy.example.test" || got[0].port != "1080" {
		t.Fatalf("targets with socks5h proxy = %+v, want single proxy target on port 1080", got)
	}

	// Unknown proxy scheme without an explicit port is skipped instead of producing an empty port.
	if err := os.WriteFile(cfg.EnvPath(), []byte("HTTPS_PROXY=customproxy://proxy.example.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := c.targets(cfg); len(got) != 0 {
		t.Fatalf("targets with portless unknown proxy scheme = %+v, want empty", got)
	}
}
