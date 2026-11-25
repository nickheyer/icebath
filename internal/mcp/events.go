package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

// Methods of the events extension: the event types a server tells of, and a subscription to one delivered to an address
const (
	MethodEventsList        = "events/list"
	MethodEventsSubscribe   = "events/subscribe"
	MethodEventsUnsubscribe = "events/unsubscribe"
)

// One page of the event types a server tells of, each as the server describes it
type EventsPage struct {
	Events     []json.RawMessage `json:"events"`
	NextCursor string            `json:"nextCursor,omitempty"`
}

// One page of the event types the server tells of, from the cursor given, the first page for none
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

// Sends a request of the events extension, events/subscribe or events/unsubscribe, and answers its result as an object, numbers kept as
// the server wrote them; an *RPCError when the server refused it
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
		return nil, fmt.Errorf("The MCP server answered %s with something that is no object: %s", method, string(raw))
	}
	return out, nil
}
