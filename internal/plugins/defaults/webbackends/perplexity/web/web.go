package web

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	perplexityconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/perplexity/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	keyLink = "https://www.perplexity.ai/account/api"
	timeout = 60 * time.Second
	// maxResults is the maximum number of results per Perplexity search.
	maxResults = 20
	// Snippet token limits across all pages and per page.
	maxTokens        = 16384
	maxTokensPerPage = 4096
	// maxQuery caps the generated snippet relevance query length.
	maxQuery = 500
)

type backends struct{}

func Register(registry *web.Registry) {
	registry.Register(backends{})
}

func (backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     "perplexity",
		Title:    "Perplexity",
		About:    "Ranked search results with relevant page excerpts",
		Settings: []string{perplexityconfig.APIKey, perplexityconfig.BaseURL},
		Plans: []web.Plan{{
			Title:  "Paid plan",
			Badge:  "paid",
			About:  "Ranked, dated search results and relevant page excerpts",
			Tier:   webconfig.Paid,
			Key:    perplexityconfig.APIKey,
			Prompt: "Perplexity API key",
			Link:   keyLink,
		}},
		Search:  search,
		Extract: extract,
		Ready:   func(cfg *config.Config) bool { return key(cfg) != "" },
		Rank:    4,
	}}
}

func key(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(perplexityconfig.APIKey))
}

// post sends a JSON POST request to Perplexity and decodes the response into v, returning a sanitized user-facing failure string or transport error.
func post(ctx context.Context, cfg *config.Config, endpoint string, payload, v any) (string, error) {
	key := key(cfg)
	if key == "" {
		return "PERPLEXITY_API_KEY is not set. Get a key at " + keyLink, nil
	}
	base, shown := web.Address(cfg, perplexityconfig.BaseURL, perplexityconfig.DefaultBaseURL)
	response, err := web.Send(ctx, cfg, web.Request{
		Method: http.MethodPost,
		URL:    base + "/" + endpoint,
		Base:   base,
		Shown:  shown,
		Header: map[string]string{
			"Authorization":      "Bearer " + key,
			"HTTP-Referer":       "https://github.com/lotekrelay/icebath",
			"X-Title":            "icebath",
			"User-Agent":         provider.UserAgent("IcebathAgent"),
			"X-Pplx-Integration": "icebath-agent",
		},
		Body:    payload,
		Timeout: timeout,
	})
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
	Snippet web.Text `json:"snippet"`
}

func search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	var answer struct {
		Results []result `json:"results"`
	}
	payload := map[string]any{"query": query, "max_results": max(1, min(limit, maxResults)), "search_context_size": "low"}
	failure, err := post(ctx, cfg, "search", payload, &answer)
	switch {
	case err != nil:
		return web.Failed(web.Failure("Perplexity", "search", err)), nil
	case failure != "":
		return web.Failed(failure), nil
	}
	hits := make([]web.Hit, len(answer.Results))
	for i, row := range answer.Results {
		hits[i] = web.Hit{Title: row.Title.String(), URL: row.URL.String(), Description: row.Snippet.String(), Position: i + 1}
	}
	return web.Found(hits), nil
}

type snippet struct {
	URL   web.Text `json:"url"`
	Text  web.Text `json:"text"`
	Error web.Text `json:"error"`
}

// extract fetches relevant snippets for each URL in order, preserving requested order and reporting per-URL errors.
func extract(ctx context.Context, cfg *config.Config, urls []string, _ string) ([]*web.Page, error) {
	var answer struct {
		Results []json.RawMessage `json:"results"`
	}
	payload := map[string]any{"query": relevance(urls), "urls": urls, "max_tokens": maxTokens, "max_tokens_per_page": maxTokensPerPage}
	failure, err := post(ctx, cfg, "sdk/content/snippets", payload, &answer)
	switch {
	case err != nil:
		return web.Unreadable(urls, web.Failure("Perplexity", "extract", err)), nil
	case failure != "":
		return web.Unreadable(urls, failure), nil
	}
	found := map[string]snippet{}
	for _, raw := range answer.Results {
		var row snippet
		if json.Unmarshal(raw, &row) == nil {
			found[row.URL.String()] = row
		}
	}
	pages := make([]*web.Page, len(urls))
	for i, url := range urls {
		row := found[url]
		page := &web.Page{URL: url, Content: row.Text.String()}
		switch {
		case row.Error != "":
			page.Error = cmp.Or(mcp.BodyHead(row.Error.String()), "extraction failed")
		case row.Text == "":
			page.Error = "no content returned"
		}
		pages[i] = page
	}
	return pages, nil
}

// reference splits a URI reference into authority and path per RFC 3986 Appendix B, compiled on first use.
var reference = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(?:[A-Za-z][A-Za-z0-9+.\-]*:)?(?://([^/?#]*))?([^?#]*)`)
})

// separators turns the dashes, underscores and slashes of a path into spaces, built on first use.
var separators = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer("-", " ", "_", " ", "/", " ") })

// relevance builds a snippet query from lowercase path words (or hosts for root URLs), falling back to raw URLs.
func relevance(urls []string) string {
	var words []string
	seen := map[string]bool{}
	splitter, spaced := reference(), separators()
	for _, raw := range urls {
		parts := splitter.FindStringSubmatch(raw)
		authority, path := parts[1], unparameterized(parts[2])
		for _, token := range strings.Fields(spaced.Replace(path)) {
			if lower := strings.ToLower(token); !seen[lower] && !number(token) {
				seen[lower] = true
				words = append(words, lower)
			}
		}
		if strings.Trim(path, "/") == "" {
			words = append(words, authority)
			seen[authority] = true
		}
	}
	return strs.Head(cmp.Or(strings.Join(words, " "), strings.Join(urls, " ")), maxQuery)
}

// unparameterized strips ;parameter suffixes from path segments.
func unparameterized(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i], _, _ = strings.Cut(segment, ";")
	}
	return strings.Join(segments, "/")
}

func number(word string) bool {
	return strings.IndexFunc(word, func(r rune) bool { return !unicode.IsDigit(r) }) < 0
}
