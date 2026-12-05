package models

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Limit on the Models API pages one listing reads
const maxPages = 20

// catalog lists an Anthropic account's models from the Models API.
type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

// List reads every Models API page with the route's credential, an API key or a sign-in token, and returns each model with every
// fact the reply states: its name, the moment it was made, its window and output limit, and the abilities its capabilities object lists.
func (catalog) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != anthropicconfig.Name || strings.TrimSpace(route.APIKey) == "" {
		return nil, false
	}
	headers := map[string]string{"anthropic-version": "2023-06-01", "Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	if route.Auth == provider.AuthOAuth {
		headers["Authorization"] = "Bearer " + route.APIKey
		headers["anthropic-beta"] = "interleaved-thinking-2025-05-14,fine-grained-tool-streaming-2025-05-14,claude-code-20250219,oauth-2025-04-20"
	} else {
		headers["x-api-key"] = route.APIKey
	}
	var rows []provider.Facts
	seen, cursor := map[string]bool{}, ""
	for range maxPages {
		data, err := models.GetJSON(ctx, env.Config, target(route.BaseURL, cursor), 8*time.Second, headers)
		if err != nil {
			return nil, false
		}
		page, ok := data.(map[string]any)
		if !ok {
			log.Debug().Msg("Anthropic's Models API answered with something other than an object, so no model was read")
			return nil, false
		}
		items, ok := page["data"].([]any)
		if !ok {
			log.Debug().Msg("Anthropic's Models API answered without a data list, so no model was read")
			return nil, false
		}
		rows = append(rows, Read(items)...)
		if cursor = next(page, seen); cursor == "" {
			break
		}
	}
	return rows, true
}

// target returns the base URL's address for one Models API page, starting after the given model id when one is given.
func target(base, after string) string {
	endpoint := strings.TrimRight(strings.TrimSpace(base), "/")
	if endpoint == "" {
		endpoint = anthropicconfig.BaseURL
	}
	address := endpoint + "/v1/models"
	if strings.HasSuffix(endpoint, "/v1") {
		address = endpoint + "/models"
	}
	query := url.Values{"limit": {"1000"}}
	if after != "" {
		query.Set("after_id", after)
	}
	return address + "?" + query.Encode()
}

// next returns the id the next page starts after, empty when the page is the last or its cursor was seen before.
func next(page map[string]any, seen map[string]bool) string {
	last, _ := page["last_id"].(string)
	if page["has_more"] != true || last == "" || seen[last] {
		return ""
	}
	seen[last] = true
	return last
}

// Read returns what each item on one Models API page states, in the page's order. An item without an id is left out.
func Read(items []any) []provider.Facts {
	rows := make([]provider.Facts, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			log.Debug().Msg("Anthropic's Models API listed an item that is not an object, so it was not read")
			continue
		}
		facts, ok := models.Listed(item)
		if !ok {
			continue
		}
		// Every model the Models API lists answers the Messages API
		facts.Kind = "chat"
		if limit, ok := item["max_input_tokens"].(float64); ok && limit > 0 {
			facts.Window, facts.MaxInput = int(limit), int(limit)
		}
		if limit, ok := item["max_tokens"].(float64); ok && limit > 0 {
			facts.MaxOutput = int(limit)
		}
		if raw, stated := item["capabilities"]; stated && raw != nil {
			capabilities, ok := raw.(map[string]any)
			if !ok {
				log.Debug().Str("model", facts.ID).Msg("Anthropic listed a model's capabilities in an unknown shape, so they were not read")
			} else {
				abilities(capabilities, &facts)
			}
		}
		rows = append(rows, facts)
	}
	return rows
}

// supported returns what the capability's supported flag states: yes, no, or unknown when the capability or its flag is missing.
func supported(capability any) provider.Tri {
	object, _ := capability.(map[string]any)
	if on, ok := object["supported"].(bool); ok {
		return provider.TriOf(on)
	}
	return provider.Unknown
}

// abilities takes what a listed model's capabilities object states: image and PDF input, structured outputs, thinking with the
// kinds of it the model takes, and the efforts it takes. A capability the object does not state stays unknown.
func abilities(capabilities map[string]any, facts *provider.Facts) {
	inputs := []string{"text"}
	if supported(capabilities["image_input"]) == provider.Yes {
		inputs = append(inputs, "image")
	}
	if supported(capabilities["pdf_input"]) == provider.Yes {
		inputs = append(inputs, "pdf")
	}
	if len(inputs) > 1 || len(facts.Inputs) == 0 {
		for _, input := range inputs {
			if !slices.Contains(facts.Inputs, input) {
				facts.Inputs = append(facts.Inputs, input)
			}
		}
	}
	if stated := supported(capabilities["structured_outputs"]); stated != provider.Unknown {
		facts.Structured = stated
	}
	if thinking, ok := capabilities["thinking"].(map[string]any); ok {
		if stated := supported(thinking); stated != provider.Unknown {
			facts.Reasoning.Known, facts.Reasoning.Takes = true, stated == provider.Yes
		}
		types, _ := thinking["types"].(map[string]any)
		if supported(types["enabled"]) == provider.Yes {
			facts.Reasoning.Budget = true
		}
		switch supported(types["disabled"]) {
		case provider.Yes:
			facts.Reasoning.Toggle = true
		case provider.No:
			facts.Reasoning.Mandatory = facts.Reasoning.Takes
		}
	}
	if effort, ok := capabilities["effort"].(map[string]any); ok && supported(effort) == provider.Yes {
		var efforts []string
		for _, level := range provider.Ladder {
			if supported(effort[level]) == provider.Yes {
				efforts = append(efforts, level)
			}
		}
		if len(efforts) > 0 {
			facts.Reasoning.Known, facts.Reasoning.Takes = true, true
			facts.Reasoning.Efforts = efforts
		}
	}
}
