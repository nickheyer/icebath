package models

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/models"
	nebiustokenfactoryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// ExtraQuantization is the Extra key for Nebius's weight format for the model, such as fp8.
const ExtraQuantization = "quantization"

// listing reads Nebius's verbose models listing.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

func (listing) Kinds() []string {
	return []string{nebiustokenfactoryconfig.Name}
}

// List returns every model Nebius lists for the key, read from its verbose listing on its own address, with every fact each row states.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	items, ok := models.Fetch(ctx, env.Config, env.Route, target(env.Route.BaseURL))
	if !ok {
		return nil, false
	}
	return models.Rows(items, Read), true
}

// target returns the verbose listing's address on Nebius's own endpoint, and the models path for any other base.
func target(base string) string {
	custom := strings.TrimRight(strings.TrimSpace(base), "/")
	if custom == "" || custom == strings.TrimRight(nebiustokenfactoryconfig.Endpoint, "/") {
		return nebiustokenfactoryconfig.ModelsURL
	}
	return custom + "/models"
}

// Read takes what the verbose listing states for one model beside the generic fields: its quantization, the features it lists (tool
// calls, structured output, reasoning and image input) and the sampling parameters it takes.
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

// words returns the non-empty lower case texts in a decoded list.
func words(list []any) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		if word := strings.ToLower(strings.TrimSpace(text(item))); word != "" {
			out = append(out, word)
		}
	}
	return out
}
