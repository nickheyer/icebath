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
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/xai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/xai/hosted"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Tool is the type of xAI's server-side web search tool.
const Tool = "web_search"

const (
	// maxDomains is the domain limit for one filter.
	maxDomains = 5
	// Characters of the answer before a citation kept as its description
	lead = 200
)

// braced finds the braced block in an answer that a reasoning model wrapped in prose.
var braced = regexp.MustCompile(`\{[\s\S]*\}`)

type backends struct {
	providers *provider.Registry
	creds     *credentials.Registry
	chooser   hosted.Chooser
}

// Register registers the xAI web search backend. chooser chooses the xAI model each search goes to.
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
			SignIn: web.XAIOAuth,
		}},
		Search:   b.search,
		Ready:    b.ready,
		Explicit: true,
	}}
}

// bearer returns the bearer for a search in the context, the Grok sign-in first.
func (b backends) bearer(ctx context.Context, cfg *config.Config) (web.XAI, bool) {
	return web.XAIBearer(ctx, b.providers, b.creds, cfg, false)
}

// ready reports whether the profile has a bearer for a search, for the pages and service choices that show whether xAI can search. The
// credential is read from storage, and nothing is renewed while they wait.
func (b backends) ready(cfg *config.Config) bool {
	_, ok := web.ViewXAIBearer(b.providers, b.creds, cfg, false)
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

// reply is a Responses API reply. Parts with another shape do not contain anything a search reads, and are left empty.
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
	// Set only when the error is an object
	Error map[string]web.Text `json:"error"`
}

type annotation struct {
	Type       string          `json:"type"`
	URL        web.Text        `json:"url"`
	StartIndex json.RawMessage `json:"start_index"`
	EndIndex   json.RawMessage `json:"end_index"`
}

// Asks an xAI model to search with the web_search tool and to answer with the results as JSON
func (b backends) search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	bearer, ok := b.bearer(ctx, cfg)
	if !ok {
		return web.Failed("No xAI credentials found. Ask the user to connect an xAI API key or Grok account (SuperGrok) under xAI in /providers, or to set XAI_API_KEY."), nil
	}
	limit = max(1, min(limit, 100))
	tool, ok := filtered(cfg)
	if !ok {
		return web.Failed("Allowed and Excluded on the /web xAI web search page cannot both be set, because xAI refuses that."), nil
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
		// A Grok sign-in refused once is renewed and tried again
		if err == nil && response.Status == http.StatusUnauthorized && bearer.OAuth &&
			web.RenewXAI(ctx, b.providers, b.creds, cfg) == nil {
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
		return web.Failed("xAI web search needs a model because xAI did not list any for your account. Set Model on the /web xAI web " +
			"search page."), nil
	}
	if err != nil {
		return web.Failed("Could not reach xAI: " + err.Error()), nil
	}
	return answered(response, limit)
}

// answered reads xAI's reply to a search. A failed status, and an error object in a reply of 200, fail the search with xAI's words on one
// line, cut to 300 characters and with every credential and hidden character masked (mcp.BodyHead), because the model and the user read
// them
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
		return nil, errors.New("The xAI Responses API reply is not a JSON object.")
	}
	if answer.Error != nil {
		said := cmp.Or(mcp.BodyHead(answer.Error["message"].String()), mcp.BodyHead(answer.Error["code"].String()), "unknown error")
		return web.Failed(strings.TrimRightFunc("xAI returned an error: "+said, unicode.IsSpace)), nil
	}
	return web.Found(results(answer, limit)), nil
}

// filtered returns the web_search tool with the settings' domain filters. It returns false when both kinds are set, because xAI refuses that.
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

// Domains a filter setting names, blank ones left out, at most five
func domains(cfg *config.Config, key string) []string {
	var out []string
	for _, domain := range cfg.GetStringSlice(key) {
		if domain = strings.TrimSpace(domain); domain != "" {
			out = append(out, domain)
		}
	}
	return out[:min(len(out), maxDomains)]
}

// Asks for one JSON object of results and nothing else
func prompt(query string, limit int) string {
	return "Use the web_search tool to find current information for the query below, then respond with ONLY a single " +
		"JSON object, with no prose, no markdown fences and no inline citation links, matching this exact schema:\n\n" +
		`{"results": [{"title": "string", "url": "string", "description": "1-2 sentence summary"}]}` + "\n\n" +
		"Return at most " + strs.Count(limit, "result") + ", ordered by relevance, with absolute https:// URLs. If no usable results exist, return " +
		`{"results": []}.` + "\n\nQuery: " + query
}

// results returns the reply's rows: the JSON object in its text, otherwise its url_citation annotations, otherwise its citation list.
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

// parsed returns the rows in the JSON results object that the text is, or that the text wraps in prose.
func parsed(text string, limit int) []web.Hit {
	candidates := []string{text}
	if block := braced.FindString(text); block != "" && block != text {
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
		// Text with another shape does not contain any rows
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

// cited returns a row for each url_citation annotation, each URL once, described by the text before its citation.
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

// listed returns a row for each cited URL in the reply, numbered by its position.
func listed(citations []string, limit int) []web.Hit {
	var hits []web.Hit
	for i, url := range citations[:min(limit, len(citations))] {
		if url = strings.TrimSpace(url); url != "" {
			hits = append(hits, web.Hit{URL: url, Position: i + 1})
		}
	}
	return hits
}

// whole returns the JSON value as a whole number, and whether the value is a whole number.
func whole(raw json.RawMessage) (int, bool) {
	n, err := strconv.Atoi(string(raw))
	return n, err == nil
}
