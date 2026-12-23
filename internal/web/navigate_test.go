package web

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

func navConfig(t *testing.T, proxy string) *config.Config {
	t.Helper()
	t.Setenv(config.ManagedDirEnv, filepath.Join(t.TempDir(), "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "https_proxy", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY",
		"no_proxy", "REQUEST_METHOD"} {
		t.Setenv(name, "")
	}
	if proxy != "" {
		t.Setenv("HTTP_PROXY", proxy)
		t.Setenv("HTTPS_PROXY", proxy)
	}
	cfg := config.New(t.TempDir())
	webconfig.Register(cfg, func(*config.Config, string) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(webconfig.PrivateURLs, false); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestNavigationPolicy(t *testing.T) {
	orig := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = orig })
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("nxdomain")
		},
	}

	cases := []struct {
		name       string
		raw        string
		policy     Policy
		proxy      string
		blocklist  []string
		wantReason string
	}{
		{name: "about blank allowed", raw: "about:blank", policy: Policy{Remote: false}},
		{name: "about blank fragment allowed", raw: "about:blank#top", policy: Policy{Remote: true}},
		{name: "missing scheme refused", raw: "example.com/page", policy: Policy{Remote: true}, wantReason: "scheme"},
		{name: "file scheme refused", raw: "file:///etc/passwd", policy: Policy{Private: true}, wantReason: "scheme"},
		{name: "javascript scheme refused", raw: "javascript:alert(1)", policy: Policy{Private: true}, wantReason: "scheme"},
		{name: "missing host refused", raw: "https:///path", policy: Policy{Private: true}, wantReason: "empty_host"},
		{name: "metadata literal always refused", raw: "http://169.254.169.254/latest/meta-data/", policy: Policy{Private: true, Remote: true}, wantReason: "metadata"},
		{name: "metadata host always refused", raw: "http://metadata.google.internal/", policy: Policy{Private: true, Remote: true}, wantReason: "metadata"},
		{name: "localhost refused when private off", raw: "http://localhost:8080/", policy: Policy{Remote: true}, wantReason: "private"},
		{name: "internal suffix refused remotely", raw: "http://intranet.internal/", policy: Policy{Remote: true}, wantReason: "private"},
		{name: "local suffix refused locally", raw: "http://printer.local/", policy: Policy{Remote: false}, wantReason: "private"},
		{name: "lan suffix allowed when private on", raw: "http://router.lan/", policy: Policy{Private: true, Remote: false}},
		{name: "private IP refused remotely", raw: "http://10.0.0.5/admin", policy: Policy{Remote: true}, wantReason: "private"},
		{name: "private IP allowed when private on", raw: "http://10.0.0.5/admin", policy: Policy{Private: true, Remote: false}},
		{name: "public literal allowed", raw: "https://93.184.216.34/", policy: Policy{Remote: false}},
		{name: "unresolved public name allowed remotely", raw: "https://unresolvable.example.invalid/", policy: Policy{Remote: true}},
		{name: "unresolved public name refused locally without proxy", raw: "https://unresolvable.example.invalid/", policy: Policy{Remote: false}, wantReason: "private"},
		{name: "unresolved public name allowed locally with proxy", raw: "https://unresolvable.example.invalid/", policy: Policy{Remote: false}, proxy: "http://10.0.0.10:3128"},
		{name: "blocklisted host refused even when private on", raw: "https://blocked.example.invalid/page", policy: Policy{Private: true, Remote: false}, blocklist: []string{"blocked.example.invalid"}, wantReason: "blocklist"},
		{name: "blocklisted host refused remotely", raw: "https://blocked.example.invalid/page", policy: Policy{Remote: true}, blocklist: []string{"blocked.example.invalid"}, wantReason: "blocklist"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := navConfig(t, tc.proxy)
			if len(tc.blocklist) > 0 {
				if err := cfg.Set(webconfig.BlocklistEnabled, true); err != nil {
					t.Fatal(err)
				}
				if err := cfg.Set(webconfig.BlocklistDomains, tc.blocklist); err != nil {
					t.Fatal(err)
				}
			}
			got := Navigation(cfg, tc.raw, tc.policy)
			if tc.wantReason == "" {
				if got != nil {
					t.Fatalf("Navigation(%q, %+v) = %+v, want nil", tc.raw, tc.policy, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("Navigation(%q, %+v) = nil, want reason %q", tc.raw, tc.policy, tc.wantReason)
			}
			if got.Reason != tc.wantReason {
				t.Fatalf("Navigation(%q, %+v) reason = %q (%q), want %q", tc.raw, tc.policy, got.Reason, got.Message, tc.wantReason)
			}
			if tc.wantReason == "blocklist" && got.Block == nil {
				t.Fatalf("Navigation(%q) missing Block metadata", tc.raw)
			}
		})
	}
}
