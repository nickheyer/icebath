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

// Facts.Extra keys a listed Antigravity model carries for the kind's hooks
const (
	// Ids the backend serves the model's variants under, by the effort each is: such as gemini-4-hydrogen-xhigh for xhigh
	ExtraVariants = "variants"
	// Enum names of the backend's models, by the id it serves them under, which a request's labels name
	ExtraEnums = "model_enums"
	// Share of the model's quota left and when it resets, as RFC 3339
	ExtraRemaining = "remaining"
	ExtraResets    = "resets"
)

// Efforts of thinking, weakest first, as the backend names its variants and levels
var ladder = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// Family of a model by its id: claude, gpt or gemini
func Family(id string) string {
	lower := strings.ToLower(id)
	switch {
	case strings.HasPrefix(lower, "claude"):
		return "claude"
	case strings.HasPrefix(lower, "gpt"):
		return "gpt"
	}
	return "gemini"
}

// Maker of a model by its family, as models.dev names it
func vendor(id string) string {
	switch Family(id) {
	case "claude":
		return "anthropic"
	case "gpt":
		return "openai"
	}
	return "google"
}

// What one model Antigravity serves is, as the listing gives it or this list holds it
type known struct {
	id, title      string
	window, output int
	levels         []string
	level          string
	budget         bool
	variants       map[string]string
}

// Models Antigravity serves a Google AI plan, for when its own listing can't be read
var served = []known{
	{id: "gemini-4-hydrogen", title: "Gemini 4 Hydrogen", window: 1_048_576, output: 65_536, levels: []string{"low", "medium", "high", "xhigh"},
		level: "xhigh", variants: map[string]string{"xhigh": "gemini-4-hydrogen-xhigh"}},
	{id: "gemini-4-neon", title: "Gemini 4 Neon", window: 1_048_576, output: 65_536, levels: []string{"low", "medium", "high", "xhigh"},
		level: "xhigh", variants: map[string]string{"xhigh": "gemini-4-neon-xhigh"}},
	{id: "gemini-4-argon", title: "Gemini 4 Argon", window: 1_048_576, output: 65_536, levels: []string{"low", "medium", "high"}, level: "high",
		variants: map[string]string{"high": "gemini-4-argon-high"}},
	{id: "gemini-4-carbon", title: "Gemini 4 Carbon", window: 1_048_576, output: 65_536, levels: []string{"low", "medium", "high"},
		level: "high", variants: map[string]string{"high": "gemini-4-carbon-high"}},
	{id: "claude-opus-5-5", title: "Claude Opus 5.5", window: 1_000_000, output: 128_000, levels: []string{"low", "medium", "high"},
		level: "high", variants: map[string]string{"high": "claude-opus-5-5-high"}},
	{id: "claude-sonnet-5-5", title: "Claude Sonnet 5.5", window: 1_000_000, output: 128_000, levels: []string{"low", "medium", "high"},
		level: "high", variants: map[string]string{"high": "claude-sonnet-5-5-high"}},
	{id: "claude-opus-4-6-thinking", title: "Claude Opus 4.6 Thinking", window: 200_000, output: 64_000, budget: true},
	{id: "claude-sonnet-4-6", title: "Claude Sonnet 4.6", window: 200_000, output: 64_000, budget: true},
	{id: "gemini-3.8-flash", title: "Gemini 3.8 Flash", window: 1_048_576, output: 65_536, levels: []string{"low", "medium", "high"},
		level: "high", variants: map[string]string{"high": "gemini-3.8-flash-high"}},
	{id: "gemini-3-flash", title: "Gemini 3 Flash", window: 1_048_576, output: 65_536, levels: []string{"minimal", "low", "medium", "high"},
		level: "high"},
	{id: "gemini-3.5-flash-lite", title: "Gemini 3.5 Flash-Lite", window: 1_048_576, output: 65_535,
		levels: []string{"minimal", "low", "medium", "high"}, level: "low"},
	{id: "gemini-3.1-flash-lite", title: "Gemini 3.1 Flash-Lite", window: 1_048_576, output: 65_535,
		levels: []string{"minimal", "low", "medium", "high"}, level: "low"},
	{id: "gpt-oss-120b", title: "GPT-OSS 120B", window: 114_000, output: 32_768, variants: map[string]string{"medium": "gpt-oss-120b-medium"}},
}

// Facts of a model as Antigravity serves it
func (k known) facts(rank int) provider.Facts {
	facts := provider.Facts{ID: k.id, Title: cmp.Or(k.title, k.id), Kind: "chat", Vendor: vendor(k.id), Window: k.window, MaxInput: k.window,
		MaxOutput: k.output, Rank: rank, Inputs: []string{"text", "image"}, Outputs: []string{"text"}, Tools: provider.Yes}
	switch {
	case len(k.levels) > 0:
		facts.Reasoning = provider.Reasoning{Known: true, Takes: true, Efforts: k.levels, Default: k.level}
	case k.budget:
		facts.Reasoning = provider.Reasoning{Known: true, Takes: true, Budget: true}
	default:
		facts.Reasoning = provider.Reasoning{Known: true}
	}
	if len(k.variants) > 0 {
		variants := map[string]any{}
		for effort, id := range k.variants {
			variants[effort] = id
		}
		facts.Extra = map[string]any{ExtraVariants: variants}
	}
	return facts
}

