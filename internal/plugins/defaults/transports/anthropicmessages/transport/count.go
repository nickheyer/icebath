package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Fields of a Messages request the count_tokens endpoint reads. The others shape a reply, which a count makes none of
var countFields = []string{"model", "messages", "system", "tools", "tool_choice", "thinking", "mcp_servers"}

// Longest a count is waited for
const countTimeout = 20 * time.Second

// The tokens of a request as Anthropic counts them: the body the request would be sent with, at the count_tokens endpoint of
// Anthropic's own API. Endpoints that speak the API elsewhere, Bedrock's and Vertex's among them, count none this way
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	if platform(c.route) != direct || cmp.Or(provider.BaseHost(normalized(c.route.BaseURL)), "api.anthropic.com") != "api.anthropic.com" {
		return 0, provider.ErrNoCount
	}
	p, err := c.prepare(ctx, request, nil)
	if err != nil {
		return 0, err
	}
	address, _, err := p.target(false)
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
	bounded, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	call, err := c.request(bounded, p, address+"/count_tokens", payload, false)
	if err != nil {
		return 0, err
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
		return 0, c.refusal(p, response, data)
	}
	var answer struct {
		InputTokens *int `json:"input_tokens"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || answer.InputTokens == nil {
		return 0, errors.New("Anthropic's count of the request did not say a number of tokens.")
	}
	return *answer.InputTokens, nil
}
