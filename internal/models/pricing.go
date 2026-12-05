package models

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Note of a cost a subscription covers
const IncludedNote = "subscription-included, no provider invoice for usage"

// Where a price came from
const (
	FromPriceList = "official_docs_snapshot"
	FromProvider  = "provider_models_api"
	FromNowhere   = "none"
)

// What a request cost, or why that is not known
type Cost struct {
	// USD, nil when not known
	USD *big.Rat
	// USD of each part the price prices: input, output, cache_read, cache_write and request. nil when not known
	Parts map[string]*big.Rat
	// estimated, included or unknown
	Status  string
	Source  string
	Label   string
	Version string
	Fetched time.Time
	Notes   []string
}

// USD of the cost, 0 when not known
func (c Cost) Amount() float64 {
	if c.USD == nil {
		return 0
	}
	f, _ := c.USD.Float64()
	return f
}

// Price of a route's model with where it came from
type pricing struct {
	price   provider.Price
	source  string
	version string
	fetched time.Time
	notes   []string
}

// Kind whose price list a route bills by: its own when it publishes one, otherwise the one claiming its address
func (m *Models) priceSpec(route provider.Route) provider.Spec {
	spec := m.Spec(route)
	if len(spec.Prices) > 0 || spec.ListPrices != "" {
		return spec
	}
	if claimed, ok := m.providers.Spec(m.Kind(route.BaseURL)); ok && route.BaseURL != "" {
		return claimed
	}
	return spec
}

// Spellings of a model a price list may use: as it is, and without a vendor or region before it, with dashed versions and without a
// revision or date after it
func priceKeys(model string) []string {
	lower := strings.ToLower(strings.TrimSpace(model))
	keys := []string{lower}
	bare := lower
	for _, prefix := range []string{"anthropic/", "global.", "us.", "eu.", "apac.", "ap.", "au.", "jp.", "ca.", "sa.", "me.", "af."} {
		if strings.HasPrefix(bare, prefix) {
			bare = bare[len(prefix):]
			break
		}
	}
	bare = dotted.ReplaceAllString(bare, "$1-$2")
	for _, trailer := range revisions {
		bare = trailer.ReplaceAllString(bare, "")
	}
	if bare != lower {
		keys = append(keys, bare)
	}
	return keys
}

var (
	dotted    = regexp.MustCompile(`(\d+)\.(\d+)`)
	revisions = []*regexp.Regexp{regexp.MustCompile(`:\d+$`), regexp.MustCompile(`-v\d+$`), regexp.MustCompile(`-\d{8}$`)}
)

func lookupPrice(prices map[string]provider.Price, model string) (provider.Price, bool) {
	for _, key := range priceKeys(model) {
		if price, ok := prices[key]; ok {
			return price, true
		}
	}
	return provider.Price{}, false
}

// Name of the model after its vendor's
func bare(model string) string {
	return model[strings.LastIndex(model, "/")+1:]
}

// Price of the route's model: none for a subscription, an aggregator's own catalog, the published price list of the kind billing it, the
// prices its endpoint lists, otherwise the list prices models.dev keeps for a first party API
func (m *Models) pricing(ctx context.Context, cfg *config.Config, route provider.Route) (pricing, bool) {
	spec := m.Spec(route)
	if spec.Included {
		return pricing{source: FromNowhere, version: "included-route"}, true
	}
	if spec.Aggregator {
		if prices, ok := m.Registry.prices(ctx, m.env(cfg, route, false)); ok {
			if price, ok := prices[route.Model]; ok {
				return pricing{price: price, source: FromProvider, version: route.Spec + "-models-api", fetched: time.Now(),
					notes: []string{spec.Label() + " cost is estimated from the models API until reconciled."}}, true
			}
		}
	}
	billing := m.priceSpec(route)
	if price, ok := lookupPrice(billing.Prices, bare(route.Model)); ok {
		price, ok = m.billed(cfg, route, billing, price)
		return pricing{price: price, source: FromPriceList, version: price.Version}, ok
	}
	if route.BaseURL != "" {
		if r, ok := m.Endpoint(ctx, cfg, route.BaseURL, route.APIKey, route.Address)[route.Model]; ok {
			if price, ok := r.Price(); ok {
				return pricing{price: price, source: FromProvider, version: "openai-compatible-models-api", fetched: time.Now()}, true
			}
		}
	}
	if domain := billing.ListPrices; domain != "" && route.Model != "" {
		if route.BaseURL != "" {
			parsed, err := url.Parse(route.BaseURL)
			host := ""
			if err == nil {
				host = strings.ToLower(parsed.Hostname())
			}
			if err != nil || parsed.Scheme != "https" || parsed.Port() != "" && parsed.Port() != "443" || host != domain && !strings.HasSuffix(host, "."+domain) {
				return pricing{}, false
			}
		}
		lookup := route
		lookup.Spec, lookup.Model = billing.Name, bare(route.Model)
		if info, ok := m.Info(cfg, lookup); ok && info.Priced() {
			return pricing{price: devPrice(info), source: FromProvider, version: "models.dev", fetched: time.Now()}, true
		}
	}
	return pricing{}, false
}

