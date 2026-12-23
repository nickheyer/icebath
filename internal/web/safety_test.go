package web

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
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

// TestJudgeRemoteRefusesHiddenTargets verifies that Judge with Remote refuses metadata names, other IPv4 spellings of metadata and
// private addresses, userinfo and private ranges whether or not a proxy is configured, and passes a name that does not resolve.
func TestJudgeRemoteRefusesHiddenTargets(t *testing.T) {
	for _, proxy := range []string{"", "http://proxy.example.test:3128"} {
		cfg := behind(t, proxy)
		policy := Policy{Private: WebPolicy(cfg).Private, Remote: true}
		for _, raw := range []string{"http://metadata.google.internal/", "http://2852039166/", "http://0xa9fea9fe/hook",
			"http://0x7f.1:9/hook", "http://user:secret@site.example.test/hook", "http://10.0.0.8/hook", "http://[fd00::8]/hook",
			"http://100.64.0.1/hook", "ftp://site.example.test/hook"} {
			if Judge(cfg, raw, policy) == nil {
				t.Errorf("proxy %q: Judge(%q, remote) = nil, want refusal", proxy, raw)
			}
		}
		if refused := Judge(cfg, "https://site.example.test/hook", policy); refused != nil {
			t.Errorf("proxy %q: Judge refused an unresolvable remote name: %+v", proxy, refused)
		}
	}
}

func TestJudgeReasonsAndRemotePolicy(t *testing.T) {
	cfg := behind(t, "")
	cases := []struct {
		name, raw string
	}{
		{"scheme", "ftp://example.com/file"},
		{"userinfo", "http://user:pass@93.184.216.34/"},
		{"metadata_host", "http://metadata.google.internal/latest"},
		{"private_ip", "http://10.0.0.1/"},
	}
	seen := map[string]string{}
	for _, c := range cases {
		refused := Judge(cfg, c.raw, Policy{})
		if refused == nil || refused.Reason == "" || refused.Message == "" {
			t.Fatalf("%s: Judge(%q) = %+v, want non-empty Refusal", c.name, c.raw, refused)
		}
		if prev, dup := seen[refused.Reason]; dup {
			t.Errorf("%s and %s produced the same reason %q", prev, c.name, refused.Reason)
		}
		seen[refused.Reason] = c.name
	}
	if Judge(cfg, "https://unresolvable.invalid/path", Policy{Remote: true}) != nil {
		t.Error("Judge with Remote=true refused an unresolvable name, want nil")
	}
	if Judge(cfg, "https://unresolvable.invalid/path", Policy{Remote: false}) == nil {
		t.Error("Judge with Remote=false and no proxy allowed an unresolvable name, want refusal")
	}
}

func TestGuardedPrivatePolicyAllowsPrivateAndBlocksMetadata(t *testing.T) {
	cfg := behind(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	client := Guarded(cfg, 5*time.Second, false, Policy{Private: true})
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("Guarded(Private=true) refused loopback server: %v", err)
	}
	resp.Body.Close()

	ips, err := connectIPs(context.Background(), cfg, "10.0.0.1", "http", true)
	if err != nil || len(ips) != 1 || ips[0] != "10.0.0.1" {
		t.Fatalf("connectIPs(10.0.0.1, Private=true) = %v, %v, want [10.0.0.1]", ips, err)
	}
	if _, err := client.Get("http://169.254.169.254/latest/meta-data/"); err == nil {
		t.Fatal("Guarded(Private=true) reached metadata IP, want BlockedError")
	} else if _, blocked := errors.AsType[*BlockedError](err); !blocked {
		t.Fatalf("Guarded(Private=true) metadata error = %T (%v), want *BlockedError", err, err)
	}
}

