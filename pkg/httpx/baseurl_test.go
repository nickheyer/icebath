package httpx_test

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// TestSameBaseOrigin verifies that credentials match only when scheme, host, and effective port all match.
func TestSameBaseOrigin(t *testing.T) {
	cases := []struct {
		from, to string
		same     bool
	}{
		{"https://api.example.com/v1", "http://api.example.com/v1", false},
		{"https://api.example.com/v1", "https://api.example.com:8443/v1", false},
		{"https://api.example.com/v1", "http://api.example.com:8080/v1", false},
		{"https://api.example.com/v1", "https://other.example.com/v1", false},
		{"https://api.example.com/v1", "https://api.example.com/v1", true},
		{"http://127.0.0.1:11434/v1", "http://127.0.0.1:11434/v1", true},
		{"http://localhost:8080/v1", "http://localhost:8080/v1", true},
		{"https://api.example.com:443/v1", "https://api.example.com/v1", true},
		{"https://API.Example.com./v1", "https://api.example.com/v2/models", true},
		{"localhost:11434/v1", "localhost:11434/v1", true},
		{"127.0.0.1:11434/v1", "127.0.0.1:11434/api", true},
		{"http://localhost:11434/v1", "localhost:11434/v1", false},
		{"http://localhost:11434/v1", "http://127.0.0.1:11434/v1", false},
		{"", "", false},
		{"https://api.example.com:99999/v1", "https://api.example.com:99999/v1", false},
		{"http://api.example.com:abc/v1", "http://api.example.com:abc/v1", false},
		{"https://[::1/v1", "https://[::1/v1", false},
	}
	for _, c := range cases {
		if got := httpx.SameBaseOrigin(c.from, c.to); got != c.same {
			t.Errorf("SameBaseOrigin(%q, %q) = %v, want %v", c.from, c.to, got, c.same)
		}
	}
}

// TestBaseOrigin verifies scheme, host, and effective port parsing and zero-Origin fallbacks.
func TestBaseOrigin(t *testing.T) {
	cases := []struct {
		base string
		want httpx.Origin
	}{
		{"https://h/v1", httpx.Origin{Scheme: "https", Host: "h", Port: 443}},
		{"https://h:443/v1", httpx.Origin{Scheme: "https", Host: "h", Port: 443}},
		{"http://h/v1", httpx.Origin{Scheme: "http", Host: "h", Port: 80}},
		{"https://h:8443/v1", httpx.Origin{Scheme: "https", Host: "h", Port: 8443}},
		{"https://H./v1", httpx.Origin{Scheme: "https", Host: "h", Port: 443}},
		{"HTTPS://h/v1", httpx.Origin{Scheme: "https", Host: "h", Port: 443}},
		{"ftp://h/v1", httpx.Origin{Scheme: "ftp", Host: "h"}},
		{"localhost:11434/v1", httpx.Origin{Host: "localhost", Port: 11434}},
		{"127.0.0.1:11434", httpx.Origin{Host: "127.0.0.1", Port: 11434}},
		{"http://h:0/", httpx.Origin{Scheme: "http", Host: "h"}},
		{"http://h:0080/", httpx.Origin{Scheme: "http", Host: "h", Port: 80}},
		{"https://h:65535/", httpx.Origin{Scheme: "https", Host: "h", Port: 65535}},
		{"https://h:/v1", httpx.Origin{Scheme: "https", Host: "h", Port: 443}},
		{"https://user:secret@h:8443/v1", httpx.Origin{Scheme: "https", Host: "h", Port: 8443}},
		{"https://[::1]:8080/v1", httpx.Origin{Scheme: "https", Host: "::1", Port: 8080}},
		{"http://[FE80::1%25EN0]/v1", httpx.Origin{Scheme: "http", Host: "fe80::1%25en0", Port: 80}},
		{"  https://h/v1\n", httpx.Origin{Scheme: "https", Host: "h", Port: 443}},
		{"\x1chttps://h/v1\x1f", httpx.Origin{Scheme: "https", Host: "h", Port: 443}},
		{"\x01https://h/v1", httpx.Origin{Scheme: "https", Host: "h", Port: 443}},
		{"", httpx.Origin{}},
		{"https://h:99999/v1", httpx.Origin{}},
		{"https://h:65536/", httpx.Origin{}},
		{"http://h:abc/v1", httpx.Origin{}},
		{"h:80:90", httpx.Origin{}},
		{"https://h:+80/", httpx.Origin{}},
		{"https://h:\uff18\uff10/", httpx.Origin{}},
		{"https:///v1", httpx.Origin{}},
	}
	for _, c := range cases {
		if got := httpx.BaseOrigin(c.base); got != c.want {
			t.Errorf("BaseOrigin(%q) = %+v, want %+v", c.base, got, c.want)
		}
	}
}

