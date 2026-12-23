package commandcode

import (
	"context"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/models"
	commandcodeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// registerModels registers model listings for CommandCode's Chat Completions and Anthropic provider kinds.
func registerModels(registry *models.Registry, providers *provider.Registry) {
	registry.Register(models.Listing{Provider: commandcodeconfig.ChatName, Public: true, Read: endpoints})
	registry.Register(anthropicListing{providers: providers})
}

// endpoints extracts supported API modes from a CommandCode model's supported_endpoints field.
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
		log.Debug().Str("model", facts.ID).Msg("Ignoring non-array supported_endpoints field in CommandCode model entry")
	}
}

// anthropicListing filters the public CommandCode listing to models served by the Anthropic Messages API.
type anthropicListing struct {
	providers *provider.Registry
}

func (anthropicListing) Kinds() []string {
	return []string{commandcodeconfig.AnthropicName}
}

// List fetches CommandCode models and filters to chat-capable models served via Anthropic Messages when endpoint or vendor metadata is present.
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

// speaks reports whether the model uses the Anthropic Messages API based on listed endpoints, vendor spec, or models.dev metadata.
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

// maker looks up a single-vendor provider spec by vendor name, excluding aggregators, local servers, and CommandCode.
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

// makers maps lowercased model IDs from cached models.dev data to their unambiguous single-vendor provider spec.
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
