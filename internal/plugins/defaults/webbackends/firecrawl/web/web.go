package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	firecrawlconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

const (
	name  = "firecrawl"
	title = "Firecrawl"
	// site is the Firecrawl URL referenced in keyless failure messages.
	site = "https://firecrawl.dev"
)

const (
	unconfigured = "Firecrawl is not configured. Ask the user to set the API key in " + firecrawlconfig.APIKey + ", or the address of " +
		"a self-hosted Firecrawl in " + firecrawlconfig.APIURL + "."
	timedOut = "Scrape timed out after 60s because the page may be too large or unresponsive. Try browser_exec instead."
)

type backends struct{}

func Register(registry *web.Registry) {
	registry.Register(backends{})
}

func (backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     name,
		Title:    title,
		About:    "Search and page extraction via Firecrawl Cloud or self-hosted",
		Settings: []string{firecrawlconfig.APIKey, firecrawlconfig.APIURL},
		Plans: []web.Plan{
			{
				Title:  "Firecrawl cloud",
				Badge:  "free or paid",
				About:  "Free keyless tier or your own Firecrawl API key",
				Key:    firecrawlconfig.APIKey,
				Prompt: "Firecrawl API key, or leave blank for free tier",
				Link:   "https://docs.firecrawl.dev/introduction",
			},
			{
				Title:  "Self-hosted",
				Badge:  "free · self-hosted",
				About:  "Self-hosted Firecrawl server, such as via Docker",
				Key:    firecrawlconfig.APIURL,
				Prompt: "Your Firecrawl server address, such as http://localhost:3002",
			},
		},
		Search:  search,
		Extract: extract,
		Ready: func(cfg *config.Config) bool {
			return key(cfg) != "" || address(cfg) != "" || web.Picked(cfg, name)
		},
		Free:     &web.Free{Search: freeSearch, Extract: freeExtract, Used: keyless, Raises: true},
		Parser:   &web.Parser{Ready: func(cfg *config.Config) bool { return key(cfg) != "" }, Parse: parse},
		Rank:     1,
		Fallback: true,
	}}
}

func key(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(firecrawlconfig.APIKey))
}

// address returns the configured self-hosted URL, or an empty string for the cloud default.
func address(cfg *config.Config) string {
	if set := strings.TrimRight(strings.TrimSpace(cfg.GetString(firecrawlconfig.APIURL)), "/"); set != cloud {
		return set
	}
	return ""
}

// keyless reports whether requests should use the free tier without an API key or custom URL.
func keyless(cfg *config.Config) bool {
	return key(cfg) == "" && address(cfg) == "" && web.Keyless(cfg, name, "")
}

// resolve returns a Firecrawl client from configured credentials or explicit selection, or an error explaining missing configuration.
func resolve(cfg *config.Config, pin string) (client, error) {
	if key, address := key(cfg), address(cfg); key != "" || address != "" {
		base, shown := web.Address(cfg, firecrawlconfig.APIURL, cloud)
		return client{cfg: cfg, base: base, shown: shown, key: key}, nil
	}
	if web.Picked(cfg, name) {
		return client{cfg: cfg, base: cloud}, nil
	}
	if chosen := cmp.Or(web.Chosen(cfg, pin), web.Chosen(cfg, webconfig.Backend)); chosen != "" {
		return client{}, fmt.Errorf("web is configured to use %s, but neither %s nor %s is set. Pick another provider with /web.",
			chosen, firecrawlconfig.APIKeyEnv, firecrawlconfig.APIURLEnv)
	}
	return client{}, errors.New(unconfigured)
}

func search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	c, err := resolve(cfg, webconfig.SearchBackend)
	if err != nil {
		return nil, err
	}
	hits, err := c.search(ctx, query, limit)
	if err != nil {
		return web.Failed(web.Failure(title, "search", err)), nil
	}
	return web.Found(hits), nil
}

