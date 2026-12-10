package models

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	antigravityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/config"
	antigravitycredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Facts.Extra keys populated for Antigravity models.
const (
	// Variant model IDs keyed by reasoning effort.
	ExtraVariants = "variants"
	// Backend model enum names keyed by variant model ID.
	ExtraEnums = "model_enums"
	// Remaining quota fraction and RFC 3339 reset timestamp.
	ExtraRemaining = "remaining"
	ExtraResets    = "resets"
)

// Reasoning effort levels ordered from lowest to highest.
var ladder = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// Default thinking levels for models without explicit variants.
var thinkingLevels = []string{"minimal", "low", "medium", "high"}

// Model fields identifying the vendor, in priority order.
var makers = []struct{ key, prefix string }{{"modelProvider", "MODEL_PROVIDER_"}, {"apiProvider", "API_PROVIDER_"}}

// Model fields listing output modalities.
var outputKeys = []string{"outputModalities", "output_modalities"}

type lister struct{}

func Register(registry *models.Registry) {
	registry.Register(lister{})
}

func (lister) Kinds() []string { return []string{antigravityconfig.Name} }

// List fetches usable Antigravity models, returning false if unauthenticated or if the request fails.
func (lister) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if strings.TrimSpace(route.APIKey) == "" {
		return nil, false
	}
	api := antigravitycredentials.API(route.BaseURL, antigravitycredentials.Agent(route.Headers))
	payload, err := api.AvailableModels(models.Routed(ctx, env.Config, route), env.Config.Getenv, route.APIKey, route.Project)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to fetch Antigravity model list")
		return nil, false
	}
	rows := Catalog(payload, kinds(env.Host))
	return rows, len(rows) > 0
}

// kinds returns a lookup helper for provider specs by name or alias.
func kinds(host *models.Models) func(name string) (provider.Spec, bool) {
	if host == nil {
		return nil
	}
	return func(name string) (provider.Spec, bool) {
		spec := host.Spec(provider.Route{Spec: name})
		return spec, spec.Name != ""
	}
}

// Signs reports whether vendor's native provider uses the Anthropic Messages API and requires signed thought blocks.
func Signs(vendor string, kind func(name string) (provider.Spec, bool)) bool {
	if vendor = strings.TrimSpace(vendor); vendor == "" || kind == nil {
		return false
	}
	spec, ok := kind(vendor)
	return ok && spec.Mode == provider.ModeAnthropicMessages
}

// usable reports whether a listed model is enabled and accessible to the account.
func usable(model map[string]any) bool {
	for _, key := range []string{"disabled", "isInternal", "internal", "internalOnly"} {
		if on, _ := model[key].(bool); on {
			return false
		}
	}
	for _, key := range []string{"authorized", "available", "enabled", "public"} {
		if on, stated := model[key].(bool); stated && !on {
			return false
		}
	}
	if visibility, stated := model["visibility"].(string); stated && visibility != "PUBLIC" && visibility != "AUTHORIZED" {
		return false
	}
	return true
}

