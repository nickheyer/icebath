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
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	azurefoundryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The Azure Retail Prices API is public and lists the price of every Azure meter, including the meters for Foundry's models.
const (
	retailURL     = "https://prices.azure.com/api/retail/prices"
	retailService = "Foundry Models"
	retailVersion = "azure-retail-prices"
	// retailCache is the file in the profile's cache folder that saves the meters, by region.
	retailCache = "azure_retail_prices.json"
	// retailPages limits the pages that one region read follows.
	retailPages = 100
	// retailRetry is the wait after a failed read before the API is asked again.
	retailRetry = time.Minute
)

// usRegion and euRegion are read when the provider's settings leave the region empty. The US region gives the Global and the US Data Zone
// meters, and the EU region gives the EU Data Zone meters. Every region lists the same Global meters.
const (
	usRegion = "eastus2"
	euRegion = "westeurope"
)

// MeterRow is one saved Azure Retail Prices API meter: its SKU and meter names, its product, its price in USD and the number of tokens
// that the price covers.
type MeterRow struct {
	SKU     string  `json:"sku"`
	Meter   string  `json:"meter"`
	Product string  `json:"product"`
	Price   float64 `json:"price"`
	Tokens  float64 `json:"tokens"`
}

// keptRegion is one region's meters in the cache file, with the time they were read.
type keptRegion struct {
	At   time.Time  `json:"at"`
	Rows []MeterRow `json:"rows"`
}

// reads caches each region's meters in this process and runs one read per region at a time.
var reads models.Reads[[]MeterRow]

// Want describes a deployment's billing meters. Deployment is global, zone or regional. Batch picks the batch meters for a batch
// deployment. No is set for a deployment that Azure bills by the hour rather than by the token.
type Want struct {
	Deployment string
	Batch      bool
	No         bool
}

// Prices returns the route model's prices from the Azure Retail Prices API: the standard price and a price for each tier in the meters,
// such as priority and flex. The deployment type comes from the provider's settings, then from the deployment list's SKU, then defaults
// to Global standard. The region comes from the provider's settings. Meters match the model that the deployment list gives for the
// deployment, then the deployment's own name. ok is false when no meter prices the model.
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

// SKUKey and VersionKey are the Facts.Extra keys that the deployment list fills for Prices: the deployment's SKU, such as GlobalStandard,
// and its model's version.
const (
	SKUKey     = "sku"
	VersionKey = "model_version"
)

// Wanted returns a deployment's billing meters. The Deployment type setting decides first, then the deployment list's SKU, then Global
// standard is the default.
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

// regionRows returns the region's token meters for Foundry's models. Saved meters are used while they are younger than the model list
// cache duration. Older meters are read again and saved. When a read fails, the saved meters are used, and nil is returned when there are
// none saved.
func regionRows(ctx context.Context, cfg *config.Config, region string) []MeterRow {
	if !regionName.MatchString(region) {
		log.Warn().Str("region", region).Msg("The Azure region setting is not a region name, so no Azure prices are read")
		return nil
	}
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", retailCache)
	fresh := cfg.GetDuration(modelsconfig.KeptFor)
	return reads.Get(ctx, path+"\x00"+region, false, func(ctx context.Context) ([]MeterRow, time.Duration) {
		all, err := fsx.ReadJSON[map[string]keptRegion](path)
		if err != nil {
			log.Debug().Err(err).Msg("The kept Azure retail prices could not be read")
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
			log.Debug().Err(err).Msg("The Azure retail prices could not be kept")
		}
		return rows, fresh
	})
}

// regionName matches an Azure region name, which the API filter quotes.
var regionName = regexp.MustCompile(`^[a-z0-9]+$`)

// fetchRetail reads the region's token meters for Foundry's models now, page by page. ok is false when a page could not be read or had an
// unknown shape, and the failure is logged.
func fetchRetail(ctx context.Context, cfg *config.Config, region string) ([]MeterRow, bool) {
	filter := "serviceName eq '" + retailService + "' and armRegionName eq '" + region + "'"
	next := retailURL + "?" + url.Values{"$filter": {filter}}.Encode()
	var rows []MeterRow
	for page := 0; next != "" && page < retailPages; page++ {
		reply, err := models.Request(ctx, cfg, "GET", next, map[string]string{"Accept": "application/json"}, nil, 20*time.Second)
		if err != nil {
			log.Debug().Err(err).Str("region", region).Msg("The Azure Retail Prices API could not be read")
			return nil, false
		}
		items, ok := reply["Items"].([]any)
		if !ok {
			log.Warn().Str("region", region).Msg("The Azure Retail Prices API answered without a list of meters, so its prices are not read")
			return nil, false
		}
		rows = append(rows, MeterRows(items)...)
		next, _ = reply["NextPageLink"].(string)
	}
	return rows, true
}

