package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	firecrawlconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// cloud is the default Firecrawl cloud API base URL.
const cloud = firecrawlconfig.Cloud

// timeout is the HTTP and scrape timeout for Firecrawl requests.
const timeout = 60 * time.Second

// client calls a Firecrawl instance at base using key. shown is the unexpanded URL displayed in errors.
type client struct {
	cfg              *config.Config
	base, key, shown string
}

// post sends a JSON POST request and returns the decoded response or a sanitized HTTP error.
func (c client) post(ctx context.Context, path string, payload any) (json.RawMessage, error) {
	header := map[string]string{}
	if c.key != "" {
		header["Authorization"] = "Bearer " + c.key
	}
	response, err := web.Send(ctx, c.cfg, web.Request{Method: http.MethodPost, URL: c.base + path, Header: header, Body: payload,
		Timeout: timeout, Base: c.base, Shown: c.shown})
	if err != nil {
		return nil, err
	}
	if response.Status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", response.Status, mcp.BodyHead(response.Text()))
	}
	var answer json.RawMessage
	if err := response.Decode(&answer); err != nil {
		return nil, err
	}
	return answer, nil
}

// search queries /v2/search with a default limit of 5.
func (c client) search(ctx context.Context, query string, limit int) ([]web.Hit, error) {
	if limit <= 0 {
		limit = 5
	}
	answer, err := c.post(ctx, "/v2/search", map[string]any{"query": query, "limit": limit})
	if err != nil {
		return nil, err
	}
	return hits(answer), nil
}

// scrape fetches url in the requested formats, passing wait as the server timeout when positive.
func (c client) scrape(ctx context.Context, url string, formats []string, wait time.Duration) (scraped, metadata, error) {
	request := map[string]any{"url": url, "formats": formats}
	if wait > 0 {
		request["timeout"] = wait.Milliseconds()
	}
	answer, err := c.post(ctx, "/v2/scrape", request)
	if err != nil {
		return scraped{}, metadata{}, err
	}
	var top struct {
		Data json.RawMessage `json:"data"`
	}
	var body scraped
	if object(answer, &top) && !object(top.Data, &body) {
		object(answer, &body)
	}
	var meta metadata
	object(body.Metadata, &meta)
	return body, meta, nil
}

// scraped represents the content and metadata fields of a Firecrawl scrape response.
type scraped struct {
	Markdown scalar          `json:"markdown"`
	HTML     scalar          `json:"html"`
	Metadata json.RawMessage `json:"metadata"`
}

// metadata is Firecrawl's metadata for a scraped page.
type metadata struct {
	Title scalar `json:"title"`
	// URL is the final URL after redirects.
	URL scalar `json:"url"`
	// SourceURL and SourceSnake capture the requested URL across camelCase and snake_case API variants.
	SourceURL   scalar `json:"sourceURL"`
	SourceSnake scalar `json:"source_url"`
	// StatusCode, StatusSnake, and Error capture origin HTTP status and failure details.
	StatusCode  any      `json:"statusCode"`
	StatusSnake any      `json:"status_code"`
	Error       web.Text `json:"error"`
}

// status returns StatusCode if valid, falling back to StatusSnake.
func (m metadata) status() any {
	if _, ok := web.Status(m.StatusCode); ok {
		return m.StatusCode
	}
	return m.StatusSnake
}

// reason returns a sanitized single-line summary of the page extraction error.
func (m metadata) reason() string {
	return mcp.BodyHead(m.Error.String())
}

// hits extracts search results from v1 data arrays or v2 web/results arrays.
func hits(answer json.RawMessage) []web.Hit {
	var top struct {
		Data    json.RawMessage `json:"data"`
		Web     json.RawMessage `json:"web"`
		Results json.RawMessage `json:"results"`
	}
	if !object(answer, &top) {
		return nil
	}
	if list(top.Data) {
		return rows(top.Data)
	}
	candidates := []json.RawMessage{top.Web, top.Results}
	var data struct {
		Web     json.RawMessage `json:"web"`
		Results json.RawMessage `json:"results"`
	}
	if object(top.Data, &data) {
		candidates = append([]json.RawMessage{data.Web, data.Results}, candidates...)
	}
	for _, candidate := range candidates {
		if found := rows(candidate); len(found) > 0 {
			return found
		}
	}
	return nil
}

// rows decodes hit objects from a JSON array, skipping non-object entries.
func rows(raw json.RawMessage) []web.Hit {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var found []web.Hit
	for _, entry := range entries {
		var row struct {
			URL         scalar `json:"url"`
			Title       scalar `json:"title"`
			Description scalar `json:"description"`
			Position    any    `json:"position"`
		}
		if object(entry, &row) {
			found = append(found, web.Hit{Title: string(row.Title), URL: string(row.URL), Description: string(row.Description), Position: position(row.Position)})
		}
	}
	return found
}

// position converts a JSON rank value into an integer, returning 0 if absent.
func position(value any) int {
	switch v := value.(type) {
	case float64:
		if math.Abs(v) < math.MaxInt64 {
			return int(v)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}

// object reports whether raw is a JSON object and unmarshals it into v.
func object(raw json.RawMessage, v any) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, v) == nil
}

func list(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '['
}

// scalar unmarshals JSON strings, numbers, and booleans as strings, ignoring other types.
type scalar string

func (s *scalar) UnmarshalJSON(data []byte) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch v := value.(type) {
	case string:
		*s = scalar(v)
	case float64, bool:
		*s = scalar(bytes.TrimSpace(data))
	default:
		*s = ""
	}
	return nil
}
