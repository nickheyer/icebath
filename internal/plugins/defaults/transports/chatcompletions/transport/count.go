package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/transport/chat"
)

const countTimeout = 20 * time.Second

// Count queries a local inference server (/apply-template and /tokenize) for the exact request token count.
// Remote routes return provider.ErrNoCount because hosted APIs do not expose tokenization endpoints.
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	if !c.route.Local && !loopback(c.route.BaseURL) {
		return 0, provider.ErrNoCount
	}
	p, err := c.r.builder.Build(ctx, c.route, request, nil)
	if err != nil {
		return 0, err
	}
	root := strings.TrimSuffix(c.base(), "/v1")
	bounded, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	if p.Templated() {
		return c.renderedCount(bounded, p, root)
	}
	src := p.Body()
	body := map[string]any{"model": src["model"], "messages": src["messages"], "add_generation_prompt": true}
	for _, field := range []string{"tools", "chat_template_kwargs"} {
		if value, ok := src[field]; ok {
			body[field] = value
		}
	}
	var answer struct {
		Count *int `json:"count"`
	}
	if err := c.post(bounded, p, root+"/tokenize", body, &answer); err != nil {
		return 0, err
	}
	if answer.Count == nil {
		return 0, provider.ErrNoCount
	}
	return *answer.Count, nil
}

// renderedCount applies the model chat template via /apply-template and tokenizes the rendered prompt via /tokenize.
func (c *client) renderedCount(ctx context.Context, p *chat.Built, root string) (int, error) {
	body := map[string]any{}
	for key, value := range p.Body() {
		switch key {
		case "stream", "stream_options":
		default:
			body[key] = value
		}
	}
	var rendered struct {
		Prompt *string `json:"prompt"`
	}
	if err := c.post(ctx, p, root+"/apply-template", body, &rendered); err != nil {
		return 0, err
	}
	if rendered.Prompt == nil {
		return 0, provider.ErrNoCount
	}
	var tokenized struct {
		Tokens []json.RawMessage `json:"tokens"`
	}
	if err := c.post(ctx, p, root+"/tokenize", map[string]any{"content": *rendered.Prompt, "add_special": true, "parse_special": true},
		&tokenized); err != nil {
		return 0, err
	}
	return len(tokenized.Tokens), nil
}

// post sends a JSON request to the server and decodes the response, returning provider.ErrNoCount when the endpoint is unavailable.
func (c *client) post(ctx context.Context, p *chat.Built, address string, body map[string]any, answer any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	call.Header = p.Header().Clone()
	response, err := c.r.pool.Client(p.Settings(), countTimeout, true).Do(call)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := transport.ReadReply(response.Body, response.Header)
	if err != nil {
		return err
	}
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return provider.ErrNoCount
	default:
		return p.Refused().HTTP(response.StatusCode, data, response.Header)
	}
	if err := json.Unmarshal(data, answer); err != nil {
		return errors.New("server token count response was not valid JSON")
	}
	return nil
}

// loopback reports whether base points to localhost or a loopback IP address.
func loopback(base string) bool {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
