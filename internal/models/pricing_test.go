package models

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// TestListPricedReadsTheOrigin checks that the models.dev prices apply only on the kind's domain or a subdomain over https on port 443,
// with the origin read the way httpx.BaseOrigin reads it
func TestListPricedReadsTheOrigin(t *testing.T) {
	spec := provider.Spec{ListPrices: " Example.TEST "}
	for address, want := range map[string]bool{
		"":                                   true,
		"https://example.test/v1":            true,
		"https://api.example.test/v1":        true,
		"https://API.EXAMPLE.TEST./v1":       true,
		"https://api.example.test:443/v1":    true,
		"https://api.example.test:0443/v1":   true,
		"http://api.example.test/v1":         false,
		"https://api.example.test:8443/v1":   false,
		"https://api.example.test:99999/v1":  false,
		"https://api.example.test:abc/v1":    false,
		"api.example.test/v1":                false,
		"https://example.test.attacker.test": false,
		"https://fakeexample.test/v1":        false,
		"https://proxy.test/example.test/v1": false,
	} {
		if got := listPriced(provider.Route{BaseURL: address}, spec); got != want {
			t.Errorf("listPriced(%q) = %v, want %v", address, got, want)
		}
	}
	if !listPriced(provider.Route{BaseURL: "http://proxy.test/v1"}, provider.Spec{}) {
		t.Error("a kind without a list price domain refused the models.dev prices")
	}
}
