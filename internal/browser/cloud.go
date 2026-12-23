package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Reply contains an HTTP status code and response body from a cloud provider API.
type Reply struct {
	Status int
	Body   []byte
}

// OK reports whether the HTTP status code indicates success (< 400).
func (r *Reply) OK() bool { return r.Status < 400 }

// Call sends an HTTP request with optional JSON body using the environment's proxy and CA configuration.
func Call(ctx context.Context, env httpx.Env, method, url string, headers map[string]string, body any, timeout time.Duration) (*Reply, error) {
	var payload io.Reader = http.NoBody
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpx.Client(env, timeout).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return &Reply{Status: resp.StatusCode, Body: data}, nil
}

// SessionName generates a unique cloud session label for logs.
func SessionName(task string) string {
	return "icebath_" + task + "_" + strs.Random(4)
}

// Released reports whether an HTTP status code indicates a closed session.
func Released(status int) bool { return status == 200 || status == 201 || status == 204 }

// Release closes a cloud browser session and logs the outcome.
func Release(ctx context.Context, env httpx.Env, title, method, url, shown, id string, headers map[string]string, body any) bool {
	reply, err := Call(ctx, env, method, url, headers, body, 10*time.Second)
	if err != nil {
		log.Error().Msgf("Error closing %s session %s: %s", title, id, httpx.Said(err, url, shown))
		return false
	}
	if Released(reply.Status) {
		log.Debug().Msgf("Successfully closed %s session %s", title, id)
		return true
	}
	text := []rune(string(reply.Body))
	if len(text) > 200 {
		text = text[:200]
	}
	log.Warn().Msgf("Failed to close %s session %s: HTTP %d, %s", title, id, reply.Status, string(text))
	return false
}
