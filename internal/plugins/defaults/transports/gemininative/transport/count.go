package transport

import (
	"bytes"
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

// vertexCountFields lists generateContent fields accepted by Vertex countTokens.
var vertexCountFields = []string{"contents", "systemInstruction", "tools", "generationConfig"}

// assistCountFields lists generateContent fields accepted by Code Assist countTokens.
var assistCountFields = []string{"contents", "systemInstruction", "tools"}

// countTimeout limits how long icebath waits for a token count response.
const countTimeout = 20 * time.Second

// Count returns the request token count from the provider's countTokens endpoint.
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	p, err := c.prepare(ctx, request, nil)
	if err != nil {
		return 0, err
	}
	var body map[string]any
	address := c.base + "/models/" + p.model + ":countTokens"
	if c.assist != nil {
		// Code Assist counts only supported fields under the wrapped model name.
		model := cmp.Or(transport.Text(p.envelope["model"]), p.model)
		counted := map[string]any{"model": "models/" + model}
		for _, field := range assistCountFields {
			if value, ok := p.request[field]; ok {
				counted[field] = value
			}
		}
		if c.assist.Count != nil {
			c.assist.Count(p.built.Call(), counted)
		}
		body, address = map[string]any{"request": counted}, c.base+":countTokens"
	} else if p.service() == provider.GeminiVertex {
		body = map[string]any{}
		for _, field := range vertexCountFields {
			if value, ok := p.request[field]; ok {
				body[field] = value
			}
		}
	} else {
		generate := map[string]any{"model": "models/" + p.model}
		for key, value := range p.request {
			generate[key] = value
		}
		body = map[string]any{"generateContentRequest": generate}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	bounded, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	call, err := http.NewRequestWithContext(bounded, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	call.Header = p.header.Clone()
	response, err := c.sender(p.built.Settings(), countTimeout).Do(call)
	if err != nil {
		return 0, transport.Timed(err, transport.PhaseConnect)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
	if err != nil {
		return 0, err
	}
	switch {
	case response.StatusCode == http.StatusNotFound:
		return 0, provider.ErrNoCount
	case response.StatusCode != http.StatusOK:
		return 0, c.refusal(p, response.StatusCode, response.Header, answer)
	}
	var counted struct {
		TotalTokens *int `json:"totalTokens"`
	}
	if err := json.Unmarshal(answer, &counted); err != nil || counted.TotalTokens == nil {
		return 0, errors.New("Google token count response did not include totalTokens.")
	}
	return *counted.TotalTokens, nil
}