// Price of a model as models.dev lists it
func devPrice(info Info) provider.Price {
	text := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	price := provider.Price{Input: text(info.CostInput), Output: text(info.CostOutput), URL: "https://models.dev", Version: "models.dev"}
	if info.CostCacheRead != nil {
		price.CacheRead = text(*info.CostCacheRead)
	}
	if info.CostCacheWrite != nil {
		price.CacheWrite = text(*info.CostCacheWrite)
	}
	return price
}

// Prices of the models of the route's provider in the models.dev registry as held, by id
func (m *Models) DevPrices(cfg *config.Config, route provider.Route) map[string]provider.Price {
	out := map[string]provider.Price{}
	for id, raw := range m.devModels(cfg, route, false) {
		entry, _ := raw.(map[string]any)
		cost, ok := entry["cost"].(map[string]any)
		if !ok || cost["input"] == nil && cost["output"] == nil {
			continue
		}
		info := Info{CostInput: floatOf(cost["input"]), CostOutput: floatOf(cost["output"])}
		if config.Truthy(cost["cache_read"]) {
			info.CostCacheRead = new(floatOf(cost["cache_read"]))
		}
		out[id] = devPrice(info)
	}
	return out
}

func floatOf(v any) float64 {
	f, _ := v.(float64)
	return f
}

// Prices of every model of the route's provider for showing beside them, as its own catalog publishes them. Empty when it publishes none
func (m *Models) Prices(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) map[string]provider.Price {
	prices, _ := m.Registry.prices(ctx, m.env(cfg, route, refresh))
	return prices
}

// Price of one model for showing beside it: the provider's own catalog, otherwise its kind's price list or the list prices models.dev
// keeps; nothing is fetched
func (m *Models) ShownPrice(cfg *config.Config, route provider.Route, catalog map[string]provider.Price) (provider.Price, bool) {
	if price, ok := catalog[route.Model]; ok {
		return price, true
	}
	billing := m.priceSpec(route)
	if price, ok := lookupPrice(billing.Prices, bare(route.Model)); ok {
		return m.billed(cfg, route, billing, price.At(time.Now()))
	}
	if billing.ListPrices != "" {
		lookup := route
		lookup.Spec, lookup.Model = billing.Name, bare(route.Model)
		if info, ok := m.Info(cfg, lookup); ok && info.Priced() {
			return devPrice(info), true
		}
	}
	return provider.Price{}, false
}

// The price at a share of it, as a vendor prices a tier: every rate scaled, those above its threshold too. false for a share or a rate
// that reads as no number
func scaledPrice(price provider.Price, share string) (provider.Price, bool) {
	by, ok := new(big.Rat).SetString(strings.TrimSpace(share))
	if !ok {
		return price, false
	}
	known := true
	scale := func(rate string) string {
		if rate == "" {
			return ""
		}
		r, ok := new(big.Rat).SetString(rate)
		if !ok {
			known = false
			return rate
		}
		text := strings.TrimRight(r.Mul(r, by).FloatString(10), "0")
		return strings.TrimSuffix(text, ".")
	}
	out := price
	out.Input, out.Output, out.CacheRead, out.CacheWrite, out.Request = scale(price.Input), scale(price.Output), scale(price.CacheRead),
		scale(price.CacheWrite), scale(price.Request)
	out.Until, out.Then = time.Time{}, nil
	if price.Above != nil {
		above, fine := scaledPrice(*price.Above, share)
		known = known && fine
		out.Above = &above
	}
	return out, known
}

