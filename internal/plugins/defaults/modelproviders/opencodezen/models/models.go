package models

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/models"
	opencodezenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Register registers the OpenCode Zen and OpenCode Go model listings.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: opencodezenconfig.ZenName, Read: Read})
	registry.Register(models.Listing{Provider: opencodezenconfig.GoName, Read: Read})
}

// relay is the placeholder vendor name used by OpenCode listings instead of the model's creator.
const relay = "opencode"

// Read parses an OpenCode model listing entry into facts (APIs, token limits, capabilities, modalities, and pricing).
// Unexpected field shapes are logged and ignored.
func Read(item map[string]any, facts *provider.Facts) {
	if strings.EqualFold(facts.Vendor, relay) {
		facts.Vendor = ""
	}
	if canonical, _ := item["canonical_id"].(string); facts.Canonical == "" {
		facts.Canonical = strings.TrimSpace(canonical)
	}
	facts.Inputs, facts.Outputs = media(facts.Inputs), media(facts.Outputs)
	limits, limited := item["limit"].(map[string]any)
	if limited {
		facts.Window = cmp.Or(models.Positive(limits["context"]), facts.Window)
		facts.MaxInput = cmp.Or(models.Positive(limits["input"]), facts.MaxInput)
		facts.MaxOutput = cmp.Or(models.Positive(limits["output"]), facts.MaxOutput)
	}
	// Parse per-modality pricing when structured under cost.text; other layouts leave existing pricing intact.
	if cost, priced := item["cost"].(map[string]any); priced {
		if _, layout := cost["text"].(map[string]any); layout {
			facts.Price = price(cost)
		}
	}
	apis(item, facts)
	switch capabilities := item["capabilities"].(type) {
	case map[string]any:
		abilities(capabilities, facts)
	case nil:
	default:
		log.Debug().Str("model", facts.ID).Msg("ignoring non-object capabilities in OpenCode listing row")
	}
}

