package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	exaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/exa/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

const (
	name  = "exa"
	title = "Exa"
	site  = "https://exa.ai"
	// keyEnv is the key's environment variable, which failures mention
	keyEnv     = "EXA_API_KEY"
	endpoint   = "https://api.exa.ai"
	missingKey = keyEnv + " environment variable not set. Get your API key at " + site
	// Longest a call to the API may take
	timeout = 600 * time.Second
)

type backends struct{}

func Register(registry *web.Registry) {
	registry.Register(backends{})
}

func (backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     name,
		Title:    title,
		About:    "Search by meaning and page reading, free with limits",
		Settings: []string{exaconfig.APIKey},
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
				About:  "Your API key, with no slowdowns",
				Tier:   webconfig.Paid,
				Key:    exaconfig.APIKey,
				Prompt: "Exa API key",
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
		Rank: 5,
	}}
}

func key(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(exaconfig.APIKey))
}

type searchRequest struct {
	Query      string         `json:"query"`
	Contents   searchContents `json:"contents"`
	NumResults int            `json:"numResults"`
}

type searchContents struct {
	Highlights bool `json:"highlights"`
}

type contentsRequest struct {
	URLs []string `json:"urls"`
	Text bool     `json:"text"`
}

// search searches Exa and returns each result's passages that are relevant to the query.
func search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	token := key(cfg)
	if token == "" {
		return web.Failed(missingKey), nil
	}
	body, err := post(ctx, cfg, token, "/search", searchRequest{Query: query, Contents: searchContents{Highlights: true}, NumResults: limit})
	if err != nil {
		return web.Failed(web.Failure(title, "search", err)), nil
	}
	rows, _, err := read(body, false)
	if err != nil {
		return web.Failed(web.Failure(title, "search", err)), nil
	}
	hits := make([]web.Hit, len(rows))
	for i, row := range rows {
		hits[i] = web.Hit{URL: row.URL.String(), Title: row.Title.String(), Description: strings.Join(row.Highlights, " "), Position: i + 1}
	}
	return web.Found(hits), nil
}

// extract returns each page's text, then the pages that Exa could not read, from its statuses.
func extract(ctx context.Context, cfg *config.Config, urls []string, _ string) ([]*web.Page, error) {
	token := key(cfg)
	if token == "" {
		return web.Unreadable(urls, missingKey), nil
	}
	body, err := post(ctx, cfg, token, "/contents", contentsRequest{URLs: urls, Text: true})
	if err != nil {
		return web.Unreadable(urls, web.Failure(title, "extract", err)), nil
	}
	rows, statuses, err := read(body, true)
	if err != nil {
		return web.Unreadable(urls, web.Failure(title, "extract", err)), nil
	}
	pages := make([]*web.Page, 0, len(rows)+len(statuses))
	for _, row := range rows {
		pages = append(pages, web.Document(row.URL.String(), row.Title.String(), row.Text.String()))
	}
	for _, status := range statuses {
		if status.Status == "error" {
			pages = append(pages, status.page())
		}
	}
	return pages, nil
}

// post returns the API's JSON answer to a call for the settings' profile. A failed status, or a body that is not JSON, is reported directly.
func post(ctx context.Context, cfg *config.Config, token, path string, payload any) ([]byte, error) {
	response, err := web.Send(ctx, cfg, web.Request{
		Method:  http.MethodPost,
		URL:     endpoint + path,
		Header:  map[string]string{"x-api-key": token, "x-exa-integration": "icebath-agent"},
		Body:    payload,
		Timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	return answered(response)
}

// answered returns the JSON body of an answer. A failed status, or a body that is not JSON, is reported directly with the head of what
// Exa sent: on one line, cut to 300 characters and with every credential and hidden character masked (mcp.BodyHead), because the model
// and the user read it
func answered(response *web.Response) ([]byte, error) {
	if response.Status >= 400 {
		return nil, web.Verbatim(fmt.Sprintf("Request failed with status code %d: %s", response.Status, mcp.BodyHead(response.Text())))
	}
	body := web.Decoded(response.Header.Get("Content-Type"), response.Body)
	if json.Valid(body) {
		return body, nil
	}
	text := mcp.BodyHead(response.Text())
	if text == "" {
		return nil, web.Verbatim(fmt.Sprintf("Expected a JSON response but received an empty body (status %d).", response.Status))
	}
	return nil, web.Verbatim(fmt.Sprintf("Expected a JSON response but received a non-JSON body (status %d): %s", response.Status, text))
}
