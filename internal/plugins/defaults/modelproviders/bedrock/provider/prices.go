package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

const (
	// pricePage is the AWS Bedrock pricing documentation URL.
	pricePage = "https://aws.amazon.com/bedrock/pricing/"
	// priceOffers is the base URL for AWS's public per-region Bedrock price lists.
	priceOffers = "https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/AmazonBedrock/current/"
	// priceCache is the cache filename for per-region Bedrock price lists.
	priceCache = "bedrock_price_list.json"
	// priceRetry is the cooldown before retrying after a failed price fetch.
	priceRetry = time.Minute
	// priceWait is the timeout for downloading a region's price list.
	priceWait = 2 * time.Minute
)

// tierShares defines fallback tier multipliers relative to standard pricing (per AWS Bedrock pricing, Dec 1, 2026), built on first use.
var tierShares = sync.OnceValue(func() map[string]string { return map[string]string{"priority": "1.75", "flex": "0.5"} })

// Price list tier keys under Facts.Modes.
const (
	standardTier = "standard"
	priorityTier = "priority"
	flexTier     = "flex"
	// globalScope prefixes tier keys for global inference profile pricing.
	globalScope = "global "
)

// PriceList stores token prices from AWS's public price list for one region.
type PriceList struct {
	At time.Time `json:"at"`
	// Version is the price list publication date.
	Version string        `json:"version,omitempty"`
	Models  []PricedModel `json:"models,omitempty"`
}

// PricedModel stores normalized lookup keys and per-tier prices for one model.
type PricedModel struct {
	Name   string                    `json:"name"`
	Vendor string                    `json:"vendor,omitempty"`
	Keys   []string                  `json:"keys"`
	Prices map[string]provider.Price `json:"prices"`
}

// ExtraModelName is the Facts.Extra key storing a wrapped foundation model's name.
const ExtraModelName = "model_name"

// lists deduplicates concurrent price list fetches per profile and region.
var lists models.Reads[PriceList]

// Region returns the route's AWS region, defaulting to us-east-1.
func Region(route provider.Route) string {
	return cmp.Or(route.Region, bedrockconfig.RegionOf(route.BaseURL), bedrockconfig.DefaultRegion)
}

// Prices returns the cached or freshly fetched PriceList for the route's region.
func Prices(ctx context.Context, cfg *config.Config, route provider.Route, fresh bool) PriceList {
	region := Region(route)
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", priceCache)
	keptFor := cfg.GetDuration(modelsconfig.KeptFor)
	if keptFor <= 0 {
		keptFor = time.Hour
	}
	return lists.Get(ctx, path+"\x00"+region, fresh, func(ctx context.Context) (PriceList, time.Duration) {
		saved, _ := fsx.ReadJSON[map[string]PriceList](path)
		kept, have := saved[region]
		if age := time.Since(kept.At); have && !fresh && age < keptFor {
			return kept, keptFor - age
		}
		read, err := fetchPrices(ctx, cfg, region)
		if err != nil {
			log.Debug().Err(err).Str("region", region).Msg("Failed to fetch Bedrock price list")
			return kept, priceRetry
		}
		err = fsx.UpdateJSON(path, 0o600, func(all *map[string]PriceList) error {
			if *all == nil {
				*all = map[string]PriceList{}
			}
			(*all)[region] = read
			return nil
		})
		if err != nil {
			log.Debug().Err(err).Str("region", region).Msg("Failed to write Bedrock price list cache")
		}
		return read, keptFor
	})
}