func TestRefusalSiteLocalAndWrappedIPv6(t *testing.T) {
	cfg := behind(t, "")
	for _, c := range []struct {
		raw          string
		allowPrivate bool
		want         string
	}{
		{"fec0::1", false, "private/internal address"},
		{"::a00:1", false, "private/internal address"},
		{"64:ff9b:1::a00:1", false, "private/internal address"},
		{"::a9fe:a9fe", true, "cloud metadata address"},
		{"64:ff9b:1::a9fe:a9fe", true, "cloud metadata address"},
	} {
		got := refusal(cfg, netip.MustParseAddr(c.raw), c.allowPrivate)
		if got != c.want {
			t.Errorf("refusal(%s, allowPrivate=%v) = %q, want %q", c.raw, c.allowPrivate, got, c.want)
		}
	}
}

// TestExcludeCoversOuterMinusInner verifies that exclude returns the fewest disjoint prefixes, largest first, covering exactly the
// addresses of outer outside inner, and handles prefixes that do not nest.
func TestExcludeCoversOuterMinusInner(t *testing.T) {
	for _, c := range []struct {
		outer, inner string
		in, out      []string
	}{
		{"64:ff9b:1::/48", "64:ff9b:1::/96", []string{"64:ff9b:1:1::808:808", "64:ff9b:1:8000::", "64:ff9b:1:0:0:1::", "64:ff9b:1:ffff:ffff:ffff:ffff:ffff"},
			[]string{"64:ff9b:1::", "64:ff9b:1::808:808", "64:ff9b:1::ffff:ffff", "64:ff9b:2::", "64:ff9b::808:808"}},
		{"10.0.0.0/8", "10.1.2.0/24", []string{"10.0.0.0", "10.1.3.0", "10.1.1.255", "10.255.255.255", "10.128.0.0"},
			[]string{"10.1.2.0", "10.1.2.255", "11.0.0.0", "9.255.255.255"}},
		{"192.0.0.8/31", "192.0.0.9/32", []string{"192.0.0.8"}, []string{"192.0.0.9", "192.0.0.10"}},
	} {
		outer, inner := netip.MustParsePrefix(c.outer), netip.MustParsePrefix(c.inner)
		got := exclude(outer, inner)
		if len(got) != inner.Bits()-outer.Bits() {
			t.Errorf("exclude(%s, %s) returned %d prefixes, want %d", outer, inner, len(got), inner.Bits()-outer.Bits())
		}
		for i, p := range got {
			if p != p.Masked() || p.Overlaps(inner) || !outer.Contains(p.Addr()) || p.Bits() != outer.Bits()+i+1 {
				t.Errorf("exclude(%s, %s)[%d] = %s, want the masked sibling block of length %d outside the inner block", outer, inner, i, p, outer.Bits()+i+1)
			}
			for _, q := range got[i+1:] {
				if p.Overlaps(q) {
					t.Errorf("exclude(%s, %s) returned overlapping %s and %s", outer, inner, p, q)
				}
			}
		}
		covered := func(raw string) bool {
			return within(netip.MustParseAddr(raw), got)
		}
		for _, raw := range c.in {
			if !covered(raw) {
				t.Errorf("exclude(%s, %s) misses %s", outer, inner, raw)
			}
		}
		for _, raw := range c.out {
			if covered(raw) {
				t.Errorf("exclude(%s, %s) covers %s", outer, inner, raw)
			}
		}
	}
	outer := netip.MustParsePrefix("64:ff9b:1::/48")
	for inner, want := range map[string][]netip.Prefix{
		"64:ff9b:1::/48":  nil,
		"64:ff9b::/32":    nil,
		"64:ff9b:2::/48":  {outer},
		"10.0.0.0/8":      {outer},
		"64:ff9b:1::1/48": nil,
	} {
		if got := exclude(outer, netip.MustParsePrefix(inner)); !slices.Equal(got, want) {
			t.Errorf("exclude(%s, %s) = %v, want %v", outer, inner, got, want)
		}
	}
}

