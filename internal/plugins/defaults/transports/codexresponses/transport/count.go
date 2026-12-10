package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// countFields lists the Responses request fields that the input_tokens endpoint reads. The other fields shape the reply or how the reply
// is stored, and a count request has no reply to shape or store
var countFields = []string{"model", "input", "instructions", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "text", "truncation",
	"conversation", "previous_response_id"}

// countTimeout limits how long icebath waits for a count
const countTimeout = 20 * time.Second

// Count returns the request token count from the responses/input_tokens endpoint on OpenAI's own API, for the body that icebath would send
// for the request. ChatGPT's Codex backend and the other endpoints that speak the Responses API do not offer this count, so Count returns
// provider.ErrNoCount for them.
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	if spec, hosted := c.kinds(cmp.Or(request.Config, c.r.config)); !spec.ResponsesCounts && !hosted.ResponsesCounts {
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

// Wired returns the rough tokens of the body the request would go out as, when that body asks for the provider's own compaction and
// replays from its checkpoint, so it holds less than the session's messages. False for every other body, which holds them all
func (c *client) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	p, err := c.prepare(ctx, request, nil)
	if err != nil {
		return 0, false
	}
	items, _ := p.body["input"].([]any)
	if _, ok := p.body["context_management"]; !ok || !slices.ContainsFunc(items, checkpoint) {
		return 0, false
	}
	return p.tokens, true
}
