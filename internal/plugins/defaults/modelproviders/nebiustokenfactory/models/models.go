package models

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/models"
	nebiustokenfactoryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// ExtraQuantization is the Extra map key for the model weight quantization format (e.g., fp8).
const ExtraQuantization = "quantization"

// listing fetches Nebius Token Factory's verbose model listing.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

func (listing) Kinds() []string {
	return []string{nebiustokenfactoryconfig.Name}
}

// List fetches all available models and their capabilities from Nebius Token Factory.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	items, ok := models.Fetch(ctx, env.Config, env.Route, target(env.Route.BaseURL))
	if !ok {
		return nil, false
	}
	return models.Rows(items, Read), true
}

// target returns the verbose models URL for Nebius's default endpoint, or base + "/models" for custom URLs.
func target(base string) string {
	custom := strings.TrimRight(strings.TrimSpace(base), "/")
	if custom == "" || custom == strings.TrimRight(nebiustokenfactoryconfig.Endpoint, "/") {
		return nebiustokenfactoryconfig.ModelsURL
	}
	return custom + "/models"
}

// Read extracts quantization, supported features, image input, and temperature support from a Nebius model entry.
func Read(item map[string]any, facts *provider.Facts) {
	if quantization := strings.TrimSpace(text(item["quantization"])); quantization != "" {
		if facts.Extra == nil {
			facts.Extra = map[string]any{}
		}
		facts.Extra[ExtraQuantization] = quantization
	}
	if features, ok := item["features"].([]any); ok {
		named := words(features)
		has := func(parts ...string) bool {
			return slices.ContainsFunc(named, func(word string) bool {
				return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(word, part) })
			})
		}
		if facts.Tools == provider.Unknown {
			facts.Tools = provider.TriOf(has("function", "tool"))
		}
		if facts.Structured == provider.Unknown {
			facts.Structured = provider.TriOf(has("json", "structured"))
		}
		if !facts.Reasoning.Known {
			facts.Reasoning.Known, facts.Reasoning.Takes = true, has("reason", "thinking")
		}
		if has("vision", "image") && !slices.Contains(facts.Inputs, "image") {
			if len(facts.Inputs) == 0 {
				facts.Inputs = []string{"text"}
			}
			facts.Inputs = append(facts.Inputs, "image")
		}
	}
	if parameters, ok := item["supported_sampling_parameters"].([]any); ok && facts.Temperature == provider.Unknown {
		facts.Temperature = provider.TriOf(slices.Contains(words(parameters), "temperature"))
	}
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

// words returns trimmed, lowercase non-empty strings from list.
func words(list []any) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		if word := strings.ToLower(strings.TrimSpace(text(item))); word != "" {
			out = append(out, word)
		}
	}
	return out
}
