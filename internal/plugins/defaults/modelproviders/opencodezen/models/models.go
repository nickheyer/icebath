package models

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	opencodezenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Register registers the OpenCode Zen and OpenCode Go model listings.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: opencodezenconfig.ZenName, Read: Read})
	registry.Register(models.Listing{Provider: opencodezenconfig.GoName, Read: Read})
}

// Owner that OpenCode's listings give every model, which is the relay and not the model's maker
const relay = "opencode"

// Read takes the facts that an OpenCode listing item states in the relay's own layout: the APIs that serve the model with the recommended
// one first, its limits, its abilities and reasoning controls, the media it takes and gives, and its prices. A value with an unexpected
// shape is logged and gives nothing.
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
	// A cost by medium, the relay's own layout, decides the prices; a cost in another layout keeps the host's reading of it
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
		log.Debug().Str("model", facts.ID).Msg("An OpenCode listing row has capabilities that are not an object, so they were left out")
	}
}

// media returns the media a listing names by media type as the words the host uses, image for image/png and pdf for application/pdf,
// each once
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

// apis takes the APIs that the item lists the model under, the recommended one first, and the reply field that carries the model's
// reasoning on the first of them that names one
func apis(item map[string]any, facts *provider.Facts) {
	served, ok := item["api"].(map[string]any)
	if !ok {
		if item["api"] != nil {
			log.Debug().Str("model", facts.ID).Msg("An OpenCode listing row has APIs that are not an object, so they were left out")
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

// apiOf returns the API that the host sends which a listing's API name is, such as chat-completions or generate-content. Empty for an API
// the host does not send
func apiOf(name string) provider.APIMode {
	return cmp.Or(provider.APIOfEndpoint(strings.ReplaceAll(name, "-", "/")), provider.APIOfEndpoint(strings.ReplaceAll(name, "-", "")))
}

// abilities takes what the item's capabilities say the model does: tools, structured output, temperature, prompt cache markers and
// reasoning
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

// reasoning takes the reasoning controls a listing states: whether the model reasons, the efforts it takes, an on and off switch, a budget
// in tokens and the effort it uses when a request asks none
func reasoning(stated map[string]any, r *provider.Reasoning) {
	efforts := words(stated["effort"])
	toggle, switched := stated["toggle"].(bool)
	_, budgeted := stated["budget"].(map[string]any)
	supported, said := stated["supported"].(bool)
	if !said && len(efforts) == 0 && !switched && !budgeted {
		return
	}
	r.Known = true
	r.Takes = supported || !said && (len(efforts) > 0 || toggle || budgeted)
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

// words returns the lower case texts of a list, leaving out any that are not text
func words(value any) []string {
	list, _ := value.([]any)
	var out []string
	for _, raw := range list {
		if word, ok := raw.(string); ok && strings.TrimSpace(word) != "" {
			out = append(out, strings.ToLower(strings.TrimSpace(word)))
		}
	}
	return out
}

// rate is one side of a text cost in USD for a million tokens: its price, and for input the prices of reading the cache, writing it, and
// writing it to keep an hour or longer
type rate struct{ price, read, write, long string }

// price returns the item's text prices, with the prices of the smallest prompt size that an override names as the prices above that size.
// nil when the cost states no price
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

// rateOf returns the prices one side of a text cost states
func rateOf(stated map[string]any) rate {
	r := rate{price: amount(stated["price"])}
	if cache, ok := stated["cache"].(map[string]any); ok {
		r.read = amount(cache["read"])
		r.write, r.long = written(cache["write"])
	}
	return r
}

// written returns a cache write price: the price itself, or the price of the shortest cache lifetime that a price is given for. long is the
// price of the shortest lifetime of an hour or longer that a price is given for, empty when no such lifetime has one
func written(value any) (write, long string) {
	lifetimes, ok := value.(map[string]any)
	if !ok {
		return amount(value), ""
	}
	var shortest, held time.Duration
	for _, lifetime := range slices.Sorted(maps.Keys(lifetimes)) {
		span, err := time.ParseDuration(strings.TrimSpace(lifetime))
		cost := amount(lifetimes[lifetime])
		if err != nil || cost == "" {
			continue
		}
		if write == "" || span < shortest {
			write, shortest = cost, span
		}
		if span >= time.Hour && (long == "" || span < held) {
			long, held = cost, span
		}
	}
	return write, long
}

// overrides returns the prices of one side of a text cost past each prompt size that one of its overrides names as its only condition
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

// past returns the prompt size in tokens past which an override applies, for an override whose one condition is the prompt size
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

// amount returns a price given as a JSON number or as numeric text, empty for anything else and for a number that is no price
func amount(value any) string {
	if _, ok := models.Rate(value); ok {
		return strings.TrimSpace(models.Scalar(value))
	}
	return ""
}
