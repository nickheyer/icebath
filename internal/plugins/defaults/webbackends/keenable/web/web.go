package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	keenableconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/keenable/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

const (
	name  = "keenable"
	title = "Keenable"
	api   = "https://api.keenable.ai"
	site  = "https://keenable.ai"
	// App identifier headers sent for keyed and free-tier requests.
	keyedApp = "icebath-agent"
	freeApp  = "icebath"
	timeout  = 30 * time.Second
	// maxResults is the maximum number of results requested in a keyed search.
	maxResults = 20
)

type backends struct{}

func Register(registry *web.Registry) {
	registry.Register(backends{})
}

func (backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     name,
		Title:    title,
		About:    "Fast search and page extraction from the Keenable index",
		Settings: []string{keenableconfig.APIKey},
		Plans: []web.Plan{
			{
				Title: "Free plan",
				Badge: "free · no key",
				About: "No key required; uses the shared free Keenable tier",
				Tier:  webconfig.Free,
			},
			{
				Title:  "Paid plan",
				Badge:  "paid",
				About:  "Your API key, with higher limits",
				Tier:   webconfig.Paid,
				Key:    keenableconfig.APIKey,
				Prompt: "Keenable API key",
				Link:   site,
			},
		},
		Search:  search,
		Extract: extract,
		Ready:   func(cfg *config.Config) bool { return key(cfg) != "" },
		Free: &web.Free{
			Search:  freeSearch,
			Extract: freeExtract,
			Used:    func(cfg *config.Config) bool { return web.Keyless(cfg, name, key(cfg)) },
		},
	}}
}

func key(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(keenableconfig.APIKey))
}

// header builds request headers with the keyed app title and optional Bearer token.
func header(key string) map[string]string {
	header := map[string]string{"X-Keenable-Title": keyedApp}
	if key != "" {
		header["Authorization"] = "Bearer " + key
	}
	return header
}

func search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	hits, err := find(ctx, cfg, key(cfg), query, limit)
	if err != nil {
		return web.Failed(web.Failure(title, "search", err)), nil
	}
	return web.Found(hits), nil
}

