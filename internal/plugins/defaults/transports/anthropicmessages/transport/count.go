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

// countFields lists the Messages request fields that the count_tokens endpoint reads. The other fields shape a reply, and a count does not
// produce a reply.
var countFields = []string{"model", "messages", "system", "tools", "tool_choice", "thinking", "mcp_servers"}

// countTimeout limits how long icebath waits for a count
const countTimeout = 20 * time.Second

// Count returns the input token count that Anthropic reports for the request body at the count_tokens endpoint, where the kind says its
// Messages API counts. It returns provider.ErrNoCount for every other endpoint that speaks the API, Bedrock and Vertex among them, and
// when the endpoint answers 404.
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

// counted returns the fields of a prepared request body that the count_tokens endpoint reads, so a count sends the tools, the tool choice
// and the messages exactly as the request does: a none choice with its tools, or no tools and the tool history as text
func counted(body map[string]any) map[string]any {
	out := map[string]any{}
	for _, field := range countFields {
		if value, ok := body[field]; ok {
			out[field] = value
		}
	}
	return out
}
