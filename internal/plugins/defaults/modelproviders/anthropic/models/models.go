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

// Limit on the Models API pages one listing reads
const maxPages = 20

// Betas the listing asks for with a sign-in token, which Anthropic wants of every request a subscription signs
var signedBetas = []string{"interleaved-thinking-2025-05-14", "fine-grained-tool-streaming-2025-05-14", "claude-code-20250219",
	"oauth-2025-04-20"}

// Start of the name of every beta that asks for the 1M-token window, which Anthropic refuses to an account it has not opened that window to
const longContext = "context-1m-"

// catalog lists an Anthropic account's models from the Models API.
type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Kinds() []string { return []string{anthropicconfig.Name} }

// List reads every Models API page with the route's credential, an API key or a sign-in token, and returns each model with every
// fact the reply states: its name, the moment it was made, its window and output limit, and the abilities its capabilities object lists.
// Every page carries the betas of the listing's own and then those of the route's anthropic-beta header, each once. A page Anthropic
// refuses with a 400 because the account has no 1M-token window is asked once more without the betas that ask for it, and the pages after
// it go without them too. A model a later page lists again is kept once, where it was first listed.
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
		// The header stays, empty when no beta is left, so the route's own anthropic-beta header does not bring the refused beta back
		headers[provider.Betas] = strings.Join(betas, ",")
		log.Debug().Msg("Anthropic refused the 1M-token window to the account, so its models are listed without asking for it")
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
			log.Debug().Msg("Anthropic's Models API answered with something other than an object, so no model was read")
			return nil, false
		}
		items, ok := object["data"].([]any)
		if !ok {
			log.Debug().Msg("Anthropic's Models API answered without a data list, so no model was read")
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

// joined returns the betas given, then each beta of the route's anthropic-beta header that is not among them, in the order written.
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

// longContextRefused reports whether the failure is the refusal the classifier reads as the sign-in's long context beta forbidden: the
// account has no 1M-token window.
func longContextRefused(env *models.Env, err error) bool {
	failure, ok := errors.AsType[*models.StatusError](err)
	if !ok {
		return false
	}
	refused := transport.Refused{Route: env.Route, Spec: env.Host.Spec(env.Route)}.HTTP(failure.Status, failure.Body, http.Header{})
	return refused.Reason == provider.ReasonLongContextBeta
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