func unknownCost(source string, notes ...string) Cost {
	return Cost{Status: "unknown", Source: source, Notes: notes}
}

// The price at the share of it the provider of the route bills at, as the settings of the provider say for a kind whose prices depend on
// them. false for a share that reads as no number
func (m *Models) billed(cfg *config.Config, route provider.Route, billing provider.Spec, price provider.Price) (provider.Price, bool) {
	if billing.Billed == nil {
		return price, true
	}
	share := billing.Billed(cfg.View(providerconfig.Key).View(route.Provider), route.Model)
	if share == "" {
		return price, true
	}
	return scaledPrice(price.At(time.Now()), share)
}

// tierPricing returns the price for a request that the tier served on the route, given the standard price found: the tier's price table
// when the kind has a table for the tier, the standard price scaled by the tier's share when the kind prices the tier as a share,
// otherwise the standard price, each at the provider's billing share. It returns false when the price is not known, with the reason when
// the kind has a table for the tier but not for the model.
func (m *Models) tierPricing(cfg *config.Config, route provider.Route, tier string, found pricing, ok bool) (pricing, bool, string) {
	billing := m.priceSpec(route)
	if tiers, has := billing.TierPrices[tier]; tier != "" && has {
		price, known := lookupPrice(tiers, bare(route.Model))
		if known {
			price, known = m.billed(cfg, route, billing, price)
		}
		if !known {
			word := tier
			if word == "fast" {
				word = "fast-mode"
			}
			return pricing{}, false, word + " pricing unavailable for model"
		}
		return pricing{price: price, source: FromPriceList, version: price.Version}, true, ""
	}
	if share, has := billing.TierShares[tier]; tier != "" && has && ok {
		scaled, known := scaledPrice(found.price.At(time.Now()), share)
		if !known {
			return pricing{}, false, tier + " pricing unavailable for model"
		}
		found.price = scaled
	}
	return found, ok, ""
}

// Price a request the tier served on the route bills at, as Cost prices it, at the moment, for showing beside the tier: nothing is fetched,
// so a price only the provider's own listing gives is not known here. The empty tier, and default or standard as an answer names the usual
// one, is the standard price
func (m *Models) TierPrice(cfg *config.Config, route provider.Route, tier string) (provider.Price, bool) {
	if m.Spec(route).Included {
		return provider.Price{}, false
	}
	standard, ok := m.ShownPrice(cfg, route, nil)
	found, ok, _ := m.tierPricing(cfg, route, tier, pricing{price: standard}, ok)
	return found.price.At(time.Now()), ok
}

