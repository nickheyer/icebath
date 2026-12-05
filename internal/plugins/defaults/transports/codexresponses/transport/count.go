package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Fields of a Responses request the input_tokens endpoint reads. The others shape a reply or how it is kept, which a count makes none of
var countFields = []string{"model", "input", "instructions", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "text", "truncation",
	"conversation", "previous_response_id"}

// Longest a count is waited for
const countTimeout = 20 * time.Second

// The tokens of a request as OpenAI counts them: the body the request would be sent with, at the responses/input_tokens endpoint of
// OpenAI's own API. ChatGPT's Codex backend and the other endpoints that speak the Responses API count none this way
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	if provider.BaseHost(c.route.BaseURL) != "api.openai.com" {
		return 0, provider.ErrNoCount
	}
	p, err := c.prepare(ctx, request, nil)
	if err != nil {
		return 0, err
	}
	body := map[string]any{}
	for _, field := range countFields {
		if value, ok := p.body[field]; ok {
			body[field] = value
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	address, err := transport.Endpoint(c.route.BaseURL, "/responses/input_tokens")
	if err != nil {
		return 0, err
	}
	bounded, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	call, err := http.NewRequestWithContext(bounded, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	call.Header = p.header.Clone()
	if c.route.Sign != nil {
		if err := c.route.Sign(call, payload); err != nil {
			return 0, fmt.Errorf("The request to %s could not be signed: %w", c.route.Provider, err)
		}
	}
	response, err := c.r.pool.Client(p.settings, countTimeout, false).Do(call)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, err
	}
	switch {
	case response.StatusCode == http.StatusNotFound:
		return 0, provider.ErrNoCount
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return 0, p.refused.HTTP(response.StatusCode, data, response.Header)
	}
	var answer struct {
		InputTokens *int `json:"input_tokens"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || answer.InputTokens == nil {
		return 0, errors.New("OpenAI's count of the request did not say a number of tokens.")
	}
	return *answer.InputTokens, nil
}