// MeterRows returns the token meters in Azure Retail Prices API items: consumption meters priced per thousand or per million tokens.
// Every other item is skipped.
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

// perTokens returns the token count in a unit of measure such as 1K or 1M. It returns 0 when the unit is not a token count: a bare count
// such as 1 or 100 counts images, requests or hours.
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

// These word tables sort the words in meter names: deployment type, tier, prompt length, and the counted tokens. Any other word is part
// of the model name.
var (
	deploymentWords = map[string]string{"gl": "global", "glbl": "global", "glb": "global", "global": "global", "dz": "zone", "dzone": "zone",
		"datazone": "zone", "rgnl": "regional", "regnl": "regional", "regional": "regional"}
	tierWords    = map[string]string{"pp": "priority", "priority": "priority", "fl": "flex", "flex": "flex", "std": "", "standard": "", "batch": "batch"}
	contextWords = map[string]string{"shortco": "short", "shco": "short", "longco": "long", "loco": "long"}
	inputWords   = map[string]bool{"inp": true, "inpt": true, "input": true}
	outputWords  = map[string]bool{"opt": true, "out": true, "outp": true, "outpt": true, "output": true}
	cachedWords  = map[string]bool{"cd": true, "cchd": true, "ccchd": true, "cached": true, "cache": true}
	writeWords   = map[string]bool{"wr": true, "write": true, "cdwr": true}
	longWrite    = map[string]bool{"12hr": true, "12h": true, "cdwr12h": true}
	noiseWords   = map[string]bool{"tokens": true, "token": true, "1m": true, "1k": true}
)

// meter is the meaning of a meter name: its model part, deployment type, tier, prompt length, counted tokens, and whether it prices a
// cache write that lasts longer than the default.
type meter struct {
	model, deployment, tier, context, counts string
	longWrite                                bool
}

// read returns the meaning of the meter's SKU name. ok is false when the name does not say which tokens the meter counts.
func read(row MeterRow) (meter, bool) {
	name := cmp.Or(row.SKU, row.Meter)
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r == ' ' || r == '-' || r == '_' || r == ',' })
	var m meter
	var model []string
	var input, output, cached, write bool
	for _, word := range words {
		if deployment, ok := deploymentWords[word]; ok {
			m.deployment = deployment
			continue
		}
		if tier, ok := tierWords[word]; ok {
			m.tier = tier
			continue
		}
		if length, ok := contextWords[word]; ok {
			m.context = length
			continue
		}
		switch {
		case inputWords[word]:
			input = true
		case outputWords[word]:
			output = true
		case cachedWords[word]:
			cached = true
		case writeWords[word]:
			write = true
		case longWrite[word]:
			write, m.longWrite = true, true
		case noiseWords[word]:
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

// squeeze returns the text in lower case with only its letters and digits. Model names and meter model parts are compared in this form.
func squeeze(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// These match grades rank a meter against a model name, best first: a meter for the model's known version, a meter for the bare model,
// and a meter for an unknown version.
const (
	matchVersion = iota
	matchBare
	matchLoose
	matchNone
)

// match grades how well the meter's model part matches the model name, and returns the version digits that follow the name in the meter.
// A meter can give the full name, or the name without a leading word that its product title contains, because a product titled after a
// model line can leave the line out of its meter names. The version is the digits at the end of the model's known version.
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

// cores returns the model name forms that a meter can use: the squeezed name, and the name without a leading word of two letters or more
// that the product title contains.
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

// Priced returns the prices that the meters give the first matching name: the standard price for the wanted deployment type, and a price
// for each other tier in the meters. When a model has separate meters for short and long prompts, the short prompt meters set the price,
// because the meters do not give the prompt length that separates them. ok is false when no meter for the wanted type prices the model's
// input or output.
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

// pricedAs returns the prices that the meters give one name, using Priced's rules.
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
	// Meters for unknown versions are used only when they all give the same version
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

// perMillion returns the meter's price per million tokens as decimal text.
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
