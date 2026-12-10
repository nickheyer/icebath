package models

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/models"
	huggingfaceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Extra keys a listed row carries, for the API note.
const (
	// ExtraProviders is the list of inference providers that serve the model live.
	ExtraProviders = "providers"
	// ExtraProvider is the serving inference provider in a provider row, and ExtraProviderName is its display name.
	ExtraProvider     = "provider"
	ExtraProviderName = "provider_name"
	// ExtraQuantization is the weight format the provider serves, such as fp8.
	ExtraQuantization = "quantization"
	// ExtraLatency is the provider's time to the first token in milliseconds, ExtraThroughput its tokens a second, and ExtraUptime its
	// share of the last day it was up, in percent.
	ExtraLatency    = "first_token_latency_ms"
	ExtraThroughput = "throughput"
	ExtraUptime     = "uptime_last_day_percent"
	// ExtraAuthor is true when the provider is the model's author.
	ExtraAuthor = "is_model_author"
	// ExtraReasoningOn is whether the model reasons when a request does not say.
	ExtraReasoningOn = "reasoning_default_enabled"
)

// listing reads the Hugging Face router's models listing.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

func (listing) Kinds() []string {
	return []string{huggingfaceconfig.Name}
}

// List returns every model the router lists. Each model's row states what all its live inference providers state in common, and a
// hidden row for each provider, under the router's id for that provider (the model id, a colon and the provider), states that
// provider's own window, output cap, abilities and price.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	items, ok := models.Fetch(ctx, env.Config, env.Route, "")
	if !ok {
		return nil, false
	}
	return Rows(items), true
}

// Rows returns the rows for the items in a router models reply: one for each model, followed by its providers' hidden rows.
func Rows(items []any) []provider.Facts {
	var rows []provider.Facts
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		facts, ok := models.Listed(item)
		if !ok {
			continue
		}
		rows = append(rows, Model(item, facts)...)
	}
	return rows
}

// served is the set of facts one inference provider states about a model it serves.
type served struct {
	name       string
	facts      provider.Facts
	tools      provider.Tri
	structured provider.Tri
	temperate  provider.Tri
}

// Model returns the facts for one listed model, given the generic reader's facts: the model's row, then a hidden row for each live
// provider.
func Model(item map[string]any, facts provider.Facts) []provider.Facts {
	// The router's ids are hub repositories.
	facts.Repo = facts.ID
	extra := map[string]any{}
	if reasoning, ok := item["reasoning"].(map[string]any); ok {
		if on, stated := reasoning["default_enabled"].(bool); stated {
			extra[ExtraReasoningOn] = on
		}
		facts.Reasoning.Toggle = slices.Contains(facts.Reasoning.Efforts, "none")
	}
	list, stated := item["providers"].([]any)
	var live []served
	for _, raw := range list {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if status := strings.ToLower(text(entry["status"])); status != "" && status != "live" {
			continue
		}
		if one, ok := serving(entry); ok {
			live = append(live, one)
		}
	}
	// The generic reader takes the first window and price anywhere in the item, which belong to one provider, so the model's window and
	// price come from every live provider below.
	facts.Window, facts.MaxOutput, facts.Price = 0, 0, nil
	if stated && len(live) == 0 {
		facts.Hidden = true
	}
	if len(live) > 0 {
		names := make([]string, 0, len(live))
		windows, outputs := make([]int, 0, len(live)), make([]int, 0, len(live))
		tools, structured, temperate := make([]provider.Tri, 0, len(live)), make([]provider.Tri, 0, len(live)), make([]provider.Tri, 0, len(live))
		prices := make([]*provider.Price, 0, len(live))
		for _, one := range live {
			names = append(names, one.name)
			windows, outputs = append(windows, one.facts.Window), append(outputs, one.facts.MaxOutput)
			tools, structured, temperate = append(tools, one.tools), append(structured, one.structured), append(temperate, one.temperate)
			prices = append(prices, one.facts.Price)
		}
		extra[ExtraProviders] = names
		// A request for the model may land on any live provider, so the model takes what every one of them takes.
		facts.Window, facts.MaxOutput = least(windows), least(outputs)
		facts.Tools, facts.Structured, facts.Temperature = common(tools), common(structured), common(temperate)
		facts.Price = same(prices)
	}
	if len(extra) > 0 {
		facts.Extra = extra
	}
	rows := []provider.Facts{facts}
	for _, one := range live {
		row := facts.Clone()
		row.ID, row.Canonical, row.Hidden, row.Default, row.Rank = facts.ID+":"+one.name, facts.ID, true, false, 0
		row.Window, row.MaxOutput, row.Price = one.facts.Window, one.facts.MaxOutput, one.facts.Price
		row.Tools, row.Structured, row.Temperature = one.tools, one.structured, one.temperate
		if one.facts.Reasoning.Known {
			row.Reasoning.Known, row.Reasoning.Takes = true, one.facts.Reasoning.Takes
		}
		row.Extra = one.facts.Extra
		rows = append(rows, row)
	}
	return rows
}

