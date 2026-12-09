package migrate

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// hosted is a registrant with a kind that claims a domain and has a fixed address, and a kind for an endpoint that the user runs
type hosted struct{}

func (hosted) Specs() []provider.Spec {
	return []provider.Spec{
		{Name: "vendor-a", BaseURL: "https://api.vendor-a.test/v1", Hostnames: []string{"Vendor-A.test."}},
		{Name: "vendor-b", BaseURL: "https://api.vendor-b.test:8443/v1"},
		{Name: "custom-a"},
	}
}

// TestKindReadsTheAddressHost checks how kind finds the kind for an address: a claimed domain or any subdomain under that domain, the
// host of a kind's base URL, a bare host[:port][/path] address, and the custom kind for a lookalike host or a domain that sits only in
// the path
func TestKindReadsTheAddressHost(t *testing.T) {
	var registry provider.Registry
	registry.Register(hosted{})
	l := landers{providers: &registry}
	for address, want := range map[string]string{
		"https://vendor-a.test/v1":                 "vendor-a",
		"https://eu.api.vendor-a.test/v1":          "vendor-a",
		"api.vendor-a.test/v1":                     "vendor-a",
		"HTTPS://API.VENDOR-A.TEST./v1":            "vendor-a",
		"http://api.vendor-b.test/v2":              "vendor-b",
		"api.vendor-b.test:9000":                   "vendor-b",
		"https://eu.api.vendor-b.test/v1":          "custom-a",
		"https://vendor-a.test.attacker.test/v1":   "custom-a",
		"https://fakevendor-a.test/v1":             "custom-a",
		"https://proxy.example.test/vendor-a.test": "custom-a",
	} {
		spec, why := l.kind(migrate.Provider{Name: "imported", Address: address})
		if spec.Name != want || why != "" {
			t.Errorf("kind(%q) = %q, %q, want %q", address, spec.Name, why, want)
		}
	}
	if spec, why := l.kind(migrate.Provider{Name: "vendor-b"}); spec.Name != "vendor-b" || why != "" {
		t.Errorf("a provider without an address got %q, %q", spec.Name, why)
	}
	if spec, why := l.kind(migrate.Provider{Name: "imported"}); spec.Name != "" || why == "" {
		t.Errorf("a provider without an address or a known kind got %q", spec.Name)
	}
}
