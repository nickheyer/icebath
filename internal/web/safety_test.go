package web

import (
	"errors"
	"net/http"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// behind returns a profile with private addresses refused and HTTP_PROXY set to proxy, or every proxy variable cleared when proxy is "".
func behind(t *testing.T, proxy string) *config.Config {
	t.Helper()
	t.Setenv(config.ManagedDirEnv, filepath.Join(t.TempDir(), "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "https_proxy", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY",
		"no_proxy", "REQUEST_METHOD"} {
		t.Setenv(name, "")
	}
	t.Setenv("HTTP_PROXY", proxy)
	cfg := profile(t)
	if err := cfg.Set(webconfig.PrivateURLs, false); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestLiteralReadsEveryIPv4Spelling verifies that hosts written in the decimal, octal, hexadecimal and shortened IPv4 forms that
// inet_aton accepts are read as the address they dial, and that names stay names.
func TestLiteralReadsEveryIPv4Spelling(t *testing.T) {
	for host, want := range map[string]string{
		"2852039166":          "169.254.169.254",
		"0xa9fea9fe":          "169.254.169.254",
		"0251.0376.0251.0376": "169.254.169.254",
		"169.254.43518":       "169.254.169.254",
		"0x7f.1":              "127.0.0.1",
		"10.8":                "10.0.0.8",
		"[::1]":               "::1",
	} {
		ip, ok := literal(host)
		if !ok || ip != netip.MustParseAddr(want) {
			t.Errorf("literal(%q) = %v, %v, want %s", host, ip, ok, want)
		}
	}
	for _, host := range []string{"example.com", "cafe", "1.2.3.4.5", "0x1.0x2.0x3.256"} {
		if ip, ok := literal(host); ok {
			t.Errorf("literal(%q) = %v, want a name", host, ip)
		}
	}
}

// TestSafeDirectRefusesHiddenTargets verifies that SafeDirect refuses metadata names, other IPv4 spellings of metadata and private
// addresses, userinfo and private ranges whether or not a proxy is configured, and passes a name that does not resolve.
func TestSafeDirectRefusesHiddenTargets(t *testing.T) {
	for _, proxy := range []string{"", "http://proxy.example.test:3128"} {
		cfg := behind(t, proxy)
		for _, raw := range []string{"http://metadata.google.internal/", "http://2852039166/", "http://0xa9fea9fe/hook",
			"http://0x7f.1:9/hook", "http://user:secret@site.example.test/hook", "http://10.0.0.8/hook", "http://[fd00::8]/hook",
			"http://100.64.0.1/hook", "ftp://site.example.test/hook"} {
			if SafeDirect(cfg, raw) {
				t.Errorf("proxy %q: SafeDirect(%q) = true, want false", proxy, raw)
			}
		}
		if !SafeDirect(cfg, "https://site.example.test/hook") {
			t.Errorf("proxy %q: SafeDirect refused a name that Direct judges when it connects", proxy)
		}
	}
}

// TestClientJudgesWhatTheProxyCarries verifies that Client refuses to hand a metadata or private target to a configured proxy, while a
// name the proxy resolves still goes through it, and that Direct never uses the proxy.
func TestClientJudgesWhatTheProxyCarries(t *testing.T) {
	cfg := behind(t, "http://10.0.0.10:3128")
	transport := Client(cfg, 10*time.Second, false).Transport.(*http.Transport)
	for _, raw := range []string{"http://169.254.169.254/latest", "http://2852039166/latest", "http://metadata.google.internal/",
		"http://10.0.0.8/hook", "http://0x7f.1/hook"} {
		request, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		via, err := transport.Proxy(request)
		if _, blocked := errors.AsType[*BlockedError](err); !blocked || via != nil {
			t.Errorf("Proxy(%s) = %v, %v, want BlockedError", raw, via, err)
		}
	}
	request, err := http.NewRequest(http.MethodGet, "http://site.example.test/page", nil)
	if err != nil {
		t.Fatal(err)
	}
	if via, err := transport.Proxy(request); err != nil || via == nil || via.Host != "10.0.0.10:3128" {
		t.Errorf("Proxy(site.example.test) = %v, %v, want the configured proxy", via, err)
	}
	if err := cfg.Set(webconfig.PrivateURLs, true); err != nil {
		t.Fatal(err)
	}
	private, _ := http.NewRequest(http.MethodGet, "http://10.0.0.8/hook", nil)
	if via, err := transport.Proxy(private); err != nil || via == nil {
		t.Errorf("Proxy(10.0.0.8) with private addresses allowed = %v, %v, want the configured proxy", via, err)
	}
	metadata, _ := http.NewRequest(http.MethodGet, "http://2852039166/latest", nil)
	if _, err := transport.Proxy(metadata); err == nil {
		t.Error("Proxy(2852039166) with private addresses allowed reached the proxy, want BlockedError")
	}
	if direct := Direct(cfg, 0, false).Transport.(*http.Transport); direct.Proxy != nil {
		t.Error("Direct client has a proxy selector, want none")
	}
}
