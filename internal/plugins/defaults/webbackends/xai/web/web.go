package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/xai/hosted"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Tool is the xAI server-side web search tool identifier.
const Tool = "web_search"

const (
	// Maximum number of domains per search filter.
	maxDomains = 5
	// Maximum characters preceding a citation kept as its description.
	lead = 200
)

// braced finds the braced block in an answer that a reasoning model wrapped in prose, compiled on first use.
var braced = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\{[\s\S]*\}`) })

type backends struct {
	providers *provider.Registry
	creds     *credentials.Registry
	chooser   hosted.Chooser
}

// Register registers the xAI web search backend using chooser to select target models.
func Register(registry *web.Registry, providers *provider.Registry, creds *credentials.Registry, chooser hosted.Chooser) {
	registry.Register(backends{providers, creds, chooser})
}

func (b backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     "xai",
		Title:    "xAI web search",
		About:    "Web search with your xAI account",
		Settings: []string{xaiconfig.Model, xaiconfig.Timeout, xaiconfig.AllowedDomains, xaiconfig.ExcludedDomains},
		Plans: []web.Plan{{
			Title:  "Your xAI account",
			Badge:  "paid",
			About:  "Uses your Grok sign-in or xAI API key",
			Prompt: "Grok sign-in or xAI API key",
			Link:   "https://console.x.ai/",
			SignIn: xaiconfig.Lender,
		}},
		Search:   b.search,
		Ready:    b.ready,
		Explicit: true,
	}}
}

// bearer resolves xAI search credentials, preferring Grok OAuth over an API key.
func (b backends) bearer(ctx context.Context, cfg *config.Config) (web.Bearer, bool) {
	return web.Borrow(ctx, b.providers, b.creds, cfg, xaiconfig.Lender, false)
}

// ready reports whether stored xAI credentials exist without triggering token renewal.
func (b backends) ready(cfg *config.Config) bool {
	_, ok := web.ViewBorrowed(b.providers, b.creds, cfg, xaiconfig.Lender, false)
	return ok
}

type request struct {
	Model   string      `json:"model"`
	Input   []message   `json:"input"`
	Tools   []webSearch `json:"tools"`
	Include []string    `json:"include"`
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type webSearch struct {
	Type    string   `json:"type"`
	Filters *filters `json:"filters,omitempty"`
}

type filters struct {
	AllowedDomains  []string `json:"allowed_domains,omitempty"`
	ExcludedDomains []string `json:"excluded_domains,omitempty"`
}

// reply represents the subset of an xAI Responses API payload used by web search.
type reply struct {
	Output []struct {
		Type    string `json:"type"`
		Content []struct {
			Type        string       `json:"type"`
			Text        string       `json:"text"`
			Annotations []annotation `json:"annotations"`
		} `json:"content"`
	} `json:"output"`
	Citations []string `json:"citations"`
	// Populated when the API returns a structured error object.
	Error map[string]web.Text `json:"error"`
}

type annotation struct {
	Type       string          `json:"type"`
	URL        web.Text        `json:"url"`
	StartIndex json.RawMessage `json:"start_index"`
	EndIndex   json.RawMessage `json:"end_index"`
}

// search runs an xAI Responses API web_search query and parses the JSON results.
func (b backends) search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	bearer, ok := b.bearer(ctx, cfg)
	if !ok {
		return web.Failed("No xAI credentials found. Ask the user to connect an xAI API key or Grok account (SuperGrok) under xAI in /providers, or to set XAI_API_KEY."), nil
	}
	limit = max(1, min(limit, 100))
	tool, ok := filtered(cfg)
	if !ok {
		return web.Failed("Allowed sites and Excluded sites on the /web xAI web search page cannot both be set."), nil
	}
	send := func(ask hosted.Ask) (*web.Response, error) {
		call := web.Request{
			Method: http.MethodPost,
			URL:    bearer.BaseURL + "/responses",
			Base:   bearer.BaseURL,
			Shown:  bearer.Shown,
			Header: map[string]string{"Authorization": "Bearer " + bearer.Key, "User-Agent": provider.UserAgent("Icebath-Agent")},
			Body: request{
				Model:   ask.Model,
				Input:   []message{{Role: "user", Content: prompt(query, limit)}},
				Tools:   []webSearch{tool},
				Include: []string{"no_inline_citations"},
			},
			Timeout: cfg.GetDuration(xaiconfig.Timeout),
		}
		response, err := web.Send(ctx, cfg, call)
		// Renew expired Grok OAuth credentials once on 401 Unauthorized and retry.
		if err == nil && response.Status == http.StatusUnauthorized && bearer.OAuth &&
			web.RenewBorrowed(ctx, b.providers, b.creds, cfg, xaiconfig.Lender) == nil {
			if fresh, ok := b.bearer(ctx, cfg); ok && fresh.Key != bearer.Key {
				bearer = fresh
				call.Header["Authorization"] = "Bearer " + fresh.Key
				response, err = web.Send(ctx, cfg, call)
			}
		}
		return response, err
	}
	response, _, err := b.chooser.Do(ctx, cfg, bearer.Source, cfg.GetString(xaiconfig.Model), "", send)
	if errors.Is(err, hosted.ErrNoModel) {
		return web.Failed("xAI web search needs a model because xAI did not list any for your account. Ask the user to set " +
			xaiconfig.Model + "."), nil
	}
	if err != nil {
		return web.Failed("Could not reach xAI: " + err.Error()), nil
	}
	return answered(response, limit)
}

// answered parses an xAI search response. Non-2xx statuses and API error objects fail with a sanitized single-line snippet from mcp.BodyHead.
func answered(response *web.Response, limit int) (*web.Results, error) {
	if !response.OK() {
		message := fmt.Sprintf("xAI web search returned HTTP %d: %s", response.Status, mcp.BodyHead(response.Text()))
		return web.Failed(strings.TrimRightFunc(message, unicode.IsSpace)), nil
	}
	text := web.Decoded(response.Header.Get("Content-Type"), response.Body)
	var answer reply
	if _, invalid := errors.AsType[*json.SyntaxError](json.Unmarshal(text, &answer)); invalid {
		return web.Failed("Could not parse xAI Responses API reply as JSON"), nil
	}
	if !bytes.HasPrefix(bytes.TrimSpace(text), []byte("{")) {
		return nil, errors.New("xAI Responses API response is not a JSON object")
	}
	if answer.Error != nil {
		msg := cmp.Or(mcp.BodyHead(answer.Error["message"].String()), mcp.BodyHead(answer.Error["code"].String()), "unknown error")
		return web.Failed(strings.TrimRightFunc("xAI returned an error: "+msg, unicode.IsSpace)), nil
	}
	return web.Found(results(answer, limit)), nil
}

// filtered builds the web_search tool with configured domain filters, returning false if both allow and exclude lists are non-empty.
func filtered(cfg *config.Config) (webSearch, bool) {
	allowed, excluded := domains(cfg, xaiconfig.AllowedDomains), domains(cfg, xaiconfig.ExcludedDomains)
	tool := webSearch{Type: Tool}
	switch {
	case len(allowed) > 0 && len(excluded) > 0:
		return tool, false
	case len(allowed) > 0 || len(excluded) > 0:
		tool.Filters = &filters{AllowedDomains: allowed, ExcludedDomains: excluded}
	}
	return tool, true
}

// domains returns up to maxDomains non-empty trimmed entries from a filter setting.
func domains(cfg *config.Config, key string) []string {
	var out []string
	for _, domain := range cfg.GetStringSlice(key) {
		if domain = strings.TrimSpace(domain); domain != "" {
			out = append(out, domain)
		}
	}
	return out[:min(len(out), maxDomains)]
}

// prompt builds the user prompt requesting a single JSON results object.
func prompt(query string, limit int) string {
	return "Use the web_search tool to find current information for the query below, then respond with ONLY a single " +
		"JSON object, with no prose, no markdown fences and no inline citation links, matching this exact schema:\n\n" +
		`{"results": [{"title": "string", "url": "string", "description": "1-2 sentence summary"}]}` + "\n\n" +
		"Return at most " + strs.Count(limit, "result") + ", ordered by relevance, with absolute https:// URLs. If no usable results exist, return " +
		`{"results": []}.` + "\n\nQuery: " + query
}

// results extracts search hits from output text JSON, falling back to url_citation annotations or the top-level citation list.
func results(answer reply, limit int) []web.Hit {
	var texts []string
	var annotations []annotation
	for _, item := range answer.Output {
		if item.Type != "message" {
			continue
		}
		for _, content := range item.Content {
			if content.Type != "output_text" {
				continue
			}
			if strings.TrimSpace(content.Text) != "" {
				texts = append(texts, content.Text)
			}
			annotations = append(annotations, content.Annotations...)
		}
	}
	for _, text := range texts {
		if hits := parsed(text, limit); len(hits) > 0 {
			return hits
		}
	}
	if hits := cited(annotations, strings.Join(texts, "\n"), limit); len(hits) > 0 {
		return hits
	}
	return listed(answer.Citations, limit)
}

// parsed extracts search hits from JSON text or a braced JSON block embedded in prose.
func parsed(text string, limit int) []web.Hit {
	candidates := []string{text}
	if block := braced().FindString(text); block != "" && block != text {
		candidates = append(candidates, block)
	}
	for _, candidate := range candidates {
		var answer struct {
			Results []struct {
				Title       web.Text `json:"title"`
				URL         web.Text `json:"url"`
				Description web.Text `json:"description"`
			} `json:"results"`
		}
		// Ignore non-matching JSON shapes and continue to fallback parsers.
		json.Unmarshal([]byte(candidate), &answer)
		var hits []web.Hit
		for _, row := range answer.Results[:min(limit, len(answer.Results))] {
			if url := strings.TrimSpace(row.URL.String()); url != "" {
				hits = append(hits, web.Hit{Title: strings.TrimSpace(row.Title.String()), URL: url,
					Description: strings.TrimSpace(row.Description.String()), Position: len(hits) + 1})
			}
		}
		if len(hits) > 0 {
			return hits
		}
	}
	return nil
}

// cited converts unique url_citation annotations into hits using preceding text as descriptions.
func cited(annotations []annotation, text string, limit int) []web.Hit {
	runes := []rune(text)
	seen := map[string]bool{}
	var hits []web.Hit
	for _, note := range annotations {
		url := strings.TrimSpace(note.URL.String())
		if note.Type != "url_citation" || url == "" || seen[url] {
			continue
		}
		seen[url] = true
		description := ""
		start, startSet := whole(note.StartIndex)
		end, endSet := whole(note.EndIndex)
		if startSet && endSet && 0 <= start && start < end && end <= len(runes) {
			description = strings.TrimSpace(string(runes[max(0, start-lead):start]))
		}
		hits = append(hits, web.Hit{URL: url, Description: description, Position: len(hits) + 1})
		if len(hits) >= limit {
			break
		}
	}
	return hits
}

// listed converts top-level citation URLs into position-numbered hits.
func listed(citations []string, limit int) []web.Hit {
	var hits []web.Hit
	for i, url := range citations[:min(limit, len(citations))] {
		if url = strings.TrimSpace(url); url != "" {
			hits = append(hits, web.Hit{URL: url, Position: i + 1})
		}
	}
	return hits
}

// whole parses raw JSON as an integer and reports whether parsing succeeded.
func whole(raw json.RawMessage) (int, bool) {
	n, err := strconv.Atoi(string(raw))
	return n, err == nil
}
