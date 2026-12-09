package web

import (
	"cmp"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	tavilyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/tavily/config"
	"github.com/nickheyer/icebath/v2/internal/web"
)

const (
	name    = "tavily"
	keyLink = "https://app.tavily.com/home"
	// clientName is the client name sent to Tavily
	clientName = "icebath-agent"
	timeout    = 60 * time.Second
	// maxResults is Tavily's result limit for one search
	maxResults = 20
)

type backends struct{}

func Register(registry *web.Registry) {
	registry.Register(backends{})
}

func (backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     name,
		Title:    "Tavily",
		About:    "Search and page reading built for agents, free with limits",
		Settings: []string{tavilyconfig.APIKey, tavilyconfig.BaseURL},
		Plans: []web.Plan{{
			Title:  "Free or paid",
			Badge:  "free · key optional",
			About:  "Works without a key once chosen, and a key raises the limits",
			Key:    tavilyconfig.APIKey,
			Prompt: "Tavily API key, or none to use Tavily without one",
			Link:   keyLink,
		}},
		Search:  search,
		Extract: extract,
		Ready:   func(cfg *config.Config) bool { return key(cfg) != "" || web.Picked(cfg, name) },
		Keyless: true,
		Rank:    3,
	}}
}

func key(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(tavilyconfig.APIKey))
}

// auth returns the call's key, which is empty on the keyless plan, or the reason that the call can't be made without either.
func auth(cfg *config.Config, action string) (string, string) {
	key := key(cfg)
	switch {
	case web.Keyless(cfg, name, key):
		return "", ""
	case key == "":
		return "", "TAVILY_API_KEY is not set. Get a key at " + keyLink + " or select Tavily in /web for opt-in keyless " + action + "."
	}
	return key, ""
}

// post posts to Tavily and reads the JSON answer into v. Tavily's message with a failing status is the failure, which the model
// receives directly, so it goes on one line, cut to 300 characters and with every credential and hidden character masked (mcp.BodyHead).
// The error is any other problem.
func post(ctx context.Context, cfg *config.Config, endpoint, key string, payload, v any) (string, error) {
	header := map[string]string{"X-Client-Name": clientName}
	if key != "" {
		header["Authorization"] = "Bearer " + key
	} else {
		header["X-Tavily-Access-Mode"] = "keyless"
	}
	base, shown := web.Address(cfg, tavilyconfig.BaseURL, tavilyconfig.DefaultBaseURL)
	response, err := web.Send(ctx, cfg, web.Request{Method: http.MethodPost, URL: base + "/" + endpoint, Header: header, Body: payload,
		Timeout: timeout, Base: base, Shown: shown})
	if err != nil {
		return "", err
	}
	if response.Status >= 400 {
		return mcp.BodyHead(response.Detail()), nil
	}
	return "", response.Decode(v)
}

type result struct {
	Title   web.Text `json:"title"`
	URL     web.Text `json:"url"`
	Content web.Text `json:"content"`
}

func search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	key, missing := auth(cfg, "search")
	if missing != "" {
		return web.Failed(missing), nil
	}
	var answer struct {
		Results []result `json:"results"`
	}
	payload := map[string]any{"query": query, "max_results": min(limit, maxResults), "include_raw_content": false, "include_images": false}
	failure, err := post(ctx, cfg, "search", key, payload, &answer)
	switch {
	case err != nil:
		return web.Failed(web.Failure("Tavily", "search", err)), nil
	case failure != "":
		return web.Failed(failure), nil
	}
	hits := make([]web.Hit, len(answer.Results))
	for i, row := range answer.Results {
		hits[i] = web.Hit{Title: row.Title.String(), URL: row.URL.String(), Description: row.Content.String(), Position: i + 1}
	}
	return web.Found(hits), nil
}

type document struct {
	URL        web.Text `json:"url"`
	Title      web.Text `json:"title"`
	RawContent web.Text `json:"raw_content"`
	Content    web.Text `json:"content"`
}

type failed struct {
	URL   web.Text `json:"url"`
	Error web.Text `json:"error"`
}

// extract returns the pages in Tavily's order: the pages it read, then failed pages with a reason, then failed URLs without a reason.
func extract(ctx context.Context, cfg *config.Config, urls []string, _ string) ([]*web.Page, error) {
	key, missing := auth(cfg, "extract")
	if missing != "" {
		return web.Unreadable(urls, missing), nil
	}
	var answer struct {
		Results       []document `json:"results"`
		FailedResults []failed   `json:"failed_results"`
		FailedURLs    []web.Text `json:"failed_urls"`
	}
	failure, err := post(ctx, cfg, "extract", key, map[string]any{"urls": urls, "include_images": false}, &answer)
	switch {
	case err != nil:
		return web.Unreadable(urls, web.Failure("Tavily", "extract", err)), nil
	case failure != "":
		return web.Unreadable(urls, failure), nil
	}
	pages := []*web.Page{}
	for _, row := range answer.Results {
		pages = append(pages, web.Document(row.URL.String(), row.Title.String(), cmp.Or(row.RawContent, row.Content).String()))
	}
	// Tavily's reason for a page reaches the model in the form a failed answer does
	for _, row := range answer.FailedResults {
		pages = append(pages, web.Unread(row.URL.String(), cmp.Or(mcp.BodyHead(row.Error.String()), "extraction failed")))
	}
	for _, url := range answer.FailedURLs {
		pages = append(pages, web.Unread(url.String(), "extraction failed"))
	}
	return pages, nil
}