// What one request on the route cost: its tokens at the model's prices, those of the tier that served it when it has its own, those past
// the price's threshold at the higher ones, a part the higher ones leave out not known
func (m *Models) Cost(ctx context.Context, cfg *config.Config, route provider.Route, usage provider.Usage) Cost {
	spec := m.Spec(route)
	if spec.Included {
		return Cost{USD: new(big.Rat), Status: "included", Source: FromNowhere, Label: "included", Version: "included-route", Notes: []string{IncludedNote}}
	}
	standard, ok := m.pricing(ctx, cfg, route)
	found, ok, why := m.tierPricing(cfg, route, usage.Tier, standard, ok)
	if why != "" {
		return unknownCost(FromPriceList, why)
	}
	if !ok {
		return unknownCost(FromNowhere)
	}
	price := found.price.At(time.Now())
	above := price.Above != nil && price.Threshold > 0 && usage.Prompt() > int64(price.Threshold)
	amount := new(big.Rat)
	parts := map[string]*big.Rat{}
	for _, bucket := range []struct {
		part        string
		tokens      int64
		rate, upper string
		note        string
	}{
		{"input", usage.Input, price.Input, aboveOf(price, func(p *provider.Price) string { return p.Input }), ""},
		{"output", usage.Output, price.Output, aboveOf(price, func(p *provider.Price) string { return p.Output }), ""},
		{"cache_read", usage.CacheRead, price.CacheRead, aboveOf(price, func(p *provider.Price) string { return p.CacheRead }),
			"cache-read pricing unavailable for route"},
		{"cache_write", usage.CacheWrite, price.CacheWrite, aboveOf(price, func(p *provider.Price) string { return p.CacheWrite }),
			"cache-write pricing unavailable for route"},
	} {
		rate, note := bucket.rate, bucket.note
		if above {
			rate, note = bucket.upper, "long-context pricing unavailable for model"
		}
		value, known := new(big.Rat).SetString(strings.TrimSpace(rate))
		if rate == "" || !known {
			if bucket.tokens != 0 {
				if note == "" {
					return unknownCost(found.source)
				}
				return unknownCost(found.source, note)
			}
			continue
		}
		part := new(big.Rat).Mul(big.NewRat(bucket.tokens, 1), value)
		part.Quo(part, big.NewRat(1_000_000, 1))
		amount.Add(amount, part)
		parts[bucket.part] = part
	}
	if request, known := new(big.Rat).SetString(strings.TrimSpace(price.Request)); price.Request != "" && known {
		amount.Add(amount, request)
		parts["request"] = request
	}
	cost := Cost{USD: amount, Parts: parts, Status: "estimated", Source: found.source, Label: CostLabel(amount),
		Version: cmp.Or(found.version, price.Version), Fetched: found.fetched, Notes: found.notes}
	if found.source == FromNowhere && amount.Sign() == 0 {
		cost.Status, cost.Label = "included", "included"
		cost.Notes = append(cost.Notes, IncludedNote)
	}
	return cost
}

func aboveOf(price provider.Price, field func(*provider.Price) string) string {
	if price.Above == nil {
		return ""
	}
	return field(price.Above)
}

// Amount as $0.00 for nothing, at four places below a cent and two above
func CostLabel(amount *big.Rat) string {
	if amount == nil || amount.Sign() == 0 {
		return "$0.00"
	}
	if amount.Cmp(big.NewRat(1, 100)) < 0 {
		if label := "~$" + fixed(amount, 4); label != "~$0.0000" {
			return label
		}
		return "~$<0.0001"
	}
	return "~$" + fixed(amount, 2)
}

// Decimal of an amount at the places, halves rounded to even
func fixed(r *big.Rat, places int) string {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil)
	scaled := new(big.Rat).Mul(r, new(big.Rat).SetInt(scale))
	num := new(big.Int).Abs(scaled.Num())
	quo, rem := new(big.Int).QuoRem(num, scaled.Denom(), new(big.Int))
	switch new(big.Int).Mul(rem, big.NewInt(2)).Cmp(scaled.Denom()) {
	case 1:
		quo.Add(quo, big.NewInt(1))
	case 0:
		if quo.Bit(0) == 1 {
			quo.Add(quo, big.NewInt(1))
		}
	}
	digits := quo.String()
	for len(digits) <= places {
		digits = "0" + digits
	}
	digits = digits[:len(digits)-places] + "." + digits[len(digits)-places:]
	if scaled.Sign() < 0 && quo.Sign() != 0 {
		digits = "-" + digits
	}
	return digits
}

// Count of tokens in digits grouped in thousands, empty when not known
func Tokens(n int64) string {
	if n <= 0 {
		return ""
	}
	return strs.Thousands(n)
}

// PerMillion returns a price for a million tokens as dollars, empty when the price is no number.
func PerMillion(price string) string {
	value, err := strconv.ParseFloat(strings.TrimSpace(price), 64)
	if err != nil {
		return ""
	}
	if value == 0 {
		return "free"
	}
	text := fmt.Sprintf("%.2f", value)
	if value < 0.01 {
		places := 3
		for places < 12 && math.RoundToEven(value*math.Pow(10, float64(places))) == 0 {
			places++
		}
		text = strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.*f", min(places+1, 12), value), "0"), ".")
	}
	return "$" + text
}
