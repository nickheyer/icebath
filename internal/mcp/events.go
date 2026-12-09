package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

// Methods in the events extension: events/list lists the event types a server offers, and events/subscribe and events/unsubscribe start
// and stop deliveries to an address for one event type
const (
	MethodEventsList        = "events/list"
	MethodEventsSubscribe   = "events/subscribe"
	MethodEventsUnsubscribe = "events/unsubscribe"
)

// EventsPage is one page in the list of event types a server offers, with every event type in the JSON that the server sent
type EventsPage struct {
	Events     []json.RawMessage `json:"events"`
	NextCursor string            `json:"nextCursor,omitempty"`
}

// ListEvents returns one page in the list of event types the server offers, starting at the cursor, or the first page when the cursor is
// empty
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

// EventCall sends events/subscribe or events/unsubscribe and returns the result as an object, with every number in the exact digits that
// the server wrote. A refusal from the server returns an *RPCError. A result that is not an object returns an error that shows an excerpt
// from the result, because the result has no size bound and carries server text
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
		return nil, fmt.Errorf("The MCP server answered %s with %s, which is not an object.", method, excerpt(string(raw)))
	}
	return out, nil
}
