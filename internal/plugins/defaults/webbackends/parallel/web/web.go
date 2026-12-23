package web

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	parallelconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/parallel/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	name  = "parallel"
	title = "Parallel"
	site  = "https://parallel.ai"
	// keyEnv is the environment variable name included in setup and error messages.
	keyEnv     = "PARALLEL_API_KEY"
	missingKey = keyEnv + " environment variable not set. Get your API key at " + site
	// maxResults is the maximum number of results requested in a search.
	maxResults = 20
)

type backends struct {
	// transports caches HTTP transports keyed by base config transport.
	transports *sync.Map
	// session is a per-process correlation ID sent on free-tier MCP requests.
	session correlation
}

// correlation is a correlation ID that is made the first time a request encodes it, and the same ID every time after.
type correlation func() string

// MarshalJSON encodes the correlation ID as a JSON string, which is empty for the zero value.
func (c correlation) MarshalJSON() ([]byte, error) {
	if c == nil {
		return json.Marshal("")
	}
	return json.Marshal(c())
}

func Register(registry *web.Registry) {
	registry.Register(backends{transports: new(sync.Map), session: sync.OnceValue(func() string { return strs.Random(16) })})
}

func (b backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     name,
		Title:    title,
		About:    "Agent-tuned search and page extraction, free with rate limits",
		Settings: []string{parallelconfig.APIKey, parallelconfig.BaseURL, parallelconfig.SearchMode, parallelconfig.Headers},
		Plans: []web.Plan{
			{
				Title: "Free plan",
				Badge: "free · no key",
				About: "No key needed, slower under heavy use",
				Tier:  webconfig.Free,
			},
			{
				Title:  "Paid plan",
				Badge:  "paid",
				About:  "Use your API key for higher rate limits",
				Tier:   webconfig.Paid,
				Key:    parallelconfig.APIKey,
				Prompt: "Parallel API key",
				Link:   site,
			},
		},
		Search:  b.search,
		Extract: b.extract,
		Ready:   func(cfg *config.Config) bool { return key(cfg) != "" },
		Free: &web.Free{
			Search:  b.freeSearch,
			Extract: b.freeExtract,
			Used:    func(cfg *config.Config) bool { return web.Keyless(cfg, name, key(cfg)) },
		},
		Rank: 2,
	}}
}

func key(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(parallelconfig.APIKey))
}

// mode returns the configured Parallel search mode, defaulting to agentic.
func mode(cfg *config.Config) string {
	switch mode := strings.ToLower(strings.TrimSpace(cfg.GetString(parallelconfig.SearchMode))); mode {
	case parallelconfig.Agentic, parallelconfig.OneShot, parallelconfig.Fast:
		return mode
	}
	return parallelconfig.Agentic
}

type searchRequest struct {
	MaxResults    int      `json:"max_results"`
	Mode          string   `json:"mode"`
	Objective     string   `json:"objective"`
	SearchQueries []string `json:"search_queries"`
}

type extractRequest struct {
	URLs        []string `json:"urls"`
	FullContent bool     `json:"full_content"`
}

// search queries Parallel's /v1beta/search endpoint.
func (b backends) search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	token := key(cfg)
	if token == "" {
		return web.Failed(missingKey), nil
	}
	request := searchRequest{MaxResults: min(limit, maxResults), Mode: mode(cfg), Objective: query, SearchQueries: []string{query}}
	body, err := b.post(ctx, cfg, token, "/v1beta/search", request, false)
	if err != nil {
		return web.Failed(web.Failure(title, "search", err)), nil
	}
	hits, err := found(body)
	if err != nil {
		return web.Failed(web.Failure(title, "search", err)), nil
	}
	return web.Found(hits), nil
}

// found decodes a Parallel search response into web.Hit results.
func found(body []byte) ([]web.Hit, error) {
	var answer struct {
		Results json.RawMessage `json:"results"`
	}
	if err := model(body, "results", &answer); err != nil {
		return nil, err
	}
	if answer.Results == nil {
		return nil, missing("SearchResult", "results")
	}
	rows, err := items(answer.Results)
	if err != nil {
		return nil, err
	}
	hits := make([]web.Hit, len(rows))
	for i, row := range rows {
		var result hit
		if err := model(row, "url", &result); err != nil {
			return nil, err
		}
		if !result.URL.set {
			return nil, missing("WebSearchResult", "url")
		}
		hits[i] = result.at(i + 1)
	}
	return hits, nil
}

// extract fetches page content for urls via /v1beta/extract and appends per-URL errors.
func (b backends) extract(ctx context.Context, cfg *config.Config, urls []string, _ string) ([]*web.Page, error) {
	token := key(cfg)
	if token == "" {
		return web.Unreadable(urls, missingKey), nil
	}
	body, err := b.post(ctx, cfg, token, "/v1beta/extract", extractRequest{URLs: urls, FullContent: true}, true)
	if err != nil {
		return web.Unreadable(urls, web.Failure(title, "extract", err)), nil
	}
	pages, err := read(body)
	if err != nil {
		return web.Unreadable(urls, web.Failure(title, "extract", err)), nil
	}
	return pages, nil
}

// read decodes a Parallel extract response into web.Page entries.
func read(body []byte) ([]*web.Page, error) {
	var answer struct {
		Results json.RawMessage `json:"results"`
		Errors  json.RawMessage `json:"errors"`
	}
	if err := model(body, "results", &answer); err != nil {
		return nil, err
	}
	if answer.Results == nil {
		return nil, missing("ExtractResponse", "results")
	}
	rows, err := items(answer.Results)
	if err != nil {
		return nil, err
	}
	var pages []*web.Page
	for _, row := range rows {
		var result document
		if err := model(row, "url", &result); err != nil {
			return nil, err
		}
		if !result.URL.set {
			return nil, missing("ExtractResult", "url")
		}
		pages = append(pages, result.page(result.FullContent))
	}
	if answer.Errors == nil {
		return nil, missing("ExtractResponse", "errors")
	}
	if rows, err = items(answer.Errors); err != nil {
		return nil, err
	}
	for _, row := range rows {
		var miss refusal
		if err := model(row, "url", &miss); err != nil {
			return nil, err
		}
		switch {
		case !miss.URL.set:
			return nil, missing("ExtractError", "url")
		case !miss.ErrorType.set:
			return nil, missing("ExtractError", "error_type")
		}
		pages = append(pages, miss.page())
	}
	return pages, nil
}
