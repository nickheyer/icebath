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
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const (
	// pricePage is the page that shows the prices of AWS's price list.
	pricePage = "https://aws.amazon.com/bedrock/pricing/"
	// priceOffers is the folder of AWS's public price list for Bedrock, one file for each region, read without a credential.
	priceOffers = "https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/AmazonBedrock/current/"
	// priceCache is the file in the profile's cache folder that saves the prices read, by region.
	priceCache = "bedrock_price_list.json"
	// priceRetry is the wait before a price list that could not be read is fetched again.
	priceRetry = time.Minute
	// priceWait is the time limit for reading one region's price list, which is a few megabytes long.
	priceWait = 2 * time.Minute
)

// tierShares gives the share of the model's standard price that a request a tier served costs: "Priority tier pricing is at 75% premium to
// Standard tier pricing" and "Flex tier pricing is at 50% discount to Standard tier pricing" (https://aws.amazon.com/bedrock/pricing/,
// fetched Dec 1, 2026). The price list's own tier prices come first.
var tierShares = map[string]string{"priority": "1.75", "flex": "0.5"}

// Price list tiers, under their Facts.Modes keys
const (
	standardTier = "standard"
	priorityTier = "priority"
	flexTier     = "flex"
	// globalScope prefixes the tier for the prices that apply to a cross-region global inference profile.
	globalScope = "global "
)

// PriceList holds the token prices that AWS's public price list states for the models Bedrock serves in one region, read at At.
type PriceList struct {
	At time.Time `json:"at"`
	// Version is the price list's publication date.
	Version string        `json:"version,omitempty"`
	Models  []PricedModel `json:"models,omitempty"`
}

// PricedModel has one model's prices from the price list. Keys are the model's names in the list, its model attribute and the model part
// in its usage types, each in lower case with only letters, digits and dots kept. Prices maps a tier to the price for a million tokens,
// with globalScope before the tier for global inference profile prices.
type PricedModel struct {
	Name   string                    `json:"name"`
	Vendor string                    `json:"vendor,omitempty"`
	Keys   []string                  `json:"keys"`
	Prices map[string]provider.Price `json:"prices"`
}

// ExtraModelName is the Facts.Extra key that an inference profile's row sets to the wrapped foundation model's name, which the price list
// may use for the model.
const ExtraModelName = "model_name"

// lists saves each profile's price list for each region, one read at a time.
var lists models.Reads[PriceList]

// Region returns a Bedrock route's region: its credential's region, otherwise the region in its address, otherwise us-east-1.
func Region(route provider.Route) string {
	return cmp.Or(route.Region, aws.EndpointRegion(route.BaseURL), "us-east-1")
}

// Prices returns the price list for the route's region. It is read from the profile's cache while it is younger than the settings' model
// list cache duration (an hour when that setting is not positive), otherwise from AWS. When AWS can't be read, the older saved list is
// used, and without one the list is empty.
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
			log.Debug().Err(err).Str("region", region).Msg("A region's Bedrock price list could not be read")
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
			log.Debug().Err(err).Str("region", region).Msg("A region's Bedrock price list could not be saved")
		}
		return read, keptFor
	})
}

// fetchPrices reads the region's price list from AWS now.
func fetchPrices(ctx context.Context, cfg *config.Config, region string) (PriceList, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, priceOffers+region+"/index.json", nil)
	if err != nil {
		return PriceList{}, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", provider.UserAgent("icebath-cli"))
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

// offer is the part of an AWS price list file that states token prices.
type offer struct {
	PublicationDate string `json:"publicationDate"`
	Products        map[string]struct {
		SKU        string         `json:"sku"`
		Attributes map[string]any `json:"attributes"`
	} `json:"products"`
	Terms struct {
		// OnDemand maps a product's SKU to its terms by their codes.
		OnDemand map[string]map[string]term `json:"OnDemand"`
	} `json:"terms"`
}

// term is one on-demand term for a product: its prices by their rate codes.
type term struct {
	PriceDimensions map[string]struct {
		Unit         string            `json:"unit"`
		PricePerUnit map[string]string `json:"pricePerUnit"`
	} `json:"priceDimensions"`
}

// errNoProducts is returned for a price list file that has no products or no on-demand terms.
var errNoProducts = errors.New("the price list has no products or no on-demand terms")

// readOffer reads the token prices in a region's price list file: on-demand input, output, cache read and cache write tokens at the
// standard, priority and flex tiers, in the region and for a global inference profile. Batch, provisioned throughput, model customization
// and media token prices are left out.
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

// usage is a product's usage type, read: the model part before the token kind, the kind (input, output, cache_read, cache_write or
// cache_write_long), and the tier, with globalScope before it for a global inference profile.
type usage struct {
	model, kind, tier string
}

// tokenWords maps the words that start a token kind in a usage type to the kind.
var tokenWords = []struct{ word, kind string }{{"-cache-read", "cache_read"}, {"-cache-write", "cache_write"},
	{"-input-token", "input"}, {"-output-token", "output"}}

// skipped lists the usage type words for prices that never apply to a chat request: batch, provisioned throughput, model customization,
// media tokens, 30 minute cache lives and other features.
var skipped = []string{"batch", "custom", "provisioned", "latency-optimized", "-image-", "-video-", "-audio-", "-document-", "grounding", "-30m"}

// tokenOf reads a product's usage type, such as USE1-vendor.model-a-mantle-input-tokens-priority. ok is false when the usage type does not
// price a chat request's tokens.
func tokenOf(usageType string) (usage, bool) {
	_, rest, ok := strings.Cut(usageType, "-")
	// A cache write kept an hour has its own price, read as the long write price wherever its word stands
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

// perMillion returns the USD price for a million tokens in a product's on-demand terms, from a price per thousand or per million tokens.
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

// normalized returns a name in lower case with only its letters, digits and dots, so a listed name such as "Model A 2.0" and a usage
// type's ModelA2.0 compare equal.
func normalized(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Match returns the prices that the list states for the model. It matches the model by the names its listing states: its id, its title, its
// canonical id (for an inference profile, the wrapped foundation model's id) and the wrapped model's name. A vendor that matches the
// listing's vendor decides between two models with one name. Match returns the standard price and the stated priority and flex prices, each
// the region's price when the list states it and the global inference profile's price otherwise. ok is false when the list does not
// state a price for the model.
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

// priceSource returns the prices that AWS's public price list states for the route's model.
func priceSource(ctx context.Context, cfg *config.Config, route provider.Route, facts provider.Facts) (provider.Price, map[string]provider.Price,
	bool) {
	return Prices(ctx, cfg, route, false).Match(facts)
}
