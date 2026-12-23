package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// hosted is a mock registrant with fixed-address and custom-address provider kinds.
type hosted struct{}

func (hosted) Specs() []provider.Spec {
	return []provider.Spec{
		{Name: "vendor-a", BaseURL: "https://api.vendor-a.test/v1", Hostnames: []string{"Vendor-A.test."}},
		{Name: "vendor-b", BaseURL: "https://api.vendor-b.test:8443/v1"},
		{Name: "vendor-c", BaseURL: "https://api.vendor-c.test/v1", MetadataHostnames: []string{"coding.vendor-c.test"}},
		{Name: "vendor-d", BaseURL: "https://api.vendor-d.test/v1", Claims: regional},
		{Name: "custom-a"},
	}
}

// regional claims vendor-d's regional hosts, such as region-a-api.vendor-d.test, by the host of address alone.
func regional(address string) bool {
	return strings.HasSuffix(httpx.BaseHost(address), "-api.vendor-d.test")
}

// TestKindReadsTheAddressHost verifies kind resolution by claimed domain, Claims hook, base URL host, bare host, and fallback custom kind,
// and that a metadata hostname claims no import, so such an import keeps its address on the custom kind.
func TestKindReadsTheAddressHost(t *testing.T) {
	var registry provider.Registry
	registry.Register(hosted{})
	l := landers{providers: &registry}
	for address, want := range map[string]string{
		"https://vendor-a.test/v1":                              "vendor-a",
		"https://eu.api.vendor-a.test/v1":                       "vendor-a",
		"api.vendor-a.test/v1":                                  "vendor-a",
		"HTTPS://API.VENDOR-A.TEST./v1":                         "vendor-a",
		"http://api.vendor-b.test/v2":                           "vendor-b",
		"api.vendor-b.test:9000":                                "vendor-b",
		"https://api.vendor-c.test/v2":                          "vendor-c",
		"https://region-a-api.vendor-d.test/v1":                 "vendor-d",
		"region-b-api.vendor-d.test/v1":                         "vendor-d",
		"https://coding.vendor-c.test/v1":                       "custom-a",
		"https://region-a-api.vendor-d.test.attacker.test/v1":   "custom-a",
		"https://proxy.example.test/region-a-api.vendor-d.test": "custom-a",
		"https://eu.api.vendor-b.test/v1":                       "custom-a",
		"https://vendor-a.test.attacker.test/v1":                "custom-a",
		"https://fakevendor-a.test/v1":                          "custom-a",
		"https://proxy.example.test/vendor-a.test":              "custom-a",
	} {
		spec, why := l.kind(migrate.Provider{Name: "imported", Address: address})
		if spec.Name != want || why != "" {
			t.Errorf("kind(%q) = %q, %q, want %q", address, spec.Name, why, want)
		}
	}
	if spec, why := l.kind(migrate.Provider{Name: "vendor-b"}); spec.Name != "vendor-b" || why != "" {
		t.Errorf("provider without address got %q, %q", spec.Name, why)
	}
	if spec, why := l.kind(migrate.Provider{Name: "imported"}); spec.Name != "" || why == "" {
		t.Errorf("provider without address or known kind got %q", spec.Name)
	}
}

// TestAnImportKeepsAnAddressItsKindOwnsElsewhere verifies that an import at an address its fixed-address kind owns on another host than
// its default address lands as a provider of that kind kept at the import's address, beside the kind's provider at its default address,
// that importing either again finds the provider already there, and that an imported provider whose name another provider holds takes the
// next free name.
func TestAnImportKeepsAnAddressItsKindOwnsElsewhere(t *testing.T) {
	cfg := config.New(t.TempDir())
	providers := provider.New(cfg)
	providers.Register(hosted{})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	l := landers{providers: &providers.Registry}
	land := func(v migrate.Provider) migrate.Landed {
		t.Helper()
		var settle migrate.Settle
		landed, err := l.land(context.Background(), cfg, migrate.Thing{Value: v}, settle)
		if err != nil {
			t.Fatalf("importing %+v failed: %v", v, err)
		}
		return landed
	}
	for _, test := range []struct {
		imported            migrate.Provider
		did                 migrate.Did
		name, kind, address string
	}{
		{migrate.Provider{Name: "region-a", Address: "https://region-a-api.vendor-d.test/v1/"}, migrate.Added, "region-a", "vendor-d",
			"https://region-a-api.vendor-d.test/v1"},
		{migrate.Provider{Name: "main", Address: "https://api.vendor-d.test/v1"}, migrate.Added, "vendor-d", "vendor-d",
			"https://api.vendor-d.test/v1"},
		{migrate.Provider{Name: "again", Address: "https://region-a-api.vendor-d.test/v1"}, migrate.Merged, "region-a", "vendor-d",
			"https://region-a-api.vendor-d.test/v1"},
		{migrate.Provider{Name: "again", Address: "https://api.vendor-d.test/v1"}, migrate.Merged, "vendor-d", "vendor-d",
			"https://api.vendor-d.test/v1"},
		{migrate.Provider{Name: "region-b", Title: "Region B", Address: "region-b-api.vendor-d.test/v1"}, migrate.Added, "region-b",
			"vendor-d", "https://region-b-api.vendor-d.test/v1"},
		{migrate.Provider{Name: "region-a", Address: "https://proxy.example.test/v1"}, migrate.Added, "region-a-2", "custom-a",
			"https://proxy.example.test/v1"},
	} {
		landed := land(test.imported)
		if landed.Did != test.did || landed.Name != test.name {
			t.Fatalf("importing %+v did %q to %q, want %q to %q", test.imported, landed.Did, landed.Name, test.did, test.name)
		}
		instance, ok := providers.Instance(cfg, landed.Name)
		if !ok || instance.Spec.Name != test.kind || strings.TrimRight(instance.Spec.BaseURL, "/") != test.address {
			t.Fatalf("importing %+v left provider %q of kind %q at %q (found %v), want kind %q at %q", test.imported, landed.Name,
				instance.Spec.Name, instance.Spec.BaseURL, ok, test.kind, test.address)
		}
	}
}
