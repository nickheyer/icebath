package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// callWait bounds one connector HTTP call.
const callWait = 15 * time.Second

// DialURL normalizes a configured connector URL to the ws(s)://.../relay address the link dials: http and https become ws and wss,
// and the path ends in /relay, since the connector refuses an upgrade anywhere else.
func DialURL(address string) string {
	address = strings.TrimSpace(address)
	switch {
	case strings.HasPrefix(address, "https://"):
		address = "wss://" + strings.TrimPrefix(address, "https://")
	case strings.HasPrefix(address, "http://"):
		address = "ws://" + strings.TrimPrefix(address, "http://")
	}
	address = strings.TrimRight(address, "/")
	if !strings.HasSuffix(address, "/relay") {
		address += "/relay"
	}
	return address
}

// BaseURL maps a connector URL to the http(s):// base its HTTP routes live under.
func BaseURL(address string) string {
	address = strings.TrimRight(DialURL(address), "/")
	switch {
	case strings.HasPrefix(address, "wss://"):
		address = "https://" + strings.TrimPrefix(address, "wss://")
	case strings.HasPrefix(address, "ws://"):
		address = "http://" + strings.TrimPrefix(address, "ws://")
	}
	return strings.TrimSuffix(address, "/relay")
}

// Connector is the HTTP side of a relay connector: the base its routes live under and the proxy and CA environment requests use.
type Connector struct {
	Base string
	Env  httpx.Env
}

// NewConnector returns the HTTP side of the connector at address.
func NewConnector(address string, env httpx.Env) Connector {
	return Connector{Base: BaseURL(address), Env: env}
}

// answerLimit bounds how much of a connector answer is read.
const answerLimit = 1 << 20

// post sends body as JSON to path with a bearer token, decodes a 2xx answer into out and returns its status. A non-2xx answer
// returns *HTTPError with token scrubbed from anything it quotes.
func (c Connector) post(ctx context.Context, path, token string, body, out any) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	return c.do(request, token, out)
}

// get fetches path with a bearer token and decodes a 2xx answer into out.
func (c Connector) get(ctx context.Context, path, token string, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return err
	}
	_, err = c.do(request, token, out)
	return err
}

// do runs request, decodes a 2xx JSON answer into out (when out is not nil) and returns the answer's status.
func (c Connector) do(request *http.Request, token string, out any) (int, error) {
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	response, err := httpx.Client(c.Env, callWait).Do(request)
	if err != nil {
		return 0, fmt.Errorf("could not reach the connector: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return response.StatusCode, answered(response, token)
	}
	if out == nil {
		return response.StatusCode, nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, answerLimit))
	if err != nil {
		return response.StatusCode, fmt.Errorf("could not read the connector's answer: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return response.StatusCode, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return response.StatusCode, errors.New("the connector answered with something other than the expected JSON")
	}
	return response.StatusCode, nil
}
