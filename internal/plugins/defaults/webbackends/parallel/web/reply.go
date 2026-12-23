package web

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// hit represents a single Parallel search result.
type hit struct {
	URL      required  `json:"url"`
	Title    web.Text  `json:"title"`
	Excerpts web.Texts `json:"excerpts"`
}

func (h hit) at(position int) web.Hit {
	return web.Hit{URL: h.URL.String(), Title: h.Title.String(), Description: strings.Join(h.Excerpts, " "), Position: position}
}

// document represents an extracted page from Parallel.
type document struct {
	URL         required        `json:"url"`
	Title       web.Text        `json:"title"`
	FullContent json.RawMessage `json:"full_content"`
	Content     json.RawMessage `json:"content"`
	Excerpts    web.Texts       `json:"excerpts"`
}

// page builds a web.Page from the first non-empty content source, falling back to paragraph-joined excerpts.
func (d document) page(contents ...json.RawMessage) *web.Page {
	text := strings.Join(d.Excerpts, "\n\n")
	for _, raw := range contents {
		var value web.Text
		if web.Holds(raw) && json.Unmarshal(raw, &value) == nil {
			text = value.String()
			break
		}
	}
	return web.Document(d.URL.String(), d.Title.String(), text)
}

// refusal represents a per-URL extraction error returned by Parallel.
type refusal struct {
	URL       required `json:"url"`
	Status    any      `json:"http_status_code"`
	ErrorType required `json:"error_type"`
	Content   web.Text `json:"content"`
}

// page converts a refusal into a web.Page, sanitizing error text when no valid origin HTTP status is present.
func (r refusal) page() *web.Page {
	if web.OriginError(r.Status, "") != "" {
		return web.Refused(r.URL.String(), r.Status, r.ErrorType.String(), r.Content.String())
	}
	return web.Refused(r.URL.String(), r.Status, mcp.BodyHead(r.ErrorType.String()), mcp.BodyHead(r.Content.String()))
}

// required tracks whether a required JSON field was present during unmarshaling.
type required struct {
	web.Text
	set bool
}

func (r *required) UnmarshalJSON(data []byte) error {
	r.set = true
	return r.Text.UnmarshalJSON(data)
}

// missing returns an error for a missing required field in a reply struct.
func missing(name, field string) error {
	return fmt.Errorf("missing %s field in %s response", field, name)
}

// model validates that data is a JSON object and unmarshals it into v.
func model(data []byte, field string, v any) error {
	if got := web.Kind(data); got != web.KindMapping {
		return fmt.Errorf("expected a mapping with %s, got %s", field, got)
	}
	return json.Unmarshal(data, v)
}

// items validates and splits a JSON array into raw elements, returning nil for null or empty values.
func items(data []byte) ([]json.RawMessage, error) {
	if !web.Holds(data) {
		return nil, nil
	}
	if got := web.Kind(data); got != web.KindList {
		return nil, fmt.Errorf("expected a list, got %s", got)
	}
	var out []json.RawMessage
	return out, json.Unmarshal(data, &out)
}
