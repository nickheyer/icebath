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
	// pagesRead caps pagination to prevent infinite loops.
	pagesRead = 20
	// anthropicVersion is the anthropic-version header sent to the listing endpoint.
	anthropicVersion = "2023-06-01"
)

// listing fetches paginated model metadata from MiniMax's Anthropic- or OpenAI-compatible models endpoint.
type listing struct {
	name string
}

func Register(registry *models.Registry) {
	for _, name := range []string{minimaxconfig.GlobalName, minimaxconfig.CNName, minimaxconfig.OAuthName} {
		registry.Register(listing{name: name})
	}
}

func (l listing) Kinds() []string {
	return []string{l.name}
}

// List fetches all paginated model entries from the MiniMax route.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" {
		return nil, false
	}
	target := base + "/models"
	if !strings.HasSuffix(base, "/v1") {
		target = base + "/v1/models"
	}
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli"), "anthropic-version": anthropicVersion}
	maps.Copy(headers, route.ModelsKeyForm().Headers(route.APIKey))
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
			log.Debug().Err(err).Str("url", route.Address.Put(target)).Msg("Failed to fetch MiniMax model listing")
			return nil, false
		}
		page, last, ok := Page(data)
		if !ok {
			log.Debug().Str("url", route.Address.Put(target)).Msg("MiniMax model listing response missing data array")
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

// Page parses one page of a model listing and returns the next pagination cursor, or ok=false if data is missing.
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
