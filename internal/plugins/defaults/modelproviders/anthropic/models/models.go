package models

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// maxPages caps pagination when listing Anthropic models.
const maxPages = 20

// signedBetas are beta headers required for OAuth subscription requests.
var signedBetas = []string{"interleaved-thinking-2025-05-14", "fine-grained-tool-streaming-2025-05-14", "claude-code-20250219",
	"oauth-2025-04-20"}

// longContext is the prefix for 1M-token context beta headers.
const longContext = "context-1m-"

// catalog lists an Anthropic account's models from the Models API.
type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Kinds() []string { return []string{anthropicconfig.Name} }

// List fetches all pages from Anthropic's Models API and returns each model's capabilities.
func (catalog) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if strings.TrimSpace(route.APIKey) == "" {
		return nil, false
	}
	headers := map[string]string{"anthropic-version": "2023-06-01", "Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	var own []string
	if route.Auth == provider.AuthOAuth {
		own = signedBetas
	}
	maps.Copy(headers, route.ModelsKeyForm().Headers(route.APIKey))
	betas := joined(own, route.Headers)
	if len(betas) > 0 {
		headers[provider.Betas] = strings.Join(betas, ",")
	}
	retried := false
	page := func(cursor string) (any, error) {
		address := target(route.BaseURL, cursor)
		data, err := models.GetJSON(ctx, env.Config, address, 8*time.Second, headers)
		if err == nil || retried || !longContextRefused(env, err) {
			return data, err
		}
		kept := slices.DeleteFunc(slices.Clone(betas), func(beta string) bool { return strings.HasPrefix(beta, longContext) })
		if len(kept) == len(betas) {
			return data, err
		}
		retried, betas = true, kept
		// Keep an explicit header (even empty) so route headers cannot reintroduce the rejected beta.
		headers[provider.Betas] = strings.Join(betas, ",")
		log.Debug().Msg("Anthropic rejected the 1M-token context beta. Retrying model listing without it")
		return models.GetJSON(ctx, env.Config, address, 8*time.Second, headers)
	}
	var rows []provider.Facts
	listed, seen, cursor := map[string]bool{}, map[string]bool{}, ""
	for range maxPages {
		data, err := page(cursor)
		if err != nil {
			return nil, false
		}
		object, ok := data.(map[string]any)
		if !ok {
			log.Debug().Msg("Anthropic Models API returned a non-object response")
			return nil, false
		}
		items, ok := object["data"].([]any)
		if !ok {
			log.Debug().Msg("Anthropic Models API response is missing a data array")
			return nil, false
		}
		for _, row := range Read(items) {
			if !listed[row.ID] {
				listed[row.ID] = true
				rows = append(rows, row)
			}
		}
		if cursor = next(object, seen); cursor == "" {
			break
		}
	}
	return rows, true
}

// joined merges own betas with unique betas from routed headers.
func joined(own []string, routed map[string]string) []string {
	betas := slices.Clone(own)
	for _, name := range slices.Sorted(maps.Keys(routed)) {
		if !strings.EqualFold(strings.TrimSpace(name), provider.Betas) {
			continue
		}
		for _, beta := range strings.Split(routed[name], ",") {
			if beta = strings.TrimSpace(beta); beta != "" && !slices.Contains(betas, beta) {
				betas = append(betas, beta)
			}
		}
	}
	return betas
}

// longContextRefused reports whether err indicates the account does not have access to the 1M-token context beta.
func longContextRefused(env *models.Env, err error) bool {
	failure, ok := errors.AsType[*models.StatusError](err)
	if !ok {
		return false
	}
	refused := transport.Refused{Route: env.Route, Spec: env.Host.Spec(env.Route)}.HTTP(failure.Status, failure.Body, http.Header{})
	return refused.Reason == provider.ReasonLongContextBeta
}

// target builds the Models API URL for a page starting after after.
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

// next extracts the pagination cursor, returning "" at the end or on a repeated cursor.
func next(page map[string]any, seen map[string]bool) string {
	last, _ := page["last_id"].(string)
	if page["has_more"] != true || last == "" || seen[last] {
		return ""
	}
	seen[last] = true
	return last
}

// Read parses model entries from a Models API page, skipping items without an ID.
func Read(items []any) []provider.Facts {
	rows := make([]provider.Facts, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			log.Debug().Msg("Skipping non-object entry in Anthropic Models API response")
			continue
		}
		facts, ok := models.Listed(item)
		if !ok {
			continue
		}
		// All models from the Models API support the Messages API.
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
				log.Debug().Str("model", facts.ID).Msg("Ignoring model capabilities with unexpected JSON structure")
			} else {
				abilities(capabilities, &facts)
			}
		}
		rows = append(rows, facts)
	}
	return rows
}

// supported returns a Tri indicating whether capability["supported"] is true, false, or unknown.
func supported(capability any) provider.Tri {
	object, _ := capability.(map[string]any)
	if on, ok := object["supported"].(bool); ok {
		return provider.TriOf(on)
	}
	return provider.Unknown
}

// abilities populates model input modalities, structured output, and reasoning capabilities.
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