// TestUnroutableMatchesTheAddressGuard verifies that the prefixes Unroutable lists, with unroutable IPv4 blocks embedded into local
// NAT64 through Embedded, refuse exactly the addresses the address guard refuses.
func TestUnroutableMatchesTheAddressGuard(t *testing.T) {
	listed := append(Unroutable(), Embedded(netip.MustParsePrefix("64:ff9b:1::/96"))...)
	for _, p := range Unroutable() {
		if p.Overlaps(localNat64()) {
			t.Errorf("Unroutable lists %s, which overlaps 64:ff9b:1::/96 and would refuse public IPv4 addresses behind local NAT64", p)
		}
	}
	samples := []string{"8.8.8.8", "1.1.1.1", "10.0.0.1", "100.64.0.1", "100.128.0.1", "127.0.0.1", "169.254.169.254", "172.16.0.1",
		"172.32.0.1", "192.0.0.0", "192.0.0.7", "192.0.0.8", "192.0.0.9", "192.0.0.10", "192.0.0.11", "192.0.0.170", "192.0.0.255",
		"192.0.1.0", "192.0.2.1", "192.88.99.1", "192.88.99.2", "192.168.1.1", "198.18.0.1", "198.20.0.1", "198.51.100.1", "203.0.113.1",
		"224.0.0.1", "240.0.0.1", "255.255.255.255", "::1", "fc00::1", "fe80::1", "fec0::1", "2001:db8::1", "2002::1", "ff02::1",
		"64:ff9b:1::808:808", "64:ff9b:1::a00:1", "64:ff9b:1::c000:9", "64:ff9b:1::c000:b", "64:ff9b:1:1::808:808", "64:ff9b:1:8000::",
		"64:ff9b:1:0:0:1::", "2606:4700::1111"}
	for _, raw := range samples {
		ip := netip.MustParseAddr(raw)
		if got, want := within(ip, listed), blockedIP(ip); got != want {
			t.Errorf("Unroutable covers %s = %v, but the address guard refuses it = %v", raw, got, want)
		}
	}
}

func TestProxyWireVerdict(t *testing.T) {
	for _, c := range []struct {
		wire string
		want int
	}{
		{"CONNECT host:443 HTTP/1.1\r\n", 1},
		{"CONNECT ", 0},
		{"GET http://x/ HTTP/1.1\r\n", 1},
		{"GET https://x/ HTTP/1.1\r\n", 1},
		{"GET htt", 0},
		{"GET / HTTP/1.1\r\n", -1},
		{"OPTIONS * HTTP/1.1\r\n", -1},
		{" GET http://x/", -1},
		{strings.Repeat("A", 32), -1},
	} {
		if got := proxyWireVerdict([]byte(c.wire)); got != c.want {
			t.Errorf("proxyWireVerdict(%q) = %d, want %d", c.wire, got, c.want)
		}
	}
}

func TestDirectRequestSkipsProxyHookDNSAndBlocksExemptedProxyAddress(t *testing.T) {
	t.Run("no_proxy_to_proxy_address", func(t *testing.T) {
		cfg := behind(t, "http://10.0.0.10:3128")
		t.Setenv("NO_PROXY", "10.0.0.10")
		client := Client(cfg, 5*time.Second, false)
		transport := client.Transport.(*http.Transport)
		proxiedReq, _ := http.NewRequest(http.MethodGet, "http://site.example.test/page", nil)
		if via, err := transport.Proxy(proxiedReq); err != nil || via == nil {
			t.Fatalf("Proxy(site.example.test) = %v, %v, want configured proxy", via, err)
		}
		if _, err := client.Get("http://10.0.0.10:3128/admin"); err == nil {
			t.Fatal("Get(proxy address under NO_PROXY) succeeded, want BlockedError")
		} else if _, blocked := errors.AsType[*BlockedError](err); !blocked {
			t.Fatalf("Get(proxy address under NO_PROXY) err = %T (%v), want *BlockedError", err, err)
		}
	})
	t.Run("no_proxy_to_proxy_address_before_any_proxied_request", func(t *testing.T) {
		cfg := behind(t, "http://10.0.0.10:3128")
		t.Setenv("NO_PROXY", "10.0.0.10")
		transport := Client(cfg, 5*time.Second, false).Transport.(*http.Transport)
		direct, _ := http.NewRequest(http.MethodGet, "http://10.0.0.10:3128/admin", nil)
		if via, err := transport.Proxy(direct); err == nil {
			t.Fatalf("Proxy(proxy address under NO_PROXY) = %v, nil before any proxied request, want BlockedError", via)
		} else if _, blocked := errors.AsType[*BlockedError](err); !blocked {
			t.Fatalf("Proxy(proxy address under NO_PROXY) err = %T (%v), want *BlockedError", err, err)
		}
	})
	t.Run("direct_skips_resolver_in_proxy_hook", func(t *testing.T) {
		orig := net.DefaultResolver
		t.Cleanup(func() { net.DefaultResolver = orig })
		var lookups atomic.Int32
		net.DefaultResolver = &net.Resolver{
			PreferGo: true,
			Dial: func(context.Context, string, string) (net.Conn, error) {
				lookups.Add(1)
				return nil, errors.New("resolver disabled in test")
			},
		}
		cfg := behind(t, "")
		transport := Client(cfg, 5*time.Second, false).Transport.(*http.Transport)
		req, _ := http.NewRequest(http.MethodGet, "https://public.example.test/page", nil)
		if via, err := transport.Proxy(req); err != nil || via != nil {
			t.Fatalf("Proxy(public.example.test) = %v, %v, want nil, nil", via, err)
		}
		if n := lookups.Load(); n != 0 {
			t.Fatalf("Proxy hook ran %d DNS lookups for a direct request, want 0", n)
		}
	})
}

