package models

import (
	"context"
	"maps"
	"net/url"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	minimaxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

const (
	timeout = 8 * time.Second
	// pagesRead is the most pages one listing follows, so a reply that always says it has more ends.
	pagesRead = 20
	// anthropicVersion is the Anthropic API version the Anthropic compatible listing is asked with.
	anthropicVersion = "2023-06-01"
)

// listing reads the models listing at a MiniMax route's address: the Anthropic compatible listing under its /v1 path, or the OpenAI
// compatible listing for a route on MiniMax's /v1 address. Each kind lists its own region's and sign-in's models.
type listing struct {
	name string
}

func Register(registry *models.Registry) {
	for _, name := range []string{minimaxconfig.GlobalName, minimaxconfig.CNName, minimaxconfig.OAuthName} {
		registry.Register(listing{name: name})
	}
}

// List returns every model the route's MiniMax address lists, following every page, with every fact each row states.
func (l listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != l.name {
		return nil, false
	}
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" {
		return nil, false
	}
	target := base + "/models"
	if !strings.HasSuffix(base, "/v1") {
		target = base + "/v1/models"
	}
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli"), "anthropic-version": anthropicVersion}
	if key := strings.TrimSpace(route.APIKey); key != "" {
		// The OpenAI compatible surface and a sign-in's token take the key as a bearer token, the Anthropic compatible one in x-api-key.
		headers["Authorization"], headers["x-api-key"] = "Bearer "+key, key
	}
	maps.Copy(headers, route.Headers)
	ctx = models.Routed(ctx, env.Config, route)
	var rows []provider.Facts
	after := ""
	for range pagesRead {
		address := target
		if after != "" {
			address += "?" + url.Values{"after_id": {after}}.Encode()
		}
		data, err := models.GetJSON(ctx, env.Config, address, timeout, headers)
		if err != nil {
			log.Debug().Err(err).Str("url", route.Address.Put(target)).Msg("MiniMax's model list could not be read")
			return nil, false
		}
		page, last, ok := Page(data)
		if !ok {
			log.Debug().Str("url", route.Address.Put(target)).Msg("MiniMax's model list has no data array")
			return nil, false
		}
		rows = append(rows, page...)
		if last == "" || last == after {
			return rows, true
		}
		after = last
	}
	return rows, true
}

// Page returns the rows on one page from a models listing, and the id that the next page starts after, which is empty on the last
// page. ok is false when the reply has no data array.
func Page(data any) (rows []provider.Facts, after string, ok bool) {
	reply, _ := data.(map[string]any)
	items, ok := reply["data"].([]any)
	if !ok {
		return nil, "", false
	}
	if more, _ := reply["has_more"].(bool); more {
		last, _ := reply["last_id"].(string)
		after = strings.TrimSpace(last)
	}
	return models.Rows(items, nil), after, true
}