// find executes a keyed Keenable search request.
func find(ctx context.Context, cfg *config.Config, key, query string, limit int) ([]web.Hit, error) {
	response, err := web.Send(ctx, cfg, web.Request{
		Method:  http.MethodPost,
		URL:     api + "/v1/search",
		Header:  header(key),
		Body:    map[string]any{"query": query, "max_results": min(max(1, limit), maxResults)},
		Timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	if response.Status >= 400 {
		return nil, refused(response)
	}
	var answer found
	if err := response.Decode(&answer); err != nil {
		return nil, err
	}
	return answer.hits(), nil
}

// extract fetches each URL individually with the configured API key, recording errors per page.
func extract(ctx context.Context, cfg *config.Config, urls []string, _ string) ([]*web.Page, error) {
	key := key(cfg)
	pages := make([]*web.Page, len(urls))
	for i, link := range urls {
		page, err := fetch(ctx, cfg, key, link)
		if err != nil {
			page = web.Unread(link, web.Failure(title, "extract", err))
		}
		pages[i] = page
	}
	return pages, nil
}

// fetch retrieves a single URL with the API key, mapping origin HTTP failures to unread pages.
func fetch(ctx context.Context, cfg *config.Config, key, link string) (*web.Page, error) {
	response, err := web.Send(ctx, cfg, web.Request{URL: api + "/v1/fetch", Query: url.Values{"url": {link}}, Header: header(key), Timeout: timeout})
	if err != nil {
		return nil, err
	}
	if response.Status >= 400 {
		if origin := originError(response.Status, response.Text()); origin != "" {
			return web.Unread(link, origin), nil
		}
		return nil, refused(response)
	}
	var read document
	if err := response.Decode(&read); err != nil {
		return nil, err
	}
	return read.page(link), nil
}

// freeSearch runs an anonymous search on Keenable's public endpoint.
func freeSearch(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	var answer found
	err := public(ctx, cfg, http.MethodPost, "/v1/search/public", nil, map[string]any{"query": query, "max_results": max(1, limit)}, &answer)
	switch {
	case web.IsFreeError(err):
		return web.Failed(web.FreeFailure(title, "search", err, keenableconfig.APIKeyEnv, site, true)), nil
	case err != nil:
		return web.Failed(fmt.Sprintf("Keyless Keenable search failed: %v.", err)), nil
	}
	return web.Found(answer.hits()), nil
}

// freeExtract fetches each URL anonymously via Keenable's public endpoint, preserving relayed origin errors.
func freeExtract(ctx context.Context, cfg *config.Config, urls []string) ([]*web.Page, error) {
	pages := make([]*web.Page, len(urls))
	for i, link := range urls {
		var read document
		err := public(ctx, cfg, http.MethodGet, "/v1/fetch/public", url.Values{"url": {link}}, nil, &read)
		switch {
		case err == nil:
			pages[i] = read.page(link)
		case web.IsFreeError(err) && web.Origin(err.Error()):
			pages[i] = web.Unread(link, err.Error())
		default:
			pages[i] = web.Unread(link, web.FreeFailure(title, "extract", err, keenableconfig.APIKeyEnv, site, false))
		}
	}
	return pages, nil
}

// public sends a request to a public Keenable endpoint and decodes the JSON response into v.
func public(ctx context.Context, cfg *config.Config, method, path string, query url.Values, body, v any) error {
	response, err := web.Send(ctx, cfg, web.Request{
		Method:  method,
		URL:     api + path,
		Query:   query,
		Header:  map[string]string{"X-Keenable-Title": freeApp},
		Body:    body,
		Timeout: web.FreeTimeout,
	})
	if err != nil {
		return err
	}
	if response.Status >= 400 {
		return freeRefused(response)
	}
	return response.Decode(v)
}

// refused formats a sanitized single-line error from a failed keyed response.
func refused(response *web.Response) error {
	return errors.New(mcp.BodyHead(response.Detail()))
}

// freeRefused formats a FreeError from a failed public response, preserving origin status errors.
func freeRefused(response *web.Response) error {
	text := strings.TrimSpace(response.Text())
	if origin := originError(response.Status, text); origin != "" {
		return web.FreeErrorf("%s", origin)
	}
	return web.FreeErrorf("HTTP %d: %s", response.Status, mcp.BodyHead(text))
}

// originMessage matches a Keenable error message that reports a failure of the target server, compiled on first use.
var originMessage = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)^the (?:target server|page does not exist)\b`) })

// originError extracts an origin HTTP status error when Keenable's error message reports a target server failure.
func originError(status int, body string) string {
	var failure struct {
		Message web.Text `json:"message"`
	}
	if json.Unmarshal([]byte(body), &failure) != nil {
		return ""
	}
	message := strings.TrimSpace(failure.Message.String())
	if !originMessage().MatchString(message) {
		return ""
	}
	return web.OriginError(status, mcp.BodyHead(message))
}

type found struct {
	Results []struct {
		URL         web.Text `json:"url"`
		Title       web.Text `json:"title"`
		Snippet     web.Text `json:"snippet"`
		Description web.Text `json:"description"`
	} `json:"results"`
}

// hits converts Keenable results into web.Hit entries, preferring Snippet over Description.
func (f found) hits() []web.Hit {
	hits := make([]web.Hit, len(f.Results))
	for i, row := range f.Results {
		hits[i] = web.Hit{Title: row.Title.String(), URL: row.URL.String(), Description: cmp.Or(row.Snippet, row.Description).String(), Position: i + 1}
	}
	return hits
}

// document represents a page fetched by Keenable.
type document struct {
	URL     web.Text `json:"url"`
	Title   web.Text `json:"title"`
	Content web.Text `json:"content"`
}

// page converts document into a web.Page using the final URL returned by Keenable.
func (d document) page(asked string) *web.Page {
	return &web.Page{URL: cmp.Or(d.URL.String(), asked), Title: d.Title.String(), Content: d.Content.String(), Source: asked}
}