// serving returns what one provider entry states. ok is false when the entry has no provider.
func serving(entry map[string]any) (served, bool) {
	name := text(entry["provider"])
	if name == "" {
		return served{}, false
	}
	one := served{name: name}
	one.facts.Window, one.facts.MaxOutput = whole(entry["context_length"]), whole(entry["max_completion_tokens"])
	if tools, ok := entry["supports_tools"].(bool); ok {
		one.tools = provider.TriOf(tools)
	}
	if structured, ok := entry["supports_structured_output"].(bool); ok {
		one.structured = provider.TriOf(structured)
	}
	if parameters, ok := entry["supported_parameters"].([]any); ok {
		named := words(parameters)
		one.temperate = provider.TriOf(slices.Contains(named, "temperature"))
		if one.tools == provider.Unknown {
			one.tools = provider.TriOf(slices.Contains(named, "tools"))
		}
		if one.structured == provider.Unknown {
			one.structured = provider.TriOf(slices.Contains(named, "structured_outputs") || slices.Contains(named, "response_format"))
		}
		one.facts.Reasoning.Known = true
		one.facts.Reasoning.Takes = slices.Contains(named, "reasoning") || slices.Contains(named, "reasoning_effort") ||
			slices.Contains(named, "include_reasoning")
	}
	one.facts.Price = priced(entry)
	extra := map[string]any{ExtraProvider: name}
	if shown := text(entry["provider_name"]); shown != "" {
		extra[ExtraProviderName] = shown
	}
	if quantization := text(entry["quantization"]); quantization != "" {
		extra[ExtraQuantization] = quantization
	}
	for key, field := range map[string]string{ExtraLatency: "first_token_latency_ms", ExtraThroughput: "throughput", ExtraUptime: "uptime_last_day_percent"} {
		if n, ok := entry[field].(float64); ok {
			extra[key] = n
		}
	}
	if author, ok := entry["is_model_author"].(bool); ok {
		extra[ExtraAuthor] = author
	}
	one.facts.Extra = extra
	return one, true
}

// priced returns a provider's price in USD for a million tokens: zero for a free provider, nil when the entry does not state a price.
func priced(entry map[string]any) *provider.Price {
	if free, _ := entry["is_free"].(bool); free {
		return &provider.Price{Input: "0", Output: "0", Version: models.FromProvider}
	}
	pricing, _ := entry["pricing"].(map[string]any)
	amount := func(key string) string {
		if n, ok := pricing[key].(float64); ok && n >= 0 {
			return strconv.FormatFloat(n, 'f', -1, 64)
		}
		return ""
	}
	price := provider.Price{Input: amount("input"), Output: amount("output"), CacheRead: amount("input_cache_read"),
		CacheWrite: amount("input_cache_write"), CacheWriteLong: amount("input_cache_write_1h"), Version: models.FromProvider}
	if price.Input == "" && price.Output == "" {
		return nil
	}
	return &price
}

// least returns the smallest positive size, 0 when none is stated.
func least(sizes []int) int {
	out := 0
	for _, size := range sizes {
		if size > 0 && (out == 0 || size < out) {
			out = size
		}
	}
	return out
}

// common returns what every provider states alike, unknown when one does not state it or they differ.
func common(stated []provider.Tri) provider.Tri {
	if len(stated) == 0 || stated[0] == provider.Unknown {
		return provider.Unknown
	}
	for _, tri := range stated[1:] {
		if tri != stated[0] {
			return provider.Unknown
		}
	}
	return stated[0]
}

// same returns the price every provider states alike, nil when a provider does not state a price or the prices differ.
func same(prices []*provider.Price) *provider.Price {
	if len(prices) == 0 || prices[0] == nil {
		return nil
	}
	for _, price := range prices[1:] {
		if price == nil || *price != *prices[0] {
			return nil
		}
	}
	shared := *prices[0]
	return &shared
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// words returns the lower case texts in a decoded list.
func words(list []any) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		if word := strings.ToLower(text(item)); word != "" {
			out = append(out, word)
		}
	}
	return out
}

// whole returns a positive whole number from a decoded JSON number, 0 otherwise.
func whole(v any) int {
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}