// fetchPrices downloads and parses the region's Bedrock price list from AWS.
func fetchPrices(ctx context.Context, cfg *config.Config, region string) (PriceList, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, priceOffers+region+"/index.json", nil)
	if err != nil {
		return PriceList{}, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", provider.UserAgent("icebath"))
	response, err := httpx.Client(cfg.Getenv, priceWait).Do(request)
	if err != nil {
		return PriceList{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return PriceList{}, fmt.Errorf("%s answered with HTTP status %d", request.URL, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 256<<20))
	if err != nil {
		return PriceList{}, err
	}
	return readOffer(data, time.Now())
}

// offer mirrors the subset of AWS price list JSON containing token prices.
type offer struct {
	PublicationDate string `json:"publicationDate"`
	Products        map[string]struct {
		SKU        string         `json:"sku"`
		Attributes map[string]any `json:"attributes"`
	} `json:"products"`
	Terms struct {
		// OnDemand maps product SKUs to rate-coded terms.
		OnDemand map[string]map[string]term `json:"OnDemand"`
	} `json:"terms"`
}

// term represents an on-demand pricing term with per-unit prices.
type term struct {
	PriceDimensions map[string]struct {
		Unit         string            `json:"unit"`
		PricePerUnit map[string]string `json:"pricePerUnit"`
	} `json:"priceDimensions"`
}

// errNoProducts indicates a price list missing products or on-demand terms.
var errNoProducts = errors.New("the price list is missing products or on-demand terms")

// readOffer parses on-demand token prices (standard, priority, and flex) from an AWS price list JSON payload.
func readOffer(data []byte, at time.Time) (PriceList, error) {
	var file offer
	if err := json.Unmarshal(data, &file); err != nil {
		return PriceList{}, err
	}
	if len(file.Products) == 0 || len(file.Terms.OnDemand) == 0 {
		return PriceList{}, errNoProducts
	}
	list := PriceList{At: at, Version: file.PublicationDate}
	found := map[string]int{}
	for _, sku := range slices.Sorted(maps.Keys(file.Products)) {
		product := file.Products[sku]
		text := func(key string) string {
			value, _ := product.Attributes[key].(string)
			return strings.TrimSpace(value)
		}
		token, ok := tokenOf(text("usagetype"))
		if !ok {
			continue
		}
		amount, ok := perMillion(file.Terms.OnDemand[cmp.Or(product.SKU, sku)])
		if !ok {
			continue
		}
		name := cmp.Or(text("model"), token.model)
		vendor := text("provider")
		group := normalized(name) + "\x00" + normalized(vendor)
		index, seen := found[group]
		if !seen {
			index = len(list.Models)
			found[group] = index
			list.Models = append(list.Models, PricedModel{Name: name, Vendor: vendor, Prices: map[string]provider.Price{}})
		}
		model := &list.Models[index]
		for _, key := range []string{normalized(name), normalized(token.model)} {
			if key != "" && !slices.Contains(model.Keys, key) {
				model.Keys = append(model.Keys, key)
			}
		}
		price := model.Prices[token.tier]
		field := map[string]*string{"input": &price.Input, "output": &price.Output, "cache_read": &price.CacheRead,
			"cache_write": &price.CacheWrite, "cache_write_long": &price.CacheWriteLong}[token.kind]
		if *field == "" {
			*field = amount
		}
		price.URL, price.Version = pricePage, "aws-price-list-"+file.PublicationDate
		model.Prices[token.tier] = price
	}
	return list, nil
}

// usage represents the parsed model, token kind, and tier from a product usage type.
type usage struct {
	model, kind, tier string
}

// tokenWords maps usage type substrings to token kinds.
var tokenWords = []struct{ word, kind string }{{"-cache-read", "cache_read"}, {"-cache-write", "cache_write"},
	{"-input-token", "input"}, {"-output-token", "output"}}

// skipped lists usage type substrings excluded from chat token pricing.
var skipped = []string{"batch", "custom", "provisioned", "latency-optimized", "-image-", "-video-", "-audio-", "-document-", "grounding", "-30m"}

// tokenOf parses a product usage type into a usage struct, returning false for non-chat tokens.
func tokenOf(usageType string) (usage, bool) {
	_, rest, ok := strings.Cut(usageType, "-")
	// One-hour cache writes use a separate pricing field regardless of -1h placement.
	long := false
	if i := strings.Index(strings.ToLower(rest), "-1h"); ok && i >= 0 {
		rest, long = rest[:i]+rest[i+len("-1h"):], true
	}
	lower := strings.ToLower(rest)
	if !ok || slices.ContainsFunc(skipped, func(word string) bool { return strings.Contains(lower, word) }) {
		return usage{}, false
	}
	at, kind := -1, ""
	for _, word := range tokenWords {
		if i := strings.Index(lower, word.word); i > 0 && (at < 0 || i < at) {
			at, kind = i, word.kind
		}
	}
	if at < 0 {
		return usage{}, false
	}
	if long {
		if kind != "cache_write" {
			return usage{}, false
		}
		kind = "cache_write_long"
	}
	model := rest[:at]
	if trimmed, cut := strings.CutSuffix(strings.ToLower(model), "-mantle"); cut {
		model = model[:len(trimmed)]
	}
	tier := standardTier
	switch tail := lower[at:]; {
	case strings.Contains(tail, "-priority"):
		tier = priorityTier
	case strings.Contains(tail, "-flex"):
		tier = flexTier
	}
	if strings.Contains(lower[at:], "global") {
		tier = globalScope + tier
	}
	return usage{model: model, kind: kind, tier: tier}, true
}

// perMillion extracts the USD price per million tokens from on-demand terms.
func perMillion(terms map[string]term) (string, bool) {
	for _, code := range slices.Sorted(maps.Keys(terms)) {
		dimensions := terms[code].PriceDimensions
		for _, rate := range slices.Sorted(maps.Keys(dimensions)) {
			dimension := dimensions[rate]
			scale := map[string]int64{"1k tokens": 1000, "1m tokens": 1}[strings.ToLower(strings.TrimSpace(dimension.Unit))]
			amount, ok := models.Rate(dimension.PricePerUnit["USD"])
			if scale == 0 || !ok {
				continue
			}
			text := strings.TrimRight(amount.Mul(amount, big.NewRat(scale, 1)).FloatString(10), "0")
			return cmp.Or(strings.TrimSuffix(text, "."), "0"), true
		}
	}
	return "", false
}

// normalized converts a model name to lowercase letters, digits, and dots for matching.
func normalized(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Match looks up standard, priority, and flex prices for a model, preferring matching vendor and regional over global rates.
func (l PriceList) Match(facts provider.Facts) (provider.Price, map[string]provider.Price, bool) {
	var names []string
	for _, name := range []any{facts.ID, facts.Title, facts.Canonical, facts.Extra[ExtraModelName]} {
		if text, _ := name.(string); normalized(text) != "" {
			names = append(names, normalized(text))
		}
	}
	var match *PricedModel
	for i := range l.Models {
		model := &l.Models[i]
		if !slices.ContainsFunc(model.Keys, func(key string) bool { return slices.Contains(names, key) }) {
			continue
		}
		if match == nil || normalized(model.Vendor) == normalized(facts.Vendor) && normalized(match.Vendor) != normalized(facts.Vendor) {
			match = model
		}
	}
	if match == nil {
		return provider.Price{}, nil, false
	}
	stated := func(tier string) (provider.Price, bool) {
		for _, key := range []string{tier, globalScope + tier} {
			if price, ok := match.Prices[key]; ok && (price.Input != "" || price.Output != "") {
				return price, true
			}
		}
		return provider.Price{}, false
	}
	standard, ok := stated(standardTier)
	tiers := map[string]provider.Price{}
	for _, tier := range []string{priorityTier, flexTier} {
		if price, ok := stated(tier); ok {
			tiers[tier] = price
		}
	}
	if !ok && len(tiers) == 0 {
		return provider.Price{}, nil, false
	}
	return standard, tiers, true
}

// priceSource resolves the AWS price list prices for a route's model.
func priceSource(ctx context.Context, cfg *config.Config, route provider.Route, facts provider.Facts) (provider.Price, map[string]provider.Price,
	bool) {
	return Prices(ctx, cfg, route, false).Match(facts)
}
