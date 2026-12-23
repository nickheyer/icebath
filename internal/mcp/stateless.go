package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// ErrUnrecognized indicates a stateless response contained no valid JSON-RPC response.
var ErrUnrecognized = errors.New("server returned an unrecognized MCP response")

// RequestError wraps a network or transport failure from a stateless call.
type RequestError struct{ Err error }

// Error formats the redacted underlying error so redirect target URLs are safely masked.
func (e *RequestError) Error() string { return "request failed: " + Redact(e.Err.Error()) }

func (e *RequestError) Unwrap() error { return e.Err }

// CallStateless invokes one tool on a sessionless HTTP endpoint via POST and parses a JSON or SSE response.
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

// statelessAnswer extracts the first JSON-RPC response from a JSON or SSE body.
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
	// Retain an empty result in case a later event has content.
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
			// Ignore non-tool-result objects without content.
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