// TestProxyDialIsExemptFromTheStartAndCarriesOnlyProxyTraffic verifies that a configured proxy address is dialed without address
// checks before any request went through it, that a plain HTTP proxy socket refuses a direct request while one also serving as an
// HTTPS proxy lets a TLS handshake through, and that a client without a proxy judges the same address like any target.
func TestProxyDialIsExemptFromTheStartAndCarriesOnlyProxyTraffic(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(io.Discard, conn)
				conn.Close()
			}()
		}
	}()
	address := listener.Addr().String()
	dialed := func(t *testing.T, client *http.Client) *proxyOnlyConn {
		t.Helper()
		conn, err := client.Transport.(*http.Transport).DialContext(context.Background(), "tcp", address)
		if err != nil {
			t.Fatalf("DialContext(%s) = %v, want the exempt proxy socket", address, err)
		}
		t.Cleanup(func() { conn.Close() })
		only, ok := conn.(*proxyOnlyConn)
		if !ok {
			t.Fatalf("DialContext(%s) = %T, want *proxyOnlyConn", address, conn)
		}
		return only
	}

	cfg := behind(t, "http://"+address)
	plain := dialed(t, Client(cfg, 5*time.Second, false))
	if _, err := plain.Write([]byte("GET /admin HTTP/1.1\r\n")); err == nil {
		t.Fatal("plain proxy socket carried a direct request, want BlockedError")
	} else if _, blocked := errors.AsType[*BlockedError](err); !blocked {
		t.Fatalf("plain proxy socket direct request err = %T (%v), want *BlockedError", err, err)
	}
	if _, err := dialed(t, Client(cfg, 5*time.Second, false)).Write([]byte{tlsHandshake, 3, 1}); err == nil {
		t.Fatal("plain proxy socket carried a TLS handshake, want BlockedError")
	}

	t.Setenv("HTTPS_PROXY", "https://"+address)
	both := dialed(t, Client(cfg, 5*time.Second, false))
	if !both.secure {
		t.Fatal("proxy socket for an address serving http and https proxies does not let TLS through")
	}
	if n, err := both.Write([]byte{tlsHandshake, 3, 1}); err != nil || n != 3 {
		t.Fatalf("TLS handshake through an address also serving an HTTPS proxy = %d, %v, want 3, nil", n, err)
	}

	if _, err := Direct(cfg, 5*time.Second, false).Transport.(*http.Transport).DialContext(context.Background(), "tcp", address); err == nil {
		t.Fatal("Direct dialed the loopback proxy address with private addresses refused, want BlockedError")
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
