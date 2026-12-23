package web

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// freeEndpoint is the anonymous Exa MCP endpoint for the free tier.
const freeEndpoint = "https://mcp.exa.ai/mcp"

// labels lists the field prefixes starting lines in Exa search output blocks.
var labels = []string{"Title:", "URL:", "Highlights:", "Published:", "Author:"}

// freeSearch queries the free Exa MCP endpoint and parses text result blocks.
func freeSearch(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	text, err := web.FreeMCP(ctx, cfg, freeEndpoint, "web_search_exa", map[string]any{"query": query, "numResults": max(1, limit)})
	if err != nil {
		return web.Failed(freeFailure("search", err)), nil
	}
	return web.Found(parse(text, limit)), nil
}

// parse extracts hits from "---"-separated blocks up to limit (unlimited when 0), skipping blocks without a URL.
func parse(text string, limit int) []web.Hit {
	hits := []web.Hit{}
	for block := range strings.SplitSeq(text, "\n---\n") {
		var title, url string
		var highlights []string
		within := false
		for line := range strings.Lines(block) {
			line = strings.TrimSpace(line)
			labeled := slices.ContainsFunc(labels, func(label string) bool { return strings.HasPrefix(line, label) })
			switch {
			case strings.HasPrefix(line, "Title:"):
				title = strings.TrimSpace(strings.TrimPrefix(line, "Title:"))
			case strings.HasPrefix(line, "URL:"):
				url = strings.TrimSpace(strings.TrimPrefix(line, "URL:"))
			case within && line != "" && !labeled:
				highlights = append(highlights, line)
			}
			if labeled {
				within = strings.HasPrefix(line, "Highlights:")
			}
		}
		if url != "" {
			hits = append(hits, web.Hit{URL: url, Title: title, Description: strings.Join(highlights, " "), Position: len(hits) + 1})
		}
		if limit != 0 && len(hits) >= limit {
			break
		}
	}
	return hits
}

// freeExtract fetches each URL individually through the free Exa MCP endpoint.
func freeExtract(ctx context.Context, cfg *config.Config, urls []string) ([]*web.Page, error) {
	pages := make([]*web.Page, len(urls))
	for i, url := range urls {
		pages[i] = fetch(ctx, cfg, url)
	}
	return pages, nil
}

// fetch retrieves a single URL via the free Exa MCP endpoint and surfaces origin HTTP status errors when present.
func fetch(ctx context.Context, cfg *config.Config, url string) *web.Page {
	text, err := web.FreeMCP(ctx, cfg, freeEndpoint, "web_fetch_exa", map[string]any{"urls": []string{url}})
	if err != nil {
		if code, ok := crawlStatus(err.Error()); ok {
			if origin := web.OriginError(code, ""); origin != "" {
				return web.Unread(url, origin)
			}
		}
		return web.Unread(url, freeFailure("extract", err))
	}
	return web.Document(url, heading(text), text)
}

func heading(text string) string {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "# "); ok {
			return strings.TrimSpace(rest)
		}
		if rest, ok := strings.CutPrefix(line, "Title:"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

func freeFailure(kind string, err error) string {
	return web.FreeFailure(title, kind, err, keyEnv, site, true)
}
