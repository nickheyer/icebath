package models

import (
	"context"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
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

// The kinds the price tests bill: one with a listing that prices some models and leaves one to models.dev, one priced by models.dev alone,
// and one a subscription covers
type priceKinds struct{}

func (priceKinds) Specs() []provider.Spec {
	return []provider.Spec{
		{Name: "kind-priced", BaseURL: "https://priced.invalid/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey,
			ModelsDevID: "dev-priced", TierShares: map[string]string{"flex": "0.5"}},
		{Name: "kind-dev", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey, ModelsDevID: "dev-priced"},
		{Name: "kind-free", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey, Included: true},
	}
}

// The listing of kind-priced: a model with its own long write rate, one with a single write rate, one with a request fee, one priced only
// below a threshold for writes, and one it states no price for
var pricedRows = []provider.Facts{
	{ID: "model-long", Kind: "chat", Price: &provider.Price{Input: "3", Output: "15", CacheRead: "0.3", CacheWrite: "3.75", CacheWriteLong: "6"}},
	{ID: "model-single", Kind: "chat", Price: &provider.Price{Input: "0.4", Output: "1.2", CacheRead: "0.04", CacheWrite: "0.5"}},
	{ID: "model-fee", Kind: "chat", Price: &provider.Price{Input: "1", Output: "2", Request: "0.01"}},
	{ID: "model-above", Kind: "chat", Price: &provider.Price{Input: "2", Output: "12", CacheRead: "0.2", CacheWrite: "2.5", Threshold: 200_000,
		Above: &provider.Price{Input: "4", Output: "18", CacheRead: "0.4"}}},
	{ID: "model-dev", Kind: "chat"},
}

// The models.dev block of both priced kinds: a model with a context tier, and one with no cache rate
var pricedDev = map[string]any{
	"dev-priced": map[string]any{"models": map[string]any{
		"model-dev": map[string]any{"name": "Model Dev", "cost": map[string]any{"input": 3.0, "output": 15.0, "cache_read": 0.3, "cache_write": 3.75,
			"tiers": []any{map[string]any{"tier": map[string]any{"type": "context", "size": 200_000.0}, "input": 6.0, "output": 22.5,
				"cache_read": 0.6, "cache_write": 7.5}}}},
		"model-dev-plain": map[string]any{"name": "Model Dev Plain", "cost": map[string]any{"input": 1.0, "output": 2.0}},
	}},
}

// A host on a fresh profile with the price kinds, the listing of kind-priced and the models.dev block on disk
func pricedHost(t *testing.T) (*Models, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := provider.New(cfg)
	p.Register(priceKinds{})
	m := New(cfg, &p.Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.ProfileDir("default"), "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(modelsconfig.DevEnabled, false); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(pricedDev)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := devCacheFiles(cfg, modelsconfig.DefaultDevURL)
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	m.Register(lister{kind: "kind-priced", rows: pricedRows})
	return m, cfg
}

// Usage of cache writes, the ones kept an hour or longer by tier
func writes(short, hour, halfDay int64) provider.Usage {
	return provider.Usage{CacheWrite: short + hour + halfDay, Writes: provider.Writes{short, 0, hour, halfDay}}
}

// What a request costs and what each part costs, in USD at six places
func TestCostBillsEachBucketAtItsRate(t *testing.T) {
	m, cfg := pricedHost(t)
	ctx := context.Background()
	cases := []struct {
		name, kind, model string
		usage             provider.Usage
		want              string
	}{
		// Two buckets: writes kept under an hour at the write rate, an hour or longer at the long rate
		{"a stated long rate", "kind-priced", "model-long", writes(0, 1_000_000, 0), "6.000000"},
		{"both buckets", "kind-priced", "model-long", writes(400_000, 600_000, 0), "5.100000"},
		{"a 12h write is long", "kind-priced", "model-long", writes(0, 0, 1_000_000), "6.000000"},
		{"writes with no tier split", "kind-priced", "model-long", provider.Usage{CacheWrite: 1_000_000}, "3.750000"},
		{"long writes capped at the writes", "kind-priced", "model-long", provider.Usage{CacheWrite: 1_000_000,
			Writes: provider.Writes{0, 0, 2_000_000, 0}}, "6.000000"},
		// The long rate's sources in order: the stated one, a listing's single write rate, then twice the input rate
		{"a listing with one write rate", "kind-priced", "model-single", writes(0, 1_000_000, 0), "0.500000"},
		{"a models.dev price behind a listing", "kind-priced", "model-dev", writes(0, 100_000, 0), "0.600000"},
		{"a models.dev price", "kind-dev", "model-dev", writes(0, 100_000, 0), "0.600000"},
		{"models.dev short writes", "kind-dev", "model-dev", writes(100_000, 0, 0), "0.375000"},
		{"a long write where no write rate is stated", "kind-dev", "model-dev-plain", writes(0, 1_000_000, 0), "2.000000"},
		// Every token takes the rates above the threshold once the prompt passes it, and the base ones at it
		{"above the threshold", "kind-dev", "model-dev", provider.Usage{Input: 150_000, CacheRead: 100_000}, "0.960000"},
		{"at the threshold", "kind-dev", "model-dev", provider.Usage{Input: 200_000}, "0.600000"},
		{"a long write above the threshold", "kind-dev", "model-dev", provider.Usage{Input: 150_000, CacheWrite: 100_000,
			Writes: provider.Writes{0, 0, 100_000, 0}}, "2.100000"},
		{"a listing below its threshold", "kind-priced", "model-above", provider.Usage{Input: 1_000, CacheWrite: 1_000}, "0.004500"},
		// A fee for each request, and a tier the kind prices as a share
		{"a request fee", "kind-priced", "model-fee", provider.Usage{Input: 1_000_000}, "1.010000"},
		{"a tier's share", "kind-priced", "model-dev", provider.Usage{Input: 100_000, Tier: "flex"}, "0.150000"},
		{"a subscription", "kind-free", "model-any", provider.Usage{Input: 1_000_000}, "0.000000"},
	}
	for _, c := range cases {
		got := m.Cost(ctx, cfg, on(c.kind, c.model), c.usage)
		if got.USD == nil || got.USD.FloatString(6) != c.want {
			t.Errorf("%s costs %v (%s, %v), want %s", c.name, got.USD, got.Status, got.Notes, c.want)
		}
	}
	got := m.Cost(ctx, cfg, on("kind-priced", "model-long"), provider.Usage{Input: 1_000_000, CacheWrite: 1_000_000,
		Writes: provider.Writes{0, 0, 400_000, 0}})
	if got.Parts["cache_write"].FloatString(6) != "4.650000" || got.Parts["input"].FloatString(6) != "3.000000" || got.Status != "estimated" ||
		got.Source != FromProvider {
		t.Fatalf("the parts are %v from %s", got.Parts, got.Source)
	}
	if fee := m.Cost(ctx, cfg, on("kind-priced", "model-fee"), provider.Usage{}); fee.Parts["request"].FloatString(2) != "0.01" {
		t.Fatalf("the request fee part is %v", fee.Parts)
	}
	if free := m.Cost(ctx, cfg, on("kind-free", "model-any"), provider.Usage{Input: 5}); free.Status != "included" || free.Notes[0] != IncludedNote {
		t.Fatalf("a subscription costs %+v", free)
	}
}

// A part with tokens and no stated rate makes the cost unknown, with the reason; a part without tokens needs no rate
func TestCostIsUnknownWithoutARate(t *testing.T) {
	m, cfg := pricedHost(t)
	ctx := context.Background()
	for _, c := range []struct {
		name, kind, model string
		usage             provider.Usage
		note              string
	}{
		{"a cache read", "kind-dev", "model-dev-plain", provider.Usage{Input: 10, CacheRead: 10}, "cache-read pricing unavailable for route"},
		{"a cache write", "kind-dev", "model-dev-plain", provider.Usage{Input: 10, CacheWrite: 10}, "cache-write pricing unavailable for route"},
		{"a write above the threshold", "kind-priced", "model-above", provider.Usage{Input: 250_000, CacheWrite: 10},
			"long-context pricing unavailable for model"},
		{"a long write above the threshold", "kind-priced", "model-above", provider.Usage{Input: 250_000, CacheWrite: 10,
			Writes: provider.Writes{0, 0, 10, 0}}, "long-context pricing unavailable for model"},
		{"a model nobody prices", "kind-priced", "model-unknown", provider.Usage{Input: 10}, unpublished},
		{"a tier nobody prices", "kind-dev", "model-dev", provider.Usage{Input: 10, Tier: "ultra"}, "ultra tier pricing is not published for this model"},
	} {
		got := m.Cost(ctx, cfg, on(c.kind, c.model), c.usage)
		if got.USD != nil || got.Status != "unknown" || len(got.Notes) != 1 || got.Notes[0] != c.note {
			t.Errorf("%s costs %v (%s, %v), want unknown for %q", c.name, got.USD, got.Status, got.Notes, c.note)
		}
	}
	if got := m.Cost(ctx, cfg, on("kind-dev", "model-dev-plain"), provider.Usage{Input: 1_000_000}); got.USD == nil || got.USD.FloatString(2) != "1.00" {
		t.Fatalf("a request with no cache parts costs %v", got.USD)
	}
}

// A tier's share scales every rate, the rates above the threshold too, and drops a published change; a share or a rate that is no number
// is no price
func TestScaledPriceScalesEveryRate(t *testing.T) {
	t.Parallel()
	price := provider.Price{Input: "3", Output: "15", CacheRead: "0.3", CacheWrite: "3.75", CacheWriteLong: "6", Request: "0.01", Threshold: 200_000,
		Above: &provider.Price{Input: "6", Output: "22.5"}, Until: time.Unix(1, 0), Then: &provider.Price{Input: "9"}}
	scaled, ok := scaledPrice(price, " 0.5 ")
	if !ok || scaled.Input != "1.5" || scaled.Output != "7.5" || scaled.CacheRead != "0.15" || scaled.CacheWrite != "1.875" ||
		scaled.CacheWriteLong != "3" || scaled.Request != "0.005" || scaled.Threshold != 200_000 || scaled.Above == nil || scaled.Above.Input != "3" ||
		scaled.Above.Output != "11.25" || !scaled.Until.IsZero() || scaled.Then != nil {
		t.Fatalf("half the price is %+v (above %+v), %v", scaled, scaled.Above, ok)
	}
	if doubled, ok := scaledPrice(provider.Price{Input: "0.1"}, "2"); !ok || doubled.Input != "0.2" || doubled.Output != "" {
		t.Fatalf("twice the price is %+v, %v", doubled, ok)
	}
	if _, ok := scaledPrice(price, "half"); ok {
		t.Fatal("a share that is no number scales")
	}
	if _, ok := scaledPrice(provider.Price{Input: "free"}, "0.5"); ok {
		t.Fatal("a rate that is no number scales")
	}
	if _, ok := scaledPrice(provider.Price{Input: "1", Above: &provider.Price{Input: "x"}}, "0.5"); ok {
		t.Fatal("a rate above the threshold that is no number scales")
	}
}

// A listed model's price per million tokens from the fields each listing states it under; a rate that is negative or no finite number is
// no price, and a request fee that is none leaves the whole price unknown
func TestListedPriceReadsEveryListingsFields(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		item  string
		price *provider.Price
	}{
		{"per token prices with a 1h write", `{"pricing":{"prompt":"0.000003","completion":"0.000015","input_cache_read":"0.0000003",
			"input_cache_write":"0.00000375","input_cache_write_1h":"0.000006"}}`,
			&provider.Price{Input: "3", Output: "15", CacheRead: "0.3", CacheWrite: "3.75", CacheWriteLong: "6"}},
		{"the other 1h name", `{"pricing":{"prompt":"0.000003","cache_write_1h":"0.000006"}}`, &provider.Price{Input: "3", CacheWriteLong: "6"}},
		{"a price that depends on the routed model", `{"pricing":{"prompt":"-1","completion":"-1"}}`, nil},
		{"a rate that is no number", `{"pricing":{"prompt":"0.000001","completion":"NaN","input_cache_read":"-0.5"}}`, &provider.Price{Input: "1"}},
		{"a request fee that is no price", `{"pricing":{"prompt":"0.000001","request":"-1"}}`, nil},
		// A request fee is a price per request, never a token rate: it neither picks the unit of the token rates nor is scaled by it
		// (upstream model_metadata.py _TOKEN_RATE_FIELDS and _normalize_token_rates)
		{"a request fee", `{"pricing":{"prompt":"0.000001","request":"0.002"}}`, &provider.Price{Input: "1", Request: "0.002"}},
		{"a request fee beside a stated unit", `{"pricing":{"input":0.003,"request":0.005,"unit":"per_1k_tokens"}}`,
			&provider.Price{Input: "3", Request: "0.005"}},
		{"a free model", `{"pricing":{"prompt":"0","completion":"0"}}`, &provider.Price{Input: "0", Output: "0"}},
		{"cache rates alone", `{"pricing":{"input_cache_read":"0.0000001"}}`, nil},
		{"per million fields", `{"input_token_price_per_m":3000,"output_token_price_per_m":15000}`, &provider.Price{Input: "0.3", Output: "1.5"}},
		{"metadata prices", `{"metadata":{"pricing":{"input_tokens":0.03,"output_tokens":0.15,"cache_read_tokens":0.01}}}`,
			&provider.Price{Input: "0.03", Output: "0.15", CacheRead: "0.01"}},
		{"a stated unit", `{"pricing":{"input":0.003,"output":0.015,"unit":"per_1k_tokens"}}`, &provider.Price{Input: "3", Output: "15"}},
		{"a quote too big for a token", `{"pricing":{"input":3,"output":15}}`, &provider.Price{Input: "3", Output: "15"}},
		{"token limits", `{"limit":{"input":128000,"output":4096}}`, nil},
		{"no price at all", `{"id":"model-a"}`, nil},
	} {
		var item map[string]any
		if err := json.Unmarshal([]byte(c.item), &item); err != nil {
			t.Fatal(err)
		}
		got := listedPrice(item)
		switch {
		case c.price == nil && got != nil:
			t.Errorf("%s gives %+v, want no price", c.name, got)
		case c.price == nil:
		case got == nil:
			t.Errorf("%s gives no price, want %+v", c.name, c.price)
		default:
			want := *c.price
			want.Version = FromProvider
			if *got != want {
				t.Errorf("%s gives %+v, want %+v", c.name, *got, want)
			}
		}
	}
}

// Costs add exactly: no float rounding drifts a long session's sum
func TestCostAddsExactly(t *testing.T) {
	m, cfg := pricedHost(t)
	total := new(big.Rat)
	for range 1000 {
		total.Add(total, m.Cost(context.Background(), cfg, on("kind-priced", "model-single"), provider.Usage{Input: 1, Output: 1}).USD)
	}
	if total.FloatString(6) != "0.001600" {
		t.Fatalf("a thousand requests of one token each way cost %s", total.FloatString(9))
	}
}
