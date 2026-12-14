package models

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// IncludedNote explains cost reporting for subscription-included routes.
const IncludedNote = "subscription-included, no provider invoice for usage"

// Pricing source identifiers.
const (
	// FromProvider indicates pricing from the provider's own model listing.
	FromProvider = "provider_models_api"
	// FromEndpoint indicates pricing from an unclaimed endpoint's /models listing (not trusted by guards).
	FromEndpoint = "endpoint_models_api"
	// FromDev indicates pricing from models.dev.
	FromDev = "models.dev"
	// FromNowhere indicates no pricing source is available.
	FromNowhere = "none"
)

// Cost contains the estimated request cost or why it could not be computed.
type Cost struct {
	// USD is nil when cost is unknown.
	USD *big.Rat
	// Parts breaks down USD by component (input, output, cache_read, cache_write, request).
	Parts map[string]*big.Rat
	// Status is "estimated", "included", or "unknown".
	Status  string
	Source  string
	Label   string
	Version string
	Fetched time.Time
	Notes   []string
}

// Amount returns the cost in USD, or 0 if unknown.
func (c Cost) Amount() float64 {
	if c.USD == nil {
		return 0
	}
	f, _ := c.USD.Float64()
	return f
}

// pricing stores resolved per-million-token pricing, source metadata, and tier modes.
type pricing struct {
	price   provider.Price
	source  string
	version string
	fetched time.Time
	notes   []string
	modes   map[string]provider.Mode
}

// unpublished is the cost note when neither the provider nor models.dev publishes pricing.
const unpublished = "This model's price is not published by its provider or by models.dev."

// pricing resolves model pricing from subscription status, provider listing, or models.dev.
func (m *Models) pricing(ctx context.Context, cfg *config.Config, route provider.Route, network bool) (pricing, bool) {
	spec := m.Spec(route)
	if spec.Included {
		return pricing{source: FromNowhere, version: "included-route"}, true
	}
	if strings.TrimSpace(route.Model) == "" {
		return pricing{}, false
	}
	var rows []provider.Facts
	endpoint := false
	if network {
		read := m.listing(ctx, cfg, route, false)
		rows, endpoint = read.rows, read.endpoint
	} else {
		rows, _ = m.kept(cfg, route)
		s := m.of(cfg)
		endpoint = s.keptListings(s.file(listingCache))[listingKey(route)].Endpoint
	}
	var row *provider.Facts
	if found, ok := Find(rows, route.Model); ok {
		row = &found
	}
	facts := m.merged(ctx, cfg, route, row, false)
	found := pricing{modes: facts.Modes}
	if row != nil && row.Price != nil {
		found.price, found.source, found.version, found.fetched = *row.Price, FromProvider, route.Spec+"-models-api", time.Now()
		if endpoint {
			found.source, found.version = FromEndpoint, "openai-compatible-models-api"
		}
		if spec.Aggregator && !endpoint {
			found.notes = []string{spec.Label() + " cost is estimated from the models API until reconciled."}
		}
		return found, true
	}
	if !listPriced(route, spec) {
		return found, false
	}
	for _, id := range []string{route.Model, facts.Canonical} {
		if registered, ok := m.devFacts(cfg, route, id); ok && id != "" && registered.Price != nil {
			found.price, found.source, found.version, found.fetched = *registered.Price, FromDev, FromDev, time.Now()
			return found, true
		}
	}
	return found, false
}

// listPriced reports whether models.dev list pricing applies to route, enforcing HTTPS port 443 domain matching when Spec.ListPrices is set.
func listPriced(route provider.Route, spec provider.Spec) bool {
	domain := strings.ToLower(strings.TrimSpace(spec.ListPrices))
	if domain == "" || route.BaseURL == "" {
		return true
	}
	origin := httpx.BaseOrigin(route.BaseURL)
	if origin.Scheme != "https" || origin.Port != 443 {
		return false
	}
	return origin.Host == domain || strings.HasSuffix(origin.Host, "."+domain)
}

// ShownPrice returns the standard-tier display price for route without making network requests.
func (m *Models) ShownPrice(cfg *config.Config, route provider.Route) (provider.Price, bool) {
	if m.Spec(route).Included {
		return provider.Price{}, false
	}
	found, ok := m.pricing(context.Background(), cfg, route, false)
	price := found.price.At(time.Now())
	// Populate CacheWriteLong using the same rate rules as Cost.
	listed := (found.source == FromProvider || found.source == FromEndpoint) && price.Version != FromDev
	price.CacheWriteLong = longWrite(price, listed)
	if price.Above != nil {
		above := *price.Above
		above.CacheWriteLong = longWrite(above, listed)
		price.Above = &above
	}
	return price, ok
}

// scaledPrice multiplies all rates in price (including long-context rates) by share.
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
	out.Input, out.Output, out.CacheRead, out.CacheWrite, out.CacheWriteLong, out.Request = scale(price.Input), scale(price.Output),
		scale(price.CacheRead), scale(price.CacheWrite), scale(price.CacheWriteLong), scale(price.Request)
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

// standardTiers lists tier names treated as the standard pricing tier.
var standardTiers = []string{"", "default", "standard", "auto", "on_demand"}

