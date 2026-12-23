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

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// countFields lists the Responses request fields accepted by the input_tokens endpoint.
var countFields = []string{"model", "input", "instructions", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "text", "truncation",
	"conversation", "previous_response_id"}

// countTimeout limits how long icebath waits for a token count response.
const countTimeout = 20 * time.Second

// Count returns the request token count from OpenAI's /responses/input_tokens endpoint, or provider.ErrNoCount if unsupported.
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
			return 0, fmt.Errorf("failed to sign request to %s: %w", c.route.Provider, err)
		}
	}
	response, err := c.r.pool.Client(p.settings, countTimeout, false).Do(call)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusNotFound:
		return 0, provider.ErrNoCount
	case response.StatusCode < 200 || response.StatusCode >= 300:
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return 0, p.refused.HTTP(response.StatusCode, data, response.Header)
	}
	data, err := transport.ReadReply(response.Body, response.Header)
	if err != nil {
		return 0, err
	}
	var answer struct {
		InputTokens *int `json:"input_tokens"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || answer.InputTokens == nil {
		return 0, errors.New("OpenAI token count response did not include input_tokens.")
	}
	return *answer.InputTokens, nil
}

// Wired returns the estimated token count of the prepared request body when native compaction is active and a checkpoint is present.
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