// media normalizes MIME types into deduplicated modality names (e.g., "image/png" -> "image", "application/pdf" -> "pdf").
func media(names []string) []string {
	out := names[:0:0]
	for _, name := range names {
		if kind, sub, typed := strings.Cut(name, "/"); typed {
			name = kind
			if kind == "application" {
				name = sub
			}
		}
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// apis populates supported APIs (prioritizing recommended_api) and sets the reasoning field from the first entry that specifies one.
func apis(item map[string]any, facts *provider.Facts) {
	served, ok := item["api"].(map[string]any)
	if !ok {
		if item["api"] != nil {
			log.Debug().Str("model", facts.ID).Msg("ignoring non-object api field in OpenCode listing row")
		}
		return
	}
	names := slices.Sorted(maps.Keys(served))
	if lead, _ := item["recommended_api"].(string); lead != "" {
		if at := slices.Index(names, lead); at > 0 {
			names = slices.Insert(slices.Delete(names, at, at+1), 0, lead)
		}
	}
	for _, name := range names {
		api := apiOf(name)
		if api == "" {
			continue
		}
		if !slices.Contains(facts.APIs, api) {
			facts.APIs = append(facts.APIs, api)
		}
		entry, _ := served[name].(map[string]any)
		compatibility, _ := entry["compatibility"].(map[string]any)
		if field, _ := compatibility["reasoning_field"].(string); facts.Reasoning.Carrier == "" && strings.TrimSpace(field) != "" {
			facts.Reasoning.Carrier = strings.TrimSpace(field)
		}
	}
}

// apiOf maps an OpenCode API identifier (such as "chat-completions" or "generate-content") to a supported APIMode.
func apiOf(name string) provider.APIMode {
	return cmp.Or(provider.APIOfEndpoint(strings.ReplaceAll(name, "-", "/")), provider.APIOfEndpoint(strings.ReplaceAll(name, "-", "")))
}

// abilities extracts tool, structured output, temperature, caching, and reasoning flags from capabilities.
func abilities(capabilities map[string]any, facts *provider.Facts) {
	if tools, ok := capabilities["tools"].(map[string]any); ok {
		if supported, ok := tools["supported"].(bool); ok {
			facts.Tools = provider.TriOf(supported)
		}
	}
	if structured, ok := capabilities["structured_output"].(bool); ok {
		facts.Structured = provider.TriOf(structured)
	}
	if temperature, ok := capabilities["temperature"].(bool); ok {
		facts.Temperature = provider.TriOf(temperature)
	}
	if cache, ok := capabilities["cache"].(map[string]any); ok {
		switch explicit := cache["explicit"].(type) {
		case map[string]any:
			facts.Caching = provider.Yes
		case bool:
			facts.Caching = provider.TriOf(explicit)
		case nil:
			facts.Caching = provider.No
		}
	}
	if stated, ok := capabilities["reasoning"].(map[string]any); ok {
		reasoning(stated, &facts.Reasoning)
	}
}

// reasoning parses reasoning support, effort levels, toggle capability, token budget support, and default effort.
func reasoning(stated map[string]any, r *provider.Reasoning) {
	efforts := lowerStrings(stated["effort"])
	toggle, switched := stated["toggle"].(bool)
	_, budgeted := stated["budget"].(map[string]any)
	supported, hasSupported := stated["supported"].(bool)
	if !hasSupported && len(efforts) == 0 && !switched && !budgeted {
		return
	}
	r.Known = true
	r.Takes = supported || !hasSupported && (len(efforts) > 0 || toggle || budgeted)
	if len(efforts) > 0 {
		r.Efforts = efforts
	}
	if switched {
		r.Toggle = toggle
	}
	r.Budget = r.Budget || budgeted
	switch lead := stated["default"].(type) {
	case string:
		r.Default = cmp.Or(strings.ToLower(strings.TrimSpace(lead)), r.Default)
	case map[string]any:
		if kind, _ := lead["type"].(string); kind == "" || strings.EqualFold(kind, "effort") {
			value, _ := lead["value"].(string)
			r.Default = cmp.Or(strings.ToLower(strings.TrimSpace(value)), r.Default)
		}
	}
}

// lowerStrings extracts trimmed lowercase strings from a slice, skipping non-string entries.
func lowerStrings(value any) []string {
	list, _ := value.([]any)
	var out []string
	for _, raw := range list {
		if item, ok := raw.(string); ok && strings.TrimSpace(item) != "" {
			out = append(out, strings.ToLower(strings.TrimSpace(item)))
		}
	}
	return out
}

// rate stores per-million-token USD pricing for one direction (input or output), including cache read/write rates.
type rate struct{ price, read, write, long string }

// price builds text pricing from cost.text, applying the lowest context-size override as the tiered threshold price.
func price(cost map[string]any) *provider.Price {
	text, _ := cost["text"].(map[string]any)
	input, _ := text["input"].(map[string]any)
	output, _ := text["output"].(map[string]any)
	in, out := rateOf(input), rateOf(output)
	if in.price == "" && out.price == "" {
		return nil
	}
	stated := &provider.Price{Input: in.price, Output: out.price, CacheRead: in.read, CacheWrite: in.write, CacheWriteLong: in.long,
		Version: models.FromProvider}
	ins, outs := overrides(input), overrides(output)
	sizes := slices.Sorted(maps.Keys(ins))
	for size := range outs {
		if !slices.Contains(sizes, size) {
			sizes = append(sizes, size)
		}
	}
	if len(sizes) == 0 {
		return stated
	}
	size := slices.Min(sizes)
	above := *stated
	if r, ok := ins[size]; ok {
		above.Input, above.CacheRead, above.CacheWrite = cmp.Or(r.price, above.Input), cmp.Or(r.read, above.CacheRead), cmp.Or(r.write, above.CacheWrite)
		above.CacheWriteLong = cmp.Or(r.long, above.CacheWriteLong)
	}
	if r, ok := outs[size]; ok {
		above.Output = cmp.Or(r.price, above.Output)
	}
	stated.Threshold, stated.Above = size, &above
	return stated
}

// rateOf parses base and cache rates from a single input or output cost object.
func rateOf(stated map[string]any) rate {
	r := rate{price: amount(stated["price"])}
	if cache, ok := stated["cache"].(map[string]any); ok {
		r.read = amount(cache["read"])
		r.write, r.long = written(cache["write"])
	}
	return r
}

// written extracts the shortest-TTL cache write price and the shortest >=1h cache write price (long).
func written(value any) (write, long string) {
	lifetimes, ok := value.(map[string]any)
	if !ok {
		return amount(value), ""
	}
	var shortest, minLong time.Duration
	for _, lifetime := range slices.Sorted(maps.Keys(lifetimes)) {
		span, err := time.ParseDuration(strings.TrimSpace(lifetime))
		cost := amount(lifetimes[lifetime])
		if err != nil || cost == "" {
			continue
		}
		if write == "" || span < shortest {
			write, shortest = cost, span
		}
		if span >= time.Hour && (long == "" || span < minLong) {
			long, minLong = cost, span
		}
	}
	return write, long
}

// overrides extracts tiered rates keyed by prompt token threshold from single-condition context overrides.
func overrides(stated map[string]any) map[int]rate {
	out := map[int]rate{}
	list, _ := stated["overrides"].([]any)
	for _, raw := range list {
		override, _ := raw.(map[string]any)
		when, _ := override["when"].(map[string]any)
		if size, ok := past(when); ok {
			out[size] = rateOf(override)
		}
	}
	return out
}

// past returns the context token threshold when when has a single context condition (gt or gte).
func past(when map[string]any) (int, bool) {
	context, _ := when["context"].(map[string]any)
	if len(when) != 1 || len(context) != 1 {
		return 0, false
	}
	if size, ok := context["gt"].(float64); ok && size > 0 {
		return int(size), true
	}
	if size, ok := context["gte"].(float64); ok && size > 1 {
		return int(size) - 1, true
	}
	return 0, false
}

// amount formats a valid numeric price string, returning empty for non-numeric or invalid values.
func amount(value any) string {
	if _, ok := models.Rate(value); ok {
		return strings.TrimSpace(models.Scalar(value))
	}
	return ""
}
