package commandcode

import (
	"context"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	commandcodeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// registerModels lists CommandCode's models for both kinds from the public models listing at the provider's base URL, read without a key.
// The host reads every fact each item states, and endpoints the APIs that serve each model.
func registerModels(registry *models.Registry, providers *provider.Registry) {
	registry.Register(models.Listing{Provider: commandcodeconfig.ChatName, Public: true, Read: endpoints})
	registry.Register(anthropicListing{providers: providers})
}

// endpoints adds the APIs of the paths that a CommandCode listing item names as its supported endpoints, in the listing's order. A value
// with an unexpected shape is logged and gives no API.
func endpoints(item map[string]any, facts *provider.Facts) {
	switch stated := item["supported_endpoints"].(type) {
	case []any:
		for _, raw := range stated {
			path, _ := raw.(string)
			if api := provider.APIOfEndpoint(path); api != "" && !slices.Contains(facts.APIs, api) {
				facts.APIs = append(facts.APIs, api)
			}
		}
	case nil:
	default:
		log.Debug().Str("model", facts.ID).Msg("A CommandCode listing row has endpoints that are not a list, so they were left out")
	}
}

// anthropicListing lists the models of the Anthropic kind: the public listing, cut to the models that the facts say the Anthropic Messages
// API serves
type anthropicListing struct {
	providers *provider.Registry
}

func (anthropicListing) Kinds() []string {
	return []string{commandcodeconfig.AnthropicName}
}

// List reads the listing and judges each row by what the listing states, then by the models.dev row with its id: a row whose kind or
// outputs say it does not answer in text is left out, and once any row states its APIs or its maker, only the rows served over the
// Anthropic Messages API stay. With nothing stated for any row, every row stays
func (l anthropicListing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	rows, ok := models.Listing{Provider: commandcodeconfig.AnthropicName, Public: true, Read: endpoints}.List(ctx, env)
	if !ok {
		return nil, false
	}
	var registered []provider.Facts
	if env.Host != nil {
		registered = env.Host.Registered(env.Config, env.Route, !models.IsOffline(ctx))
	}
	var makers map[string]provider.Spec
	madeBy := func(ids ...string) (provider.Spec, bool) {
		if makers == nil {
			makers = l.makers(env)
		}
		for _, id := range ids {
			if id = strings.ToLower(strings.TrimSpace(id)); id == "" {
				continue
			}
			if spec, ok := makers[id]; ok {
				return spec, true
			}
		}
		return provider.Spec{}, false
	}
	chats, verdicts, stated := make([]bool, len(rows)), make([]provider.Tri, len(rows)), false
	for i, row := range rows {
		known := row.Clone()
		if dev, found := models.Find(registered, row.ID); found {
			known.Fill(dev)
		}
		chats[i], verdicts[i] = known.Chat(), l.speaks(known, madeBy)
		stated = stated || verdicts[i] != provider.Unknown
	}
	kept := make([]provider.Facts, 0, len(rows))
	for i, row := range rows {
		if chats[i] && (!stated || verdicts[i] == provider.Yes) {
			kept = append(kept, row)
		}
	}
	return kept, true
}

// speaks reports whether the facts say the Anthropic Messages API serves the model: by the APIs they list for it, otherwise by the API of
// its maker's kind, the maker that the listing names or else the one whose models.dev block lists the model's id. Unknown when neither is
// known
func (l anthropicListing) speaks(facts provider.Facts, madeBy func(ids ...string) (provider.Spec, bool)) provider.Tri {
	if len(facts.APIs) > 0 {
		return provider.TriOf(slices.Contains(facts.APIs, provider.ModeAnthropicMessages))
	}
	maker, ok := l.maker(facts.Vendor)
	if !ok {
		maker, ok = madeBy(facts.ID, facts.Canonical)
	}
	if !ok {
		return provider.Unknown
	}
	return provider.TriOf(maker.Mode == provider.ModeAnthropicMessages)
}

// maker returns the kind that the vendor names, when it is a maker's own: never a kind that serves the models of many makers, a server on
// this computer, or one of CommandCode's own kinds
func (l anthropicListing) maker(vendor string) (provider.Spec, bool) {
	if strings.TrimSpace(vendor) == "" || l.providers == nil {
		return provider.Spec{}, false
	}
	spec, ok := l.providers.Spec(vendor)
	if !ok || spec.Aggregator || spec.Local || spec.Name == commandcodeconfig.ChatName || spec.Name == commandcodeconfig.AnthropicName {
		return provider.Spec{}, false
	}
	return spec, true
}

// makers returns, by lower case model id, the kind of the maker whose models.dev block lists the model: a kind that is a maker's own API,
// billed at the list prices of a domain of its own, by kind name when several kinds of one domain list it. An id that kinds of two domains
// list has no maker. Nothing is fetched
func (l anthropicListing) makers(env *models.Env) map[string]provider.Spec {
	out := map[string]provider.Spec{}
	if env.Host == nil || l.providers == nil {
		return out
	}
	specs := l.providers.Specs()
	slices.SortStableFunc(specs, func(a, b provider.Spec) int { return strings.Compare(a.Name, b.Name) })
	domains := map[string]string{}
	for _, spec := range specs {
		domain := strings.ToLower(strings.TrimSpace(spec.ListPrices))
		if domain == "" || spec.ModelsDevID == "" {
			continue
		}
		for _, row := range env.Host.Registered(env.Config, provider.Route{Spec: spec.Name}, false) {
			id := strings.ToLower(row.ID)
			switch seen, ok := domains[id]; {
			case !ok:
				domains[id], out[id] = domain, spec
			case seen != domain:
				domains[id] = ""
				delete(out, id)
			}
		}
	}
	return out
}
