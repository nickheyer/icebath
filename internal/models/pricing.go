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

// IncludedNote is the note for a cost that a subscription covers.
const IncludedNote = "subscription-included, no provider invoice for usage"

// The sources a price comes from.
const (
	// FromProvider is a price the provider's own listing states.
	FromProvider = "provider_models_api"
	// FromEndpoint is a price the models listing at an address no plugin lists for states. A guard does not trust it.
	FromEndpoint = "endpoint_models_api"
	// FromDev is a price the models.dev registry states.
	FromDev = "models.dev"
	// FromNowhere is the source of a price no source states.
	FromNowhere = "none"
)

// Cost is what a request cost, or the reason that is not known.
type Cost struct {
	// USD is nil when the cost is not known.
	USD *big.Rat
	// Parts has the USD for each priced part: input, output, cache_read, cache_write and request. It is nil when not known.
	Parts map[string]*big.Rat
	// Status is estimated, included or unknown.
	Status  string
	Source  string
	Label   string
	Version string
	Fetched time.Time
	Notes   []string
}

// Amount returns the cost in USD. It is 0 when the cost is not known.
func (c Cost) Amount() float64 {
	if c.USD == nil {
		return 0
	}
	f, _ := c.USD.Float64()
	return f
}

// pricing is the price of a route's model with its source, and the speed and service tiers the sources state for the model.
type pricing struct {
	price   provider.Price
	source  string
	version string
	fetched time.Time
	notes   []string
	modes   map[string]provider.Mode
}

// unpublished is the note for a cost when no source publishes the price.
const unpublished = "This model's price is not published by its provider or by models.dev."

// pricing returns the route model's price: an empty price for a subscription, the price the provider's listing states, otherwise the
// models.dev registry's price. network reads the listing when none is cached. ok is false when no source states a price, and the
// pricing still has the tiers the sources state.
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

// listPriced reports whether the models.dev registry's prices apply to the route: always, unless the route's kind bills at list prices
// only on its own domain and the route's address is not on that domain or a subdomain over https on port 443. The address origin comes
// from httpx.BaseOrigin, so an address without a scheme, with an unusable port or with no host is never on the domain.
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

// ShownPrice returns the route model's price for showing beside it, at this moment, the same price Cost bills at the standard tier.
// Nothing is fetched. ok is false when no source states a price.
func (m *Models) ShownPrice(cfg *config.Config, route provider.Route) (provider.Price, bool) {
	if m.Spec(route).Included {
		return provider.Price{}, false
	}
	found, ok := m.pricing(context.Background(), cfg, route, false)
	price := found.price.At(time.Now())
	// The long write price is the one Cost bills, so a keep-alive is weighed against the miss as it would be billed
	listed := (found.source == FromProvider || found.source == FromEndpoint) && price.Version != FromDev
	price.CacheWriteLong = longWrite(price, listed)
	if price.Above != nil {
		above := *price.Above
		above.CacheWriteLong = longWrite(above, listed)
		price.Above = &above
	}
	return price, ok
}

// scaledPrice returns the price scaled by a share, the way a vendor prices a tier. It scales every rate, including the rates above the
// threshold. It returns false when the share or a rate is not a number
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

// standardTiers are the names an answer gives the standard service tier.
var standardTiers = []string{"", "default", "standard", "auto", "on_demand"}

// tierPricing returns the price of a request that the tier served on the route, given the standard price found: the tier's own price when
// a source states one, otherwise the standard price scaled by the share the route's kind states for the tier. It returns false when the
// price is not known, with the reason when the tier's price is not published.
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

// TierPrice returns the price Cost bills for a request that the tier served on the route, at this moment, for showing beside the tier.
// Nothing is fetched. The empty tier, and the standard tier's names (default, standard, auto, on_demand), give the standard price.
func (m *Models) TierPrice(cfg *config.Config, route provider.Route, tier string) (provider.Price, bool) {
	if m.Spec(route).Included {
		return provider.Price{}, false
	}
	standard, ok := m.pricing(context.Background(), cfg, route, false)
	found, ok, _ := m.tierPricing(route, tier, standard, ok)
	return found.price.At(time.Now()), ok
}

// Cost returns the cost of one request on the route: its tokens at the model's prices, at the serving tier's prices when the tier has its
// own, and at the higher prices past the price's threshold. Cache writes kept an hour or longer take the long write price. A part without
// a stated price makes the cost unknown.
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
	// A listing's price, and not a models.dev price of a speed or service tier that a listed model takes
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

// longTier is the shortest prompt cache lifetime whose writes take the long write price
const longTier = "1h"

// longWrites returns the cache write tokens of one response that the reply or the request's declared lifetime puts at an hour or longer
func longWrites(writes provider.Writes) int64 {
	var long int64
	for _, tokens := range writes[slices.Index(provider.WriteTiers[:], longTier):] {
		long += max(tokens, 0)
	}
	return long
}

// longWrite returns the price of cache writes kept an hour or longer: the price the source states for them, otherwise the one write price
// of a provider's own listing, which bills a write the same whatever it is kept for, otherwise twice the input price, which the vendors'
// list prices bill a write kept an hour at. Empty when the price it needs is not known.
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
	return input.Mul(input, big.NewRat(2, 1)).RatString()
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

// fixed returns the amount as a decimal with the given places, rounding halves to even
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

// PerMillion returns a price for a million tokens in dollars, or an empty string when the price is not a number.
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
