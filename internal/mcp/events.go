package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

// Events extension JSON-RPC methods.
const (
	MethodEventsList        = "events/list"
	MethodEventsSubscribe   = "events/subscribe"
	MethodEventsUnsubscribe = "events/unsubscribe"
)

// EventsPage is one page of event types offered by a server.
type EventsPage struct {
	Events     []json.RawMessage `json:"events"`
	NextCursor string            `json:"nextCursor,omitempty"`
}

// ListEvents returns one page of event types starting at cursor, or the first page if cursor is empty.
func (s *Session) ListEvents(ctx context.Context, cursor string) (*EventsPage, error) {
	var params any
	if cursor != "" {
		params = map[string]any{"cursor": cursor}
	}
	var page EventsPage
	if err := s.call(ctx, MethodEventsList, params, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// EventCall sends events/subscribe or events/unsubscribe and decodes the result object while preserving exact JSON numbers.
func (s *Session) EventCall(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	var raw json.RawMessage
	if err := s.call(ctx, method, params, &raw); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var out map[string]any
	if err := decoder.Decode(&out); err != nil || out == nil {
		return nil, fmt.Errorf("MCP server returned a non-object response for %s: %s.", method, excerpt(string(raw)))
	}
	return out, nil
}
