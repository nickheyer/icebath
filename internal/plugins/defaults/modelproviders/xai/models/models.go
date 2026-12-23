package models

import (
	"cmp"
	"context"
	"math/big"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/models"
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Extra metadata keys populated from xAI's /language-models endpoint.
const (
	ExtraAliases     = "aliases"
	ExtraVersion     = "version"
	ExtraFingerprint = "fingerprint"
	// ExtraImagePrice is prompt_image_token_price and ExtraSearchPrice is search_price, unchanged.
	ExtraImagePrice  = "prompt_image_token_price"
	ExtraSearchPrice = "search_price"
)

// lister reads xAI's model listings.
type lister struct{}

// Register registers xAI's model listings with the models host.
func Register(registry *models.Registry) {
	registry.Register(lister{})
}

func (lister) Kinds() []string {
	return []string{xaiconfig.Name}
}

// List fetches xAI models and merges metadata from /language-models by ID or alias.
func (lister) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	var rows []provider.Facts
	items, listed := models.Fetch(ctx, env.Config, route, "")
	if listed {
		rows = models.Rows(items, nil)
	}
	language := []provider.Facts{}
	if route.BaseURL != "" {
		if items, ok := models.Fetch(ctx, env.Config, route, strings.TrimRight(route.BaseURL, "/")+"/language-models"); ok {
			language = models.Rows(items, ReadLanguage)
		}
	}
	rows = Merge(rows, language)
	return rows, len(rows) > 0
}

// Merge enriches listed models with matching language-model metadata and appends unmatched entries.
func Merge(listed, language []provider.Facts) []provider.Facts {
	used := make([]bool, len(language))
	for i := range listed {
		at := slices.IndexFunc(language, func(row provider.Facts) bool { return strings.EqualFold(row.ID, listed[i].ID) })
		if at < 0 {
			at = slices.IndexFunc(language, func(row provider.Facts) bool {
				return slices.ContainsFunc(aliases(row), func(alias string) bool { return strings.EqualFold(alias, listed[i].ID) })
			})
		}
		if at >= 0 {
			used[at] = true
			id := listed[i].ID
			listed[i].Fill(language[at])
			listed[i].ID = id
		}
	}
	for i, row := range language {
		if !used[i] {
			listed = append(listed, row)
		}
	}
	return listed
}

// aliases returns the aliases a language models row lists.
func aliases(row provider.Facts) []string {
	var out []string
	switch listed := row.Extra[ExtraAliases].(type) {
	case []any:
		for _, raw := range listed {
			if alias, ok := raw.(string); ok {
				out = append(out, alias)
			}
		}
	case []string:
		out = listed
	}
	return out
}

// ReadLanguage populates Facts.Extra metadata and token prices (converted from cents per 100M tokens) from an xAI language-model entry.
func ReadLanguage(item map[string]any, facts *provider.Facts) {
	facts.Kind = cmp.Or(facts.Kind, "chat")
	for key, field := range map[string]string{ExtraAliases: "aliases", ExtraVersion: "version", ExtraFingerprint: "fingerprint",
		ExtraImagePrice: "prompt_image_token_price", ExtraSearchPrice: "search_price"} {
		if value, ok := item[field]; ok && value != nil {
			if facts.Extra == nil {
				facts.Extra = map[string]any{}
			}
			facts.Extra[key] = value
		}
	}
	million := func(field string) string {
		raw, stated := item[field]
		if !stated || raw == nil {
			return ""
		}
		value, ok := raw.(float64)
		if !ok || value < 0 {
			log.Debug().Str("model", facts.ID).Str("price", field).Msg("Ignoring non-numeric or negative price in xAI language model")
			return ""
		}
		dollars := new(big.Rat).SetFloat64(value)
		dollars.Quo(dollars, big.NewRat(10_000, 1))
		written := strings.TrimSuffix(strings.TrimRight(dollars.FloatString(12), "0"), ".")
		return cmp.Or(written, "0")
	}
	price := provider.Price{Input: million("prompt_text_token_price"), Output: million("completion_text_token_price"),
		CacheRead: million("cached_prompt_text_token_price"), URL: "https://docs.x.ai/docs/models", Version: models.FromProvider}
	if price.Input != "" || price.Output != "" {
		facts.Price = &price
	}
}
