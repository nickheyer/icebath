package provider

import (
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// offerFixture is a synthetic AWS price list covering regional, global, cache, tier, batch, and media entries.
const offerFixture = `{
  "formatVersion": "v1.0", "offerCode": "AmazonBedrock", "publicationDate": "2026-12-04T18:40:17Z",
  "products": {
    "SKU1": {"sku": "SKU1", "productFamily": "Amazon Bedrock", "attributes": {"usagetype": "USE1-ModelA2.0-input-tokens",
      "feature": "On-demand Inference", "inferenceType": "Input tokens", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU2": {"sku": "SKU2", "attributes": {"usagetype": "USE1-ModelA2.0-output-tokens", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU3": {"sku": "SKU3", "attributes": {"usagetype": "USE1-ModelA2.0-cache-read-input-token-count", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU4": {"sku": "SKU4", "attributes": {"usagetype": "USE1-ModelA2.0-cache-write-input-token-count", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU5": {"sku": "SKU5", "attributes": {"usagetype": "USE1-ModelA2.0-input-tokens-priority", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU6": {"sku": "SKU6", "attributes": {"usagetype": "USE1-ModelA2.0-output-tokens-priority", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU7": {"sku": "SKU7", "attributes": {"usagetype": "USE1-ModelA2.0-input-tokens-flex-cross-region-global", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU8": {"sku": "SKU8", "attributes": {"usagetype": "USE1-ModelA2.0-output-tokens-flex-cross-region-global", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU9": {"sku": "SKU9", "attributes": {"usagetype": "USE1-ModelA2.0-input-tokens-batch", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU10": {"sku": "SKU10", "attributes": {"usagetype": "USE1-ModelA2.0-input-image-token-count", "model": "Model A 2.0", "provider": "Vendor"}},
    "SKU11": {"sku": "SKU11", "attributes": {"usagetype": "USE1-vendor.model-b-mantle-input-tokens-standard", "model": "vendor.model-b",
      "provider": "Vendor", "service_tier": "standard"}},
    "SKU12": {"sku": "SKU12", "attributes": {"usagetype": "USE1-vendor.model-b-mantle-output-tokens-standard", "model": "vendor.model-b",
      "provider": "Vendor", "service_tier": "standard"}},
    "SKU13": {"sku": "SKU13", "attributes": {"usagetype": "USE1-OtherModelA2.0-input-tokens", "model": "Model A 2.0", "provider": "Maker"}},
    "SKU14": {"sku": "SKU14", "attributes": {"usagetype": "USE1-ModelA2.0-ProvisionedThroughput-1month-ModelUnits", "model": "Model A 2.0"}}
  },
  "terms": {"OnDemand": {
    "SKU1": {"SKU1.T": {"priceDimensions": {"SKU1.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0008000000"}}}}},
    "SKU2": {"SKU2.T": {"priceDimensions": {"SKU2.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0032000000"}}}}},
    "SKU3": {"SKU3.T": {"priceDimensions": {"SKU3.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0002000000"}}}}},
    "SKU4": {"SKU4.T": {"priceDimensions": {"SKU4.T.R": {"unit": "1k tokens", "pricePerUnit": {"USD": "0.0010000000"}}}}},
    "SKU5": {"SKU5.T": {"priceDimensions": {"SKU5.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0014000000"}}}}},
    "SKU6": {"SKU6.T": {"priceDimensions": {"SKU6.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0056000000"}}}}},
    "SKU7": {"SKU7.T": {"priceDimensions": {"SKU7.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0004000000"}}}}},
    "SKU8": {"SKU8.T": {"priceDimensions": {"SKU8.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0016000000"}}}}},
    "SKU9": {"SKU9.T": {"priceDimensions": {"SKU9.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0004000000"}}}}},
    "SKU10": {"SKU10.T": {"priceDimensions": {"SKU10.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0100000000"}}}}},
    "SKU11": {"SKU11.T": {"priceDimensions": {"SKU11.T.R": {"unit": "1M tokens", "pricePerUnit": {"USD": "0.1500000000"}}}}},
    "SKU12": {"SKU12.T": {"priceDimensions": {"SKU12.T.R": {"unit": "1M tokens", "pricePerUnit": {"USD": "0.6000000000"}}}}},
    "SKU13": {"SKU13.T": {"priceDimensions": {"SKU13.T.R": {"unit": "1K tokens", "pricePerUnit": {"USD": "0.0900000000"}}}}},
    "SKU14": {"SKU14.T": {"priceDimensions": {"SKU14.T.R": {"unit": "hour", "pricePerUnit": {"USD": "20.0000000000"}}}}}
  }}
}`

func TestPriceListMatching(t *testing.T) {
	list, err := readOffer([]byte(offerFixture), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Match foundation model by listed name and disambiguate duplicate names by vendor.
	standard, tiers, ok := list.Match(provider.Facts{ID: "vendor.model-a-v2:0", Title: "Model A 2.0", Vendor: "Vendor"})
	if !ok || standard.Input != "0.8" || standard.Output != "3.2" || standard.CacheRead != "0.2" || standard.CacheWrite != "1" {
		t.Fatalf("unexpected standard price: %+v, %v", standard, ok)
	}
	if priority := tiers["priority"]; priority.Input != "1.4" || priority.Output != "5.6" {
		t.Errorf("unexpected priority price: %+v", priority)
	}
	if flex := tiers["flex"]; flex.Input != "0.4" || flex.Output != "1.6" {
		t.Errorf("unexpected flex price: %+v", flex)
	}
	if standard.URL == "" || standard.Version != "aws-price-list-2026-12-04T18:40:17Z" {
		t.Errorf("unexpected price source: %q %q", standard.URL, standard.Version)
	}
	// Match inference profile by wrapped model name.
	if profiled, _, ok := list.Match(provider.Facts{ID: "us.vendor.model-a-v2:0", Title: "US Model A", Vendor: "Vendor",
		Extra: map[string]any{ExtraModelName: "Model A 2.0"}}); !ok || profiled.Input != "0.8" {
		t.Errorf("unexpected profile price: %+v, %v", profiled, ok)
	}
	if other, _, ok := list.Match(provider.Facts{ID: "maker.model-a", Title: "Model A 2.0", Vendor: "Maker"}); !ok || other.Input != "90" {
		t.Errorf("unexpected same-name alternate-vendor price: %+v, %v", other, ok)
	}
	// Match model priced directly under its ID per million tokens.
	if listed, _, ok := list.Match(provider.Facts{ID: "vendor.model-b"}); !ok || listed.Input != "0.15" || listed.Output != "0.6" {
		t.Errorf("unexpected ID-matched price: %+v, %v", listed, ok)
	}
	if _, _, ok := list.Match(provider.Facts{ID: "vendor.model-z", Title: "Model Z"}); ok {
		t.Error("unlisted model should not match a price")
	}
}

func TestEmptyPriceListRejected(t *testing.T) {
	if _, err := readOffer([]byte(`{"products": {}, "terms": {"OnDemand": {}}}`), time.Now()); err == nil {
		t.Error("expected error for empty price list")
	}
	if _, err := readOffer([]byte(`{"products": []}`), time.Now()); err == nil {
		t.Error("expected error for malformed price list")
	}
}

func TestRouteAPISelection(t *testing.T) {
	signed := provider.Route{Mode: provider.ModeAnthropicMessages, Auth: provider.AuthAWSSigV4,
		BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com"}
	if got := route(signed, config.View{}); got.Mode != provider.ModeAnthropicMessages {
		t.Errorf("expected Anthropic Messages for SigV4 route, got %s", got.Mode)
	}
	keyed := signed
	keyed.Auth = provider.AuthAPIKey
	if got := route(keyed, config.View{}); got.Mode != provider.ModeBedrockConverse {
		t.Errorf("expected Converse for API key route, got %s", got.Mode)
	}
	responses := provider.Route{Mode: provider.ModeCodexResponses, BaseURL: "https://bedrock-runtime.us-west-2.amazonaws.com"}
	if got := route(responses, config.View{}); got.Mode != provider.ModeCodexResponses || got.BaseURL != bedrockconfig.MantleURL("us-west-2") {
		t.Errorf("unexpected Responses route: %s at %s", got.Mode, got.BaseURL)
	}
	if got := route(provider.Route{Mode: provider.ModeChatCompletions}, config.View{}); got.Mode != provider.ModeBedrockConverse {
		t.Errorf("expected fallback to Converse, got %s", got.Mode)
	}
}