// extract scrapes each URL in the requested format (defaulting to markdown and html), recording failures per page.
func extract(ctx context.Context, cfg *config.Config, urls []string, format string) ([]*web.Page, error) {
	formats := []string{"markdown", "html"}
	if format == "markdown" || format == "html" {
		formats = []string{format}
	}
	c, err := resolve(cfg, webconfig.ExtractBackend)
	pages := make([]*web.Page, len(urls))
	for i, url := range urls {
		if ctx.Err() != nil {
			pages[i] = web.Unread(url, "Interrupted")
			continue
		}
		if block := web.Blocked(cfg, url); block != nil {
			pages[i] = &web.Page{URL: url, Error: block.Message, Blocked: block}
			continue
		}
		if err != nil {
			pages[i] = web.Unread(url, err.Error())
			continue
		}
		pages[i] = c.read(ctx, cfg, url, formats, format)
	}
	return pages, nil
}

// remoteSafe judges target for a remote Firecrawl fetcher, enforcing private-address and metadata rules while allowing hostnames that only the remote service resolves.
func remoteSafe(cfg *config.Config, target string) bool {
	return web.Judge(cfg, target, web.Policy{Private: web.WebPolicy(cfg).Private, Remote: true}) == nil
}

// read scrapes a single URL, checks the final redirect target against safety and blocklist rules, and attaches origin status errors.
func (c client) read(ctx context.Context, cfg *config.Config, url string, formats []string, format string) *web.Page {
	if !remoteSafe(cfg, url) {
		return web.Unread(url, web.BlockedPrivate)
	}
	if block := web.Blocked(cfg, url); block != nil {
		return &web.Page{URL: url, Error: block.Message, Blocked: block}
	}
	run, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, meta, err := c.scrape(run, url, formats, timeout)
	if err != nil {
		if errors.Is(run.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return web.Unread(url, timedOut)
		}
		return web.Unread(url, err.Error())
	}
	final, heading := cmp.Or(string(meta.URL), url), string(meta.Title)
	if !remoteSafe(cfg, final) {
		return &web.Page{URL: final, Title: heading, Error: web.BlockedPrivate}
	}
	if block := web.Blocked(cfg, final); block != nil {
		return &web.Page{URL: final, Title: heading, Error: block.Message, Blocked: block}
	}
	content := string(body.Markdown)
	switch {
	case format == "markdown", format == "" && content != "":
	case body.HTML != "":
		content = string(body.HTML)
	}
	page := &web.Page{URL: final, Title: heading, Content: content, Source: cmp.Or(string(meta.SourceURL), string(meta.SourceSnake), url)}
	return page.WithStatus(meta.status(), meta.reason())
}

// freeSearch runs an anonymous search against the Firecrawl cloud API.
func freeSearch(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	hits, err := client{cfg: cfg, base: cloud}.search(ctx, query, limit)
	if err != nil {
		return web.Failed(web.FreeFailure(title, "search", err, firecrawlconfig.APIKeyEnv, site, true)), nil
	}
	return web.Found(hits), nil
}

// freeExtract scrapes each URL anonymously as Markdown on Firecrawl cloud.
func freeExtract(ctx context.Context, cfg *config.Config, urls []string) ([]*web.Page, error) {
	c := client{cfg: cfg, base: cloud}
	pages := make([]*web.Page, len(urls))
	for i, url := range urls {
		if !remoteSafe(cfg, url) {
			pages[i] = web.Unread(url, web.BlockedPrivate)
			continue
		}
		if block := web.Blocked(cfg, url); block != nil {
			pages[i] = &web.Page{URL: url, Error: block.Message, Blocked: block}
			continue
		}
		body, meta, err := c.scrape(ctx, url, []string{"markdown"}, 0)
		if err != nil {
			pages[i] = web.Unread(url, web.FreeFailure(title, "extract", err, firecrawlconfig.APIKeyEnv, site, false))
			continue
		}
		final, heading := cmp.Or(string(meta.URL), url), string(meta.Title)
		if !remoteSafe(cfg, final) {
			pages[i] = &web.Page{URL: final, Title: heading, Error: web.BlockedPrivate}
			continue
		}
		if block := web.Blocked(cfg, final); block != nil {
			pages[i] = &web.Page{URL: final, Title: heading, Error: block.Message, Blocked: block}
			continue
		}
		page := &web.Page{URL: final, Title: heading, Content: cmp.Or(string(body.Markdown), string(body.HTML)), Source: url}
		pages[i] = page.WithStatus(meta.status(), meta.reason())
	}
	return pages, nil
}
