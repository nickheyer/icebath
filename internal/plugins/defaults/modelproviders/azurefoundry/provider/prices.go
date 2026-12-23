package provider

import (
	"cmp"
	"context"
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Azure Retail Prices API configuration for Foundry model meters.
const (
	retailURL     = "https://prices.azure.com/api/retail/prices"
	retailService = "Foundry Models"
	retailVersion = "azure-retail-prices"
	// retailCache stores cached retail prices by region in the profile cache directory.
	retailCache = "azure_retail_prices.json"
	// retailPages caps pagination when fetching meters for a region.
	retailPages = 100
	// retailRetry is the cooldown before retrying after a failed API fetch.
	retailRetry = time.Minute
)

// Default US and EU regions when the provider region setting is unset. Both include Global meters.
const (
	usRegion = "eastus2"
	euRegion = "westeurope"
)

// MeterRow represents one token meter from the Azure Retail Prices API.
type MeterRow struct {
	SKU     string  `json:"sku"`
	Meter   string  `json:"meter"`
	Product string  `json:"product"`
	Price   float64 `json:"price"`
	Tokens  float64 `json:"tokens"`
}

// keptRegion stores cached meters for one region with their fetch timestamp.
type keptRegion struct {
	At   time.Time  `json:"at"`
	Rows []MeterRow `json:"rows"`
}

// reads deduplicates concurrent retail price fetches per region.
var reads models.Reads[[]MeterRow]

// Want specifies the deployment type, batch mode, and whether billing is hourly rather than token-based.
type Want struct {
	Deployment string
	Batch      bool
	No         bool
}

// Prices returns the standard and tier prices for the route model from the Azure Retail Prices API, resolving deployment type from settings or SKU.
func Prices(ctx context.Context, cfg *config.Config, route provider.Route, facts provider.Facts) (provider.Price, map[string]provider.Price, bool) {
	settings := cfg.View(providerconfig.Key).View(route.Provider)
	chosen := strings.TrimSpace(settings.GetString(azurefoundryconfig.Deployment))
	want := Wanted(chosen, text(facts.Extra[SKUKey]))
	if want.No {
		return provider.Price{}, nil, false
	}
	region := strings.ToLower(strings.TrimSpace(settings.GetString(azurefoundryconfig.Region)))
	if region == "" {
		region = usRegion
		if chosen == azurefoundryconfig.ZoneEU {
			region = euRegion
		}
	}
	rows := regionRows(ctx, cfg, region)
	if len(rows) == 0 {
		return provider.Price{}, nil, false
	}
	return Priced(rows, []string{facts.Canonical, facts.ID}, text(facts.Extra[VersionKey]), want)
}

// SKUKey and VersionKey are the Facts.Extra keys set by deployment listing for pricing lookup.
const (
	SKUKey     = "sku"
	VersionKey = "model_version"
)

// Wanted determines billing meter criteria from the deployment setting or SKU, defaulting to Global standard.
func Wanted(setting, sku string) Want {
	switch setting {
	case azurefoundryconfig.Global:
		return Want{Deployment: "global"}
	case azurefoundryconfig.ZoneUS, azurefoundryconfig.ZoneEU:
		return Want{Deployment: "zone"}
	case azurefoundryconfig.Regional:
		return Want{Deployment: "regional"}
	}
	stated := strings.ToLower(sku)
	want := Want{Deployment: "global", Batch: strings.Contains(stated, "batch")}
	switch {
	case stated == "":
	case strings.Contains(stated, "provisioned"):
		want.No = true
	case strings.Contains(stated, "datazone"):
		want.Deployment = "zone"
	case strings.Contains(stated, "global"):
	case strings.Contains(stated, "standard"):
		want.Deployment = "regional"
	default:
		want.No = true
	}
	return want
}

// regionRows returns cached Foundry token meters for region, refreshing them if older than the model cache TTL.
func regionRows(ctx context.Context, cfg *config.Config, region string) []MeterRow {
	if !regionName().MatchString(region) {
		log.Warn().Str("region", region).Msg("Invalid Azure region setting; skipping retail price lookup")
		return nil
	}
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", retailCache)
	fresh := cfg.GetDuration(modelsconfig.KeptFor)
	return reads.Get(ctx, path+"\x00"+region, false, func(ctx context.Context) ([]MeterRow, time.Duration) {
		all, err := fsx.ReadJSON[map[string]keptRegion](path)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to read cached Azure retail prices")
		}
		kept, held := all[region]
		if age := time.Since(kept.At); held && age < fresh {
			return kept.Rows, fresh - age
		}
		rows, ok := fetchRetail(ctx, cfg, region)
		if !ok {
			return kept.Rows, retailRetry
		}
		err = fsx.UpdateJSON(path, 0o600, func(all *map[string]keptRegion) error {
			if *all == nil {
				*all = map[string]keptRegion{}
			}
			(*all)[region] = keptRegion{At: time.Now(), Rows: rows}
			return nil
		})
		if err != nil {
			log.Debug().Err(err).Msg("Failed to write Azure retail prices cache")
		}
		return rows, fresh
	})
}

