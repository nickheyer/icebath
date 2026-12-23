package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// countFields lists the Messages request fields accepted by /v1/messages/count_tokens.
var countFields = []string{"model", "messages", "system", "tools", "tool_choice", "thinking", "mcp_servers"}

// countTimeout bounds token counting requests.
const countTimeout = 20 * time.Second

// Count queries Anthropic's count_tokens endpoint for input token counts, returning provider.ErrNoCount when unsupported or 404.
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	spec, hosted := c.kinds(cmp.Or(request.Config, c.r.config))
	if platform(c.route, spec, hosted) != direct || !spec.MessagesCounts && !hosted.MessagesCounts {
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
	payload, err := json.Marshal(counted(p.body))
	if err != nil {
		return 0, err
	}
	bounded, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	countURL, err := countEndpoint(address)
	if err != nil {
		return 0, err
	}
	call, err := c.request(bounded, p, countURL, payload, false)
	if err != nil {
		return 0, err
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
		return 0, c.refusal(p, response, data)
	}
	data, err := transport.ReadReply(response.Body, response.Header)
	if err != nil {
		return 0, err
	}
	var answer struct {
		InputTokens *int `json:"input_tokens"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || answer.InputTokens == nil {
		return 0, errors.New("Anthropic count_tokens response is missing input_tokens.")
	}
	return *answer.InputTokens, nil
}

// countEndpoint appends /count_tokens to address's URL path while preserving any query string.
func countEndpoint(address string) (string, error) {
	parsed, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/count_tokens"
	if parsed.RawPath != "" {
		parsed.RawPath = strings.TrimRight(parsed.RawPath, "/") + "/count_tokens"
	}
	return parsed.String(), nil
}

// counted extracts the subset of prepared request fields accepted by count_tokens.
func counted(body map[string]any) map[string]any {
	out := map[string]any{}
	for _, field := range countFields {
		if value, ok := body[field]; ok {
			out[field] = value
		}
	}
	return out
}