// tierPricing resolves pricing for tier using model modes or provider TierShares.
func (m *Models) tierPricing(route provider.Route, tier string, found pricing, ok bool) (pricing, bool, string) {
	tier = strings.ToLower(strings.TrimSpace(tier))
	if slices.Contains(standardTiers, tier) {
		return found, ok, ""
	}
	if mode, has := found.modes[tier]; has && mode.Price != nil {
		found.price, found.version = *mode.Price, cmp.Or(mode.Price.Version, found.version)
		if found.source == "" || found.source == FromNowhere {
			found.source = FromDev
		}
		return found, true, ""
	}
	if share, has := m.Spec(route).TierShares[tier]; has && ok {
		scaled, known := scaledPrice(found.price.At(time.Now()), share)
		if !known {
			return pricing{}, false, tier + " tier pricing is not published for this model"
		}
		found.price = scaled
		return found, true, ""
	}
	if !ok {
		return found, false, ""
	}
	return pricing{}, false, tier + " tier pricing is not published for this model"
}

// TierPrice returns the current display price for tier without making network requests.
func (m *Models) TierPrice(cfg *config.Config, route provider.Route, tier string) (provider.Price, bool) {
	if m.Spec(route).Included {
		return provider.Price{}, false
	}
	standard, ok := m.pricing(context.Background(), cfg, route, false)
	found, ok, _ := m.tierPricing(route, tier, standard, ok)
	return found.price.At(time.Now()), ok
}

// Cost computes the USD cost of usage on route, applying tier pricing, long-context thresholds, and 1h+ cache write rates.
func (m *Models) Cost(ctx context.Context, cfg *config.Config, route provider.Route, usage provider.Usage) Cost {
	spec := m.Spec(route)
	if spec.Included {
		return Cost{USD: new(big.Rat), Status: "included", Source: FromNowhere, Label: "included", Version: "included-route", Notes: []string{IncludedNote}}
	}
	standard, ok := m.pricing(ctx, cfg, route, true)
	found, ok, why := m.tierPricing(route, usage.Tier, standard, ok)
	if why != "" {
		return unknownCost(cmp.Or(found.source, standard.source, FromNowhere), why)
	}
	if !ok {
		return unknownCost(FromNowhere, unpublished)
	}
	price := found.price.At(time.Now())
	above := price.Above != nil && price.Threshold > 0 && usage.Prompt() > int64(price.Threshold)
	// Use provider-listed cache write semantics unless pricing came from a models.dev tier mode.
	listed := (found.source == FromProvider || found.source == FromEndpoint) && price.Version != FromDev
	long := min(longWrites(usage.Writes), max(usage.CacheWrite, 0))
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
		{"cache_write", usage.CacheWrite - long, price.CacheWrite, aboveOf(price, func(p *provider.Price) string { return p.CacheWrite }),
			"cache-write pricing unavailable for route"},
		{"cache_write", long, longWrite(price, listed), aboveOf(price, func(p *provider.Price) string { return longWrite(*p, listed) }),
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
		if prior, priced := parts[bucket.part]; priced {
			prior.Add(prior, part)
		} else {
			parts[bucket.part] = part
		}
	}
	if request, known := new(big.Rat).SetString(strings.TrimSpace(price.Request)); price.Request != "" && known {
		amount.Add(amount, request)
		parts["request"] = request
	}
	return Cost{USD: amount, Parts: parts, Status: "estimated", Source: found.source, Label: CostLabel(amount),
		Version: cmp.Or(found.version, price.Version), Fetched: found.fetched, Notes: found.notes}
}

func aboveOf(price provider.Price, field func(*provider.Price) string) string {
	if price.Above == nil {
		return ""
	}
	return field(price.Above)
}

// longTier is the minimum prompt-cache lifetime billed at the long cache-write rate.
const longTier = "1h"

// longWrites sums cache write tokens with a lifetime of 1h or longer.
func longWrites(writes provider.Writes) int64 {
	var long int64
	for _, tokens := range writes[slices.Index(provider.WriteTiers[:], longTier):] {
		long += max(tokens, 0)
	}
	return long
}

// longWrite returns the rate for 1h+ cache writes: explicit rate, provider listing single rate, or 2x input rate.
func longWrite(price provider.Price, listed bool) string {
	switch {
	case strings.TrimSpace(price.CacheWriteLong) != "":
		return price.CacheWriteLong
	case listed:
		return price.CacheWrite
	}
	input, ok := new(big.Rat).SetString(strings.TrimSpace(price.Input))
	if !ok {
		return ""
	}
	doubled := new(big.Rat).Mul(input, big.NewRat(2, 1))
	return cmp.Or(strings.TrimSuffix(strings.TrimRight(doubled.FloatString(12), "0"), "."), "0")
}

// CostLabel formats an amount as "$0.00" or "~$..." with 4 decimals below one cent and 2 above.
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

// fixed formats r to places decimal places using round-half-to-even.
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

// Tokens formats a positive token count with thousands separators, or "" otherwise.
func Tokens(n int64) string {
	if n <= 0 {
		return ""
	}
	return strs.Thousands(n)
}

// PerMillion formats a per-million price string as "$...", "free", or "".
func PerMillion(price string) string {
	trimmed := strings.TrimSpace(price)
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		r, ok := new(big.Rat).SetString(trimmed)
		if !ok {
			return ""
		}
		value, _ = r.Float64()
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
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
