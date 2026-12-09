package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// The answer of a stateless call holds no JSON-RPC response this client recognizes
var ErrUnrecognized = errors.New("The server answered in a form of MCP that icebath does not know.")

// Network failure of a stateless call, before any answer came
type RequestError struct{ Err error }

// Error shows the failure through Redact: a *url.Error quotes the address of the last request, which a redirect from the server chose
func (e *RequestError) Error() string { return "The request failed: " + Redact(e.Err.Error()) }

func (e *RequestError) Unwrap() error { return e.Err }

// CallStateless calls one tool on a sessionless public endpoint, in one POST through the profile's proxy and certificate authorities, and
// reads the answer as JSON or as events. A failure is a RequestError, an HTTPStatusError with the full body, an RPCError or
// ErrUnrecognized.
func CallStateless(ctx context.Context, env httpx.Env, endpoint, tool string, arguments map[string]any) (*CallToolResult, error) {
	client, err := NewClient(HTTPOptions{URL: endpoint, Env: env})
	if err != nil {
		return nil, &RequestError{Err: err}
	}
	msg, err := NewRequest(MethodToolsCall, map[string]any{"name": tool, "arguments": arguments})
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, &RequestError{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", ClientName)
	resp, err := client.Do(req)
	if err != nil {
		return nil, &RequestError{Err: err}
	}
	defer resp.Body.Close()
	raw, err := readCapped(resp.Body, MaxBodyBytes, endpoint)
	if err != nil {
		return nil, &RequestError{Err: err}
	}
	text := strings.ToValidUTF8(string(raw), "�")
	if resp.StatusCode >= 400 {
		return nil, &HTTPStatusError{Status: resp.StatusCode, Method: http.MethodPost, URL: endpoint, Body: text}
	}
	return statelessAnswer(text)
}

// First JSON-RPC response of a body that is JSON or a stream of events
func statelessAnswer(body string) (*CallToolResult, error) {
	var candidates []string
	if trimmed := strings.TrimSpace(body); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		candidates = append(candidates, trimmed)
	}
	reader := NewSSEReader(strings.NewReader(body), MaxBodyBytes, "stateless call")
	for {
		event, err := reader.Next()
		if err != nil {
			if err != io.EOF {
				return nil, err
			}
			break
		}
		if event.Event == "" || event.Event == "message" {
			candidates = append(candidates, event.Data)
		}
	}
	// A result without text is kept while a later one may have some
	var found *CallToolResult
	for _, candidate := range candidates {
		msgs, err := DecodeMessages([]byte(candidate))
		if err != nil {
			continue
		}
		for _, msg := range msgs {
			if msg.Error != nil {
				return nil, msg.Error
			}
			if msg.Result == nil {
				continue
			}
			// A result of another shape holds no content
			var result CallToolResult
			json.Unmarshal(msg.Result, &result)
			if result.IsError || result.Text() != "" {
				return &result, nil
			}
			found = &result
		}
	}
	if found != nil {
		return found, nil
	}
	return nil, ErrUnrecognized
}