type lister struct{}

func Register(registry *models.Registry) {
	registry.Register(lister{})
}

// List gives the models the account may use as Antigravity lists them, or those it serves when its listing can't be read
func (lister) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != antigravityconfig.Name {
		return nil, false
	}
	if route.APIKey != "" {
		payload, err := antigravitycredentials.API(route.BaseURL, antigravitycredentials.Agent(route.Headers)).AvailableModels(models.Routed(ctx, env.Config, route), env.Config.Getenv,
			route.APIKey, route.Project)
		if err == nil {
			if rows := Catalog(payload); len(rows) > 0 {
				return rows, true
			}
		}
		log.Debug().Err(err).Msg("Antigravity's model list could not be read, so the models it serves are listed")
	}
	rows := make([]provider.Facts, 0, len(served))
	for i, model := range served {
		facts := model.facts(i + 1)
		facts.Default = i == 0
		rows = append(rows, facts)
	}
	return rows, true
}

// A model of fetchAvailableModels' answer
type listed struct {
	id      string
	payload map[string]any
}

// Whether the backend lets the account use a model of its listing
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

// Catalog reads fetchAvailableModels' answer: each group of variants as one model whose efforts pick them, each other model as it is, in
// the order the backend sorts them for an agent, with its sizes, its quota and what it takes
func Catalog(payload map[string]any) []provider.Facts {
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
		facts := row(name, first)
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
		facts := row(id, entry)
		if enum := text(entry["model"]); enum != "" {
			facts.Extra[ExtraEnums] = map[string]any{id: enum}
		}
		quota(&facts, func(yield func(map[string]any) bool) { yield(entry) })
		add(facts)
	}
	order(rows, byID, member, payload)
	return rows
}

// Facts of a model of the listing under the id given
func row(id string, entry map[string]any) provider.Facts {
	facts := provider.Facts{ID: id, Title: cmp.Or(text(entry["displayName"]), id), Kind: "chat", Vendor: vendor(id), Window: number(entry["maxTokens"]),
		MaxOutput: number(entry["maxOutputTokens"]), Inputs: []string{"text"}, Outputs: []string{"text"}, Tools: provider.Yes, Extra: map[string]any{}}
	facts.MaxInput = facts.Window
	if images, _ := entry["supportsImages"].(bool); images {
		facts.Inputs = append(facts.Inputs, "image")
	}
	if strings.Contains(strings.ToLower(id), "image") {
		facts.Kind, facts.Outputs = "image", []string{"image"}
	}
	thinks, _ := entry["supportsThinking"].(bool)
	switch {
	case !thinks:
		facts.Reasoning = provider.Reasoning{Known: true}
	case Family(id) == "claude":
		facts.Reasoning = provider.Reasoning{Known: true, Takes: true, Budget: true}
	default:
		levels := []string{"minimal", "low", "medium", "high"}
		facts.Reasoning = provider.Reasoning{Known: true, Takes: true, Efforts: levels, Default: "high"}
	}
	return facts
}

// quota keeps the share left of the model's quota, the least of its variants', and when it resets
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

// order ranks the rows as the backend sorts its models for an agent, each group where its first variant is, the rest after by name, the
// first the default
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
		return cmp.Or(rank(a.ID)-rank(b.ID), outside(a.ID)-outside(b.ID), strings.Compare(a.ID, b.ID))
	})
	for i := range rows {
		rows[i].Rank, rows[i].Default = i+1, i == 0
	}
}

// 1 for a model of a family other than Gemini, which is listed after Gemini's, 0 for Gemini's
func outside(id string) int {
	if Family(id) == "gemini" {
		return 0
	}
	return 1
}

// Variant returns the id the backend serves the model under at the effort: the variant of that effort, else of the model's default effort,
// else its only one, else the model's own id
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

// Enum returns the enum name of the model the backend serves under the id, empty when the listing gave none
func Enum(facts provider.Facts, id string) string {
	enums, _ := facts.Extra[ExtraEnums].(map[string]any)
	return text(enums[id])
}

// Remaining returns the share of the model's quota left and when it resets, false when the listing gave none
func Remaining(facts provider.Facts) (float64, time.Time, bool) {
	left, stated := facts.Extra[ExtraRemaining].(float64)
	if !stated {
		return 0, time.Time{}, false
	}
	at, _ := time.Parse(time.RFC3339, text(facts.Extra[ExtraResets]))
	return left, at, true
}