// regionName validates Azure region identifiers used in the Retail Prices API filter, compiled on first use.
var regionName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9]+$`) })

// fetchRetail fetches all pages of Foundry token meters for region.
func fetchRetail(ctx context.Context, cfg *config.Config, region string) ([]MeterRow, bool) {
	filter := "serviceName eq '" + retailService + "' and armRegionName eq '" + region + "'"
	next := retailURL + "?" + url.Values{"$filter": {filter}}.Encode()
	var rows []MeterRow
	for page := 0; next != "" && page < retailPages; page++ {
		reply, err := models.Request(ctx, cfg, "GET", next, map[string]string{"Accept": "application/json"}, nil, 20*time.Second)
		if err != nil {
			log.Debug().Err(err).Str("region", region).Msg("Failed to fetch Azure Retail Prices API")
			return nil, false
		}
		items, ok := reply["Items"].([]any)
		if !ok {
			log.Warn().Str("region", region).Msg("Azure Retail Prices API response missing Items list; skipping prices")
			return nil, false
		}
		rows = append(rows, MeterRows(items)...)
		next, _ = reply["NextPageLink"].(string)
	}
	return rows, true
}

// MeterRows extracts consumption token meters priced per thousand or million tokens.
func MeterRows(items []any) []MeterRow {
	var rows []MeterRow
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if kind := text(item["type"]); kind != "" && !strings.EqualFold(kind, "Consumption") {
			continue
		}
		price, ok := item["retailPrice"].(float64)
		tokens := perTokens(text(item["unitOfMeasure"]))
		if !ok || price < 0 || tokens == 0 {
			continue
		}
		rows = append(rows, MeterRow{SKU: text(item["skuName"]), Meter: text(item["meterName"]), Product: text(item["productName"]), Price: price,
			Tokens: tokens})
	}
	return rows
}

// perTokens parses a token count unit (such as 1K or 1M), returning 0 for non-token units.
func perTokens(unit string) float64 {
	unit = strings.ToUpper(strings.TrimSpace(unit))
	var scale float64
	switch {
	case strings.HasSuffix(unit, "K"):
		scale, unit = 1e3, strings.TrimSuffix(unit, "K")
	case strings.HasSuffix(unit, "M"):
		scale, unit = 1e6, strings.TrimSuffix(unit, "M")
	default:
		return 0
	}
	count, err := strconv.ParseFloat(strings.TrimSpace(unit), 64)
	if err != nil || count <= 0 || math.IsInf(count, 0) || math.IsNaN(count) {
		return 0
	}
	return count * scale
}

// The meter name words below classify a meter, and unrecognized words form the model name.

// deploymentWord returns the deployment a meter name word names, or false if it names none.
func deploymentWord(word string) (string, bool) {
	switch word {
	case "gl", "glbl", "glb", "global":
		return "global", true
	case "dz", "dzone", "datazone":
		return "zone", true
	case "rgnl", "regnl", "regional":
		return "regional", true
	}
	return "", false
}

// tierWord returns the pricing tier a meter name word names, empty for the standard tier, or false if it names none.
func tierWord(word string) (string, bool) {
	switch word {
	case "pp", "priority":
		return "priority", true
	case "fl", "flex":
		return "flex", true
	case "std", "standard":
		return "", true
	case "batch":
		return "batch", true
	}
	return "", false
}

// contextWord returns the context length a meter name word names, or false if it names none.
func contextWord(word string) (string, bool) {
	switch word {
	case "shortco", "shco":
		return "short", true
	case "longco", "loco":
		return "long", true
	}
	return "", false
}

// meter represents the parsed fields of a retail price meter name.
type meter struct {
	model, deployment, tier, context, counts string
	longWrite                                bool
}

// read parses a MeterRow into a meter, returning false if the token type is unknown.
func read(row MeterRow) (meter, bool) {
	name := cmp.Or(row.SKU, row.Meter)
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r == ' ' || r == '-' || r == '_' || r == ',' })
	var m meter
	var model []string
	var input, output, cached, write bool
	for _, word := range words {
		if deployment, ok := deploymentWord(word); ok {
			m.deployment = deployment
			continue
		}
		if tier, ok := tierWord(word); ok {
			m.tier = tier
			continue
		}
		if length, ok := contextWord(word); ok {
			m.context = length
			continue
		}
		switch word {
		case "inp", "inpt", "input":
			input = true
		case "opt", "out", "outp", "outpt", "output":
			output = true
		case "cd", "cchd", "ccchd", "cached", "cache":
			cached = true
		case "wr", "write", "cdwr":
			write = true
		case "12hr", "12h", "cdwr12h":
			write, m.longWrite = true, true
		case "tokens", "token", "1m", "1k":
		default:
			model = append(model, word)
		}
	}
	switch {
	case write:
		m.counts = "cache_write"
	case cached && !output:
		m.counts = "cache_read"
	case input:
		m.counts = "input"
	case output:
		m.counts = "output"
	default:
		return meter{}, false
	}
	m.model = squeeze(strings.Join(model, ""))
	return m, m.model != ""
}

// squeeze normalizes text to lowercase letters and digits for model name comparison.
func squeeze(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Match ranks from best to worst: exact version match, bare model name, and ambiguous version match.
const (
	matchVersion = iota
	matchBare
	matchLoose
	matchNone
)

// match scores how well part matches name and returns any trailing version digits.
func match(name, product, part, version string) (int, string) {
	best, suffix := matchNone, ""
	for _, core := range cores(name, squeeze(product)) {
		rest, ok := strings.CutPrefix(part, core)
		switch {
		case !ok:
		case rest == "":
			if best > matchBare {
				best, suffix = matchBare, ""
			}
		case !digits(rest):
		case version != "" && len(rest) >= 4 && strings.HasSuffix(version, rest):
			best, suffix = matchVersion, rest
		case best > matchLoose:
			best, suffix = matchLoose, rest
		}
	}
	return best, suffix
}

// cores returns candidate model prefixes, including stripping a leading family word present in product.
func cores(name, product string) []string {
	name = squeeze(name)
	if name == "" {
		return nil
	}
	out := []string{name}
	for i, r := range name {
		if !unicode.IsLetter(r) {
			if lead := name[:i]; len(lead) >= 2 && strings.Contains(product, lead) {
				out = append(out, name[i:])
			}
			break
		}
	}
	return out
}

func digits(text string) bool {
	for _, r := range text {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return text != ""
}

// Priced returns standard and per-tier prices for the first matching model name, using short-context rates when split.
func Priced(rows []MeterRow, names []string, version string, want Want) (provider.Price, map[string]provider.Price, bool) {
	if want.No {
		return provider.Price{}, nil, false
	}
	version = strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, version)
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			continue
		}
		if standard, tiers, ok := pricedAs(rows, name, version, want); ok {
			return standard, tiers, true
		}
	}
	return provider.Price{}, nil, false
}

// pricedAs prices a single candidate model name using Priced's rules.
func pricedAs(rows []MeterRow, name, version string, want Want) (provider.Price, map[string]provider.Price, bool) {
	type found struct {
		meter meter
		row   MeterRow
	}
	var matched []found
	best, loose := matchNone, map[string]bool{}
	for _, row := range rows {
		m, ok := read(row)
		if !ok || m.deployment != want.Deployment {
			continue
		}
		how, suffix := match(name, row.Product, m.model, version)
		if how == matchNone || how > best {
			continue
		}
		if how < best {
			best, matched, loose = how, nil, map[string]bool{}
		}
		if how == matchLoose {
			loose[suffix] = true
		}
		matched = append(matched, found{m, row})
	}
	// Only accept an unknown-version match when all matched meters agree on a single version.
	if best == matchNone || best == matchLoose && len(loose) != 1 {
		return provider.Price{}, nil, false
	}
	prices := map[string]*provider.Price{}
	writes := map[string]bool{}
	for _, f := range matched {
		tier := f.meter.tier
		switch {
		case f.meter.context == "long":
			continue
		case want.Batch && tier != "batch", !want.Batch && tier == "batch":
			continue
		case tier == "batch":
			tier = ""
		}
		price := prices[tier]
		if price == nil {
			price = &provider.Price{URL: retailURL, Version: retailVersion}
			prices[tier] = price
		}
		amount := perMillion(f.row)
		switch f.meter.counts {
		case "input":
			price.Input = amount
		case "output":
			price.Output = amount
		case "cache_read":
			price.CacheRead = amount
		case "cache_write":
			if f.meter.longWrite {
				price.CacheWriteLong = amount
			}
			if !f.meter.longWrite || !writes[tier] {
				price.CacheWrite = amount
				writes[tier] = !f.meter.longWrite
			}
		}
	}
	standard, ok := prices[""]
	if !ok || standard.Input == "" && standard.Output == "" {
		return provider.Price{}, nil, false
	}
	tiers := map[string]provider.Price{}
	for tier, price := range prices {
		if tier != "" && (price.Input != "" || price.Output != "") {
			tiers[tier] = *price
		}
	}
	return *standard, tiers, true
}

// perMillion formats the meter price per million tokens as a decimal string.
func perMillion(row MeterRow) string {
	amount := math.Round(row.Price*1e6/row.Tokens*1e9) / 1e9
	return strconv.FormatFloat(amount, 'f', -1, 64)
}

func text(value any) string {
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}
