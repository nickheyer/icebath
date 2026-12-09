package web

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// Result of a search
type hit struct {
	URL      required  `json:"url"`
	Title    web.Text  `json:"title"`
	Excerpts web.Texts `json:"excerpts"`
}

func (h hit) at(position int) web.Hit {
	return web.Hit{URL: h.URL.String(), Title: h.Title.String(), Description: strings.Join(h.Excerpts, " "), Position: position}
}

// Page read
type document struct {
	URL         required        `json:"url"`
	Title       web.Text        `json:"title"`
	FullContent json.RawMessage `json:"full_content"`
	Content     json.RawMessage `json:"content"`
	Excerpts    web.Texts       `json:"excerpts"`
}

// The page with the first of the contents given that holds something, otherwise its excerpts a paragraph each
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

// refusal is a page that Parallel could not read.
type refusal struct {
	URL       required `json:"url"`
	Status    any      `json:"http_status_code"`
	ErrorType required `json:"error_type"`
	Content   web.Text `json:"content"`
}

// page returns the page with the page's own status when Parallel gives one, and the page's body as its content. Without that status, what
// Parallel said is the page's error, on one line, cut to 300 characters and with every credential and hidden character masked
// (mcp.BodyHead), because the model and the user read it
func (r refusal) page() *web.Page {
	if web.OriginError(r.Status, "") != "" {
		return web.Refused(r.URL.String(), r.Status, r.ErrorType.String(), r.Content.String())
	}
	return web.Refused(r.URL.String(), r.Status, mcp.BodyHead(r.ErrorType.String()), mcp.BodyHead(r.Content.String()))
}

// Text of a field the SDK's model requires, set once the reply has it
type required struct {
	web.Text
	set bool
}

func (r *required) UnmarshalJSON(data []byte) error {
	r.set = true
	return r.Text.UnmarshalJSON(data)
}

// missing returns the failure for a reply without a field that its model requires.
func missing(name, field string) error {
	return fmt.Errorf("the %s reply has no %s field", name, field)
}

// model decodes a reply object into v. When the reply is not an object, the failure gives the received value and the first field read.
func model(data []byte, field string, v any) error {
	if got := web.Kind(data); got != web.KindMapping {
		return fmt.Errorf("expected a mapping with %s, got %s", field, got)
	}
	return json.Unmarshal(data, v)
}

// items returns a list's items, or nil when the value is empty.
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