func number(v any) int {
	n, _ := v.(float64)
	return int(n)
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// Catalog converts a fetchAvailableModels response into sorted provider.Facts entries, grouping effort variants under one model.
func Catalog(payload map[string]any, kind func(name string) (provider.Spec, bool)) []provider.Facts {
	modelsOf, _ := payload["models"].(map[string]any)
	if len(modelsOf) == 0 {
		return nil
	}
	model := func(id string) (map[string]any, bool) {
		entry, ok := modelsOf[id].(map[string]any)
		return entry, ok && usable(entry)
	}
	grouped, _ := payload["groupedModels"].(map[string]any)
	member := map[string]string{}
	var rows []provider.Facts
	byID := map[string]int{}
	add := func(facts provider.Facts) {
		byID[facts.ID] = len(rows)
		rows = append(rows, facts)
	}
	groups := make([]string, 0, len(grouped))
	for name := range grouped {
		groups = append(groups, name)
	}
	slices.Sort(groups)
	for _, name := range groups {
		group, _ := grouped[name].(map[string]any)
		levels, _ := group["supportedThinkingLevels"].([]any)
		variants := map[string]any{}
		enums := map[string]any{}
		var first map[string]any
		var efforts []string
		for _, raw := range levels {
			level, _ := raw.(map[string]any)
			suffix := strings.ToLower(text(level["thinkingSuffix"]))
			if suffix == "" {
				continue
			}
			id := name + "-" + suffix
			entry, ok := model(id)
			if !ok || number(entry["maxOutputTokens"]) <= 0 {
				continue
			}
			variants[suffix], member[id] = id, name
			if enum := text(entry["model"]); enum != "" {
				enums[id] = enum
			}
			efforts = append(efforts, suffix)
			if first == nil {
				first = entry
			}
		}
		if len(variants) == 0 {
			continue
		}
		slices.SortStableFunc(efforts, func(a, b string) int { return slices.Index(ladder, a) - slices.Index(ladder, b) })
		facts := row(name, first, kind)
		facts.Title = strings.TrimSpace(strings.Split(cmp.Or(text(first["displayName"]), name), "(")[0])
		facts.Reasoning = provider.Reasoning{Known: true, Takes: true, Efforts: efforts, Default: efforts[len(efforts)-1]}
		if slices.Contains(efforts, "high") {
			facts.Reasoning.Default = "high"
		}
		facts.Extra[ExtraVariants], facts.Extra[ExtraEnums] = variants, enums
		quota(&facts, func(yield func(map[string]any) bool) {
			for _, raw := range variants {
				if entry, ok := model(raw.(string)); ok && !yield(entry) {
					return
				}
			}
		})
		add(facts)
	}
	ids := make([]string, 0, len(modelsOf))
	for id := range modelsOf {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		entry, ok := model(id)
		if _, grouped := member[id]; grouped || !ok {
			continue
		}
		facts := row(id, entry, kind)
		if enum := text(entry["model"]); enum != "" {
			facts.Extra[ExtraEnums] = map[string]any{id: enum}
		}
		quota(&facts, func(yield func(map[string]any) bool) { yield(entry) })
		add(facts)
	}
	order(rows, byID, member, payload)
	return rows
}

// row builds a provider.Facts entry for a model, configuring input/output modalities and reasoning capabilities.
func row(id string, entry map[string]any, kind func(name string) (provider.Spec, bool)) provider.Facts {
	facts := provider.Facts{ID: id, Title: cmp.Or(text(entry["displayName"]), id), Kind: "chat", Vendor: maker(entry),
		Window: number(entry["maxTokens"]), MaxOutput: number(entry["maxOutputTokens"]), Inputs: []string{"text"}, Outputs: []string{"text"},
		Tools: provider.Yes, Extra: map[string]any{}}
	facts.MaxInput = facts.Window
	if images, _ := entry["supportsImages"].(bool); images {
		facts.Inputs = append(facts.Inputs, "image")
	}
	if stated := outputs(entry); len(stated) > 0 {
		facts.Outputs = stated
		if slices.Contains(stated, "image") {
			facts.Kind = "image"
		}
	}
	thinks, _ := entry["supportsThinking"].(bool)
	switch {
	case !thinks:
		facts.Reasoning = provider.Reasoning{Known: true}
	case Signs(facts.Vendor, kind):
		facts.Reasoning = provider.Reasoning{Known: true, Takes: true, Budget: true}
	default:
		facts.Reasoning = provider.Reasoning{Known: true, Takes: true, Efforts: slices.Clone(thinkingLevels), Default: "high"}
	}
	return facts
}

// maker extracts the lowercase vendor name from modelProvider or apiProvider.
func maker(entry map[string]any) string {
	for _, field := range makers {
		name := strings.TrimPrefix(strings.ToUpper(text(entry[field.key])), field.prefix)
		if first, _, _ := strings.Cut(name, "_"); first != "" && first != "UNSPECIFIED" {
			return strings.ToLower(first)
		}
	}
	return ""
}

// outputs extracts lowercase output modalities from entry, or nil if absent.
func outputs(entry map[string]any) []string {
	for _, key := range outputKeys {
		list, _ := entry[key].([]any)
		var out []string
		for _, raw := range list {
			if name := strings.ToLower(text(raw)); name != "" && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// quota records the minimum remaining quota fraction and its reset time across variants.
func quota(facts *provider.Facts, entries func(yield func(map[string]any) bool)) {
	least, resets, stated := 1.0, "", false
	for entry := range entries {
		info, ok := entry["quotaInfo"].(map[string]any)
		if !ok {
			continue
		}
		left, _ := info["remainingFraction"].(float64)
		if !stated || left < least {
			least, resets, stated = left, text(info["resetTime"]), true
		}
	}
	if stated {
		facts.Extra[ExtraRemaining], facts.Extra[ExtraResets] = least, resets
	}
}

// order sorts models using agentModelSorts and marks the first model as default.
func order(rows []provider.Facts, byID map[string]int, member map[string]string, payload map[string]any) {
	var sorted []string
	sorts, _ := payload["agentModelSorts"].([]any)
	for _, raw := range sorts {
		sort, _ := raw.(map[string]any)
		groups, _ := sort["groups"].([]any)
		for _, g := range groups {
			group, _ := g.(map[string]any)
			ids, _ := group["modelIds"].([]any)
			for _, id := range ids {
				name := text(id)
				if owner, ok := member[name]; ok {
					name = owner
				}
				if _, listed := byID[name]; listed && !slices.Contains(sorted, name) {
					sorted = append(sorted, name)
				}
			}
		}
		break
	}
	rank := func(id string) int {
		if at := slices.Index(sorted, id); at >= 0 {
			return at
		}
		return len(sorted)
	}
	slices.SortStableFunc(rows, func(a, b provider.Facts) int {
		return cmp.Or(rank(a.ID)-rank(b.ID), strings.Compare(a.ID, b.ID))
	})
	for i := range rows {
		rows[i].Rank, rows[i].Default = i+1, i == 0
	}
}

// Variant resolves the backend model ID for effort, falling back to the model default or a single variant.
func Variant(facts provider.Facts, id, effort string) string {
	variants, _ := facts.Extra[ExtraVariants].(map[string]any)
	if len(variants) == 0 {
		return id
	}
	for _, want := range []string{effort, facts.Reasoning.Default} {
		if wire := text(variants[want]); wire != "" {
			return wire
		}
	}
	if len(variants) == 1 {
		for _, wire := range variants {
			if text(wire) != "" {
				return text(wire)
			}
		}
	}
	return id
}

// Enum returns the backend model enum name for id, or "" if unavailable.
func Enum(facts provider.Facts, id string) string {
	enums, _ := facts.Extra[ExtraEnums].(map[string]any)
	return text(enums[id])
}

// Remaining returns the remaining quota fraction and reset time, or false if unset.
func Remaining(facts provider.Facts) (float64, time.Time, bool) {
	left, stated := facts.Extra[ExtraRemaining].(float64)
	if !stated {
		return 0, time.Time{}, false
	}
	at, _ := time.Parse(time.RFC3339, text(facts.Extra[ExtraResets]))
	return left, at, true
}
