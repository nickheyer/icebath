package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// countFields lists the Converse fields accepted by CountTokens.
var countFields = []string{"messages", "system", "toolConfig", "additionalModelRequestFields"}

// countTimeout bounds token counting requests.
const countTimeout = 20 * time.Second

// Count queries Bedrock's CountTokens endpoint for input token counts, returning provider.ErrNoCount when unsupported.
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
	switch {
	case response.StatusCode == http.StatusNotFound:
		return 0, provider.ErrNoCount
	case response.StatusCode == http.StatusBadRequest:
		// Bedrock returns ValidationException (400) for models without CountTokens support.
		return 0, provider.ErrNoCount
	case response.StatusCode < 200 || response.StatusCode >= 300:
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return 0, refusal(p, response, data)
	}
	data, err := transport.ReadReply(response.Body, response.Header)
	if err != nil {
		return 0, err
	}
	var answer struct {
		InputTokens *int `json:"inputTokens"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || answer.InputTokens == nil {
		return 0, errors.New("Bedrock count-tokens response is missing inputTokens.")
	}
	return *answer.InputTokens, nil
}
