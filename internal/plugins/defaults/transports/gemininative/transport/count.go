package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Fields of a generateContent request Vertex's countTokens reads beside the model
var vertexCountFields = []string{"contents", "systemInstruction", "tools", "generationConfig"}

// Fields of a generateContent request Code Assist's countTokens reads beside the model
var assistCountFields = []string{"contents", "systemInstruction", "tools"}

// Longest a count is waited for
const countTimeout = 20 * time.Second

// The tokens of a request as Google counts them, at the model's countTokens method: the Gemini API's is sent the whole generateContent
// request the turn would send, Vertex's its contents, system instruction, tools and generation settings
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	p, err := c.prepare(ctx, request, nil)
	if err != nil {
		return 0, err
	}
	var body map[string]any
	address := c.base + "/models/" + p.model + ":countTokens"
	if c.assist != nil {
		// Code Assist counts the parts of the request the count reads, under the model the kind sends, at its own method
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
	} else if strings.Contains(strings.ToLower(c.base), "aiplatform.googleapis.com") {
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
		return 0, errors.New("Google's count of the request did not say a number of tokens.")
	}
	return *counted.TotalTokens, nil
}
