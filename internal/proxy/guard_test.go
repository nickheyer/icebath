package proxy

import "testing"

// A loopback proxy accepts its own host names and requests no foreign page made, and refuses rebound names, foreign origins and page
// requests that only Sec-Fetch-Site gives away.
func TestALoopbackProxyServesOnlyItsOwnNamesAndNoForeignPage(t *testing.T) {
	g := guarding("127.0.0.1:8653")
	for name, c := range map[string]struct {
		host, origin, site string
		hasOrigin, hasSite bool
		want               string
	}{
		"own address":              {host: "127.0.0.1:8653"},
		"localhost":                {host: "localhost:8653"},
		"absolute localhost":       {host: "LOCALHOST.:8653"},
		"long loopback":            {host: "[0:0::1]:8653"},
		"mapped loopback":          {host: "[::ffff:127.0.0.1]:8653"},
		"no port":                  {host: "127.0.0.1"},
		"rebound name":             {host: "rebound.example:8653", want: hostRefused},
		"empty host":               {host: "", want: hostRefused},
		"user in host":             {host: "user@127.0.0.1:8653", want: hostRefused},
		"bad port":                 {host: "127.0.0.1:99999", want: hostRefused},
		"own origin":               {host: "127.0.0.1:8653", origin: "http://127.0.0.1:8653", hasOrigin: true},
		"origin on another port":   {host: "127.0.0.1:8653", origin: "http://127.0.0.1:9000", hasOrigin: true, want: originRefused},
		"foreign origin":           {host: "127.0.0.1:8653", origin: "http://page.example", hasOrigin: true, want: originRefused},
		"secure origin":            {host: "127.0.0.1:8653", origin: "https://127.0.0.1:8653", hasOrigin: true, want: originRefused},
		"null origin":              {host: "127.0.0.1:8653", origin: "null", hasOrigin: true, want: originRefused},
		"typed address":            {host: "127.0.0.1:8653", site: "none", hasSite: true},
		"own page":                 {host: "127.0.0.1:8653", site: "same-origin", hasSite: true},
		"cross-site page":          {host: "127.0.0.1:8653", site: "cross-site", hasSite: true, want: originRefused},
		"same-site page":           {host: "127.0.0.1:8653", site: "same-site", hasSite: true, want: originRefused},
		"default port spelled out": {host: "localhost:80", origin: "http://localhost", hasOrigin: true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := g.refusal(c.host, c.origin, c.hasOrigin, c.site, c.hasSite); got != c.want {
				t.Fatalf("refusal = %q, want %q", got, c.want)
			}
		})
	}
}

// A proxy bound to every address takes any host name but refuses every request a page made, own origin included.
func TestAWildcardProxyTakesAnyNameButNoPageRequest(t *testing.T) {
	for _, address := range []string{"0.0.0.0:8653", "[::]:8653", ":8653"} {
		g := guarding(address)
		if !g.wildcard {
			t.Fatalf("guarding(%q) is not a wildcard bind", address)
		}
		if got := g.refusal("machine.lan:8653", "", false, "", false); got != "" {
			t.Fatalf("%s: a program request was refused with %q", address, got)
		}
		if got := g.refusal("machine.lan:8653", "", false, "none", true); got != "" {
			t.Fatalf("%s: a typed address was refused with %q", address, got)
		}
		if got := g.refusal("machine.lan:8653", "", false, "same-origin", true); got != originRefused {
			t.Fatalf("%s: a same-origin page request got %q, want %q", address, got, originRefused)
		}
		if got := g.refusal("machine.lan:8653", "http://machine.lan:8653", true, "", false); got != originRefused {
			t.Fatalf("%s: a request with an origin got %q, want %q", address, got, originRefused)
		}
	}
}

// A proxy bound to one network address accepts that address and the loopback names, and nothing else.
func TestASpecificBindAcceptsItsAddressAndLoopback(t *testing.T) {
	g := guarding("192.0.2.7:8653")
	if g.wildcard {
		t.Fatal("a specific address was taken for a wildcard bind")
	}
	for host, want := range map[string]string{"192.0.2.7:8653": "", "localhost:8653": "", "192.0.2.8:8653": hostRefused,
		"machine.lan:8653": hostRefused} {
		if got := g.refusal(host, "", false, "", false); got != want {
			t.Fatalf("refusal(%q) = %q, want %q", host, got, want)
		}
	}
}
