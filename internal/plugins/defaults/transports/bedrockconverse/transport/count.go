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

// Fields of a Converse request the CountTokens operation reads
var countFields = []string{"messages", "system", "toolConfig", "additionalModelRequestFields"}

// Longest a count is waited for
const countTimeout = 20 * time.Second

// The tokens of a request as Bedrock counts them, with its CountTokens operation of the model the request is served by: the messages,
// system prompt and tools the Converse request would send. A model Bedrock counts none for answers ErrNoCount
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	p, err := c.prepare(ctx, request, nil)
	if err != nil {
		return 0, err
	}
	converse := map[string]any{}
	for _, field := range countFields {
		if value, ok := p.body[field]; ok {
			converse[field] = value
		}
	}
	counting := *p
	counting.body = map[string]any{"input": map[string]any{"converse": converse}}
	counting.model = cmp.Or(p.foundation, p.model)
	bounded, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	call, _, err := c.request(bounded, &counting, "count-tokens")
	if err != nil {
		return 0, err
	}
	response, err := c.r.pool.Client(p.settings, countTimeout, true).Do(call)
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
	case response.StatusCode == http.StatusBadRequest:
		// Bedrock refuses with a validation error a model it counts no tokens for
		return 0, provider.ErrNoCount
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return 0, refusal(p, response, data)
	}
	var answer struct {
		InputTokens *int `json:"inputTokens"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || answer.InputTokens == nil {
		return 0, errors.New("Bedrock's count of the request did not say a number of tokens.")
	}
	return *answer.InputTokens, nil
}