// TestBaseHost verifies host extraction for bare and full base URLs, including Python urlparse edge cases.
func TestBaseHost(t *testing.T) {
	cases := []struct {
		base, want string
	}{
		{"", ""},
		{"   ", ""},
		{"api.example.com", "api.example.com"},
		{"api.example.com/v1", "api.example.com"},
		{"https://api.example.com./v1", "api.example.com"},
		{"https://api.example.com.example/v1", "api.example.com.example"},
		{"https://api.example.com:443/v1", "api.example.com"},
		{"http://localhost:11434/v1", "localhost"},
		{"http://127.0.0.1:1234", "127.0.0.1"},
		{"https://my-localhost-mirror.example/v1", "my-localhost-mirror.example"},
		{"//host", ""},
		{"host/p?u=http://x", ""},
		{"http://h:abc/v1", "h"},
		{"h:80:90", "h"},
		{"https://ho\tst/v\r1", "host"},
		{"\x1chttps://Host/v1", "host"},
		{"1h://x/v1", ""},
		{"https://h:\uff18\uff10/", "h"},
		{"https://user@[::1]:80/", "::1"},
		{"https://[v1.Fe]/", "v1.fe"},
		{"https://[::1/v1", ""},
		{"https://::1]/v1", ""},
		{"https://[127.0.0.1]/v1", ""},
		{"https://[::1]x/v1", ""},
		{"https://x[::1]/v1", ""},
		{"https://[v1]/", ""},
		{"https://[vz.x]/", ""},
		{"https://[fe80::1%a%b]/", ""},
		{"https://[u]@host/", ""},
		{"https://[u]@v1.x/", "v1.x"},
		{"https://h\u2100x/v1", ""},
		{"https://\u0130.example/", "i\u0307.example"},
		{"https://\u039f\u0394\u039f\u03a3.example/", "\u03bf\u03b4\u03bf\u03c3.example"},
		{"https://\u039f\u0394\u039f\u03a3/", "\u03bf\u03b4\u03bf\u03c2"},
	}
	for _, c := range cases {
		if got := httpx.BaseHost(c.base); got != c.want {
			t.Errorf("BaseHost(%q) = %q, want %q", c.base, got, c.want)
		}
	}
}

// TestBasePath verifies path normalization, percent-escape preservation, and parameter stripping.
func TestBasePath(t *testing.T) {
	cases := []struct {
		base, want string
	}{
		{"", ""},
		{"https://h", ""},
		{"https://h/", ""},
		{"api.example.com/V1/", "/v1"},
		{"https://h/v1?q=1#top", "/v1"},
		{"https://h/%zz", "/%zz"},
		{"https://h/v%31", "/v%31"},
		{"https://h/v1;x", "/v1"},
		{"https://h/a;b/c;d", "/a;b/c"},
		{"h/v1;x", "/v1"},
		{"wss://h/v1;x", "/v1;x"},
		{"https://h/\u039f\u0394\u039f\u03a3/", "/\u03bf\u03b4\u03bf\u03c2"},
		{"https://[::1/v1", ""},
	}
	for _, c := range cases {
		if got := httpx.BasePath(c.base); got != c.want {
			t.Errorf("BasePath(%q) = %q, want %q", c.base, got, c.want)
		}
	}
}

// TestBaseHostMatches verifies exact domain and subdomain matching without false positives.
func TestBaseHostMatches(t *testing.T) {
	cases := []struct {
		base, domain string
		want         bool
	}{
		{"https://router.example/api/v1", "router.example", true},
		{"https://vendor.example", "vendor.example", true},
		{"https://api.vendor.example/v1", "vendor.example", true},
		{"https://api.coder.example/v1", "api.coder.example", true},
		{"https://api.vendor.example/v1", " Vendor.Example. ", true},
		{"https://cloud.example/api/generate", "cloud.example", true},
		{"https://ROUTER.EXAMPLE/api/v1", "router.example", true},
		{"https://res.api.vendor.example/v1", "api.vendor.example", true},
		{"https://res.api.vendor.example/v1", "vendor.example", true},
		{"https://notvendor.example/v1", "vendor.example", false},
		{"https://evil.test/vendor.example/v1", "vendor.example", false},
		{"https://proxy.example.test/router.example/v1", "router.example", false},
		{"https://proxy/api.coder.example/v1", "api.coder.example", false},
		{"http://127.0.0.1:9000/cloud.example/v1", "cloud.example", false},
		{"https://vendor.example.evil/v1", "vendor.example", false},
		{"http://cloud.example.attacker.test:9000/v1", "cloud.example", false},
		{"https://fake-router.example/v1", "router.example", false},
		{"", "router.example", false},
		{"https://router.example/v1", "", false},
		{"https://router.example/v1", " . ", false},
	}
	for _, c := range cases {
		if got := httpx.BaseHostMatches(c.base, c.domain); got != c.want {
			t.Errorf("BaseHostMatches(%q, %q) = %v, want %v", c.base, c.domain, got, c.want)
		}
	}
}
