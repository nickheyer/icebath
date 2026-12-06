package codeassist

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes of an answer of Google's read
const maxReply = 1 << 20

// RequestHeaders resolves headers when a request is sent, so a provider can refresh its client identity.
type RequestHeaders func(context.Context, httpx.Env) map[string]string

func requestHeaders(ctx context.Context, env httpx.Env, dynamic RequestHeaders, fixed map[string]string) map[string]string {
	header := map[string]string{}
	if dynamic != nil {
		for name, value := range dynamic(ctx, env) {
			header[http.CanonicalHeaderKey(name)] = value
		}
	}
	for name, value := range fixed {
		header[http.CanonicalHeaderKey(name)] = value
	}
	return header
}

// send makes one call of Google's through the proxy of the environment and reads its answer whole. A plain call goes as its program's own
// client sends it, over HTTP/1.1 alone with no ALPN and with the headers given alone; any other asks for JSON as icebath's sign-ins do
func send(ctx context.Context, env httpx.Env, plain bool, timeout time.Duration, method, address string, body []byte, header map[string]string) (
	*credentials.Reply, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return nil, err
	}
	for name, value := range header {
		request.Header.Set(name, value)
	}
	client := credentials.Client(env, timeout)
	if plain {
		client = httpx.PlainClient(env, timeout)
	} else if request.Header.Get("Accept") == "" {
		request.Header.Set("Accept", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxReply+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReply {
		return nil, fmt.Errorf("The answer from %s was larger than %s, so it was not read.", request.URL.Host, strs.Size(float64(maxReply)))
	}
	return &credentials.Reply{Status: response.StatusCode, Header: response.Header, Body: data}, nil
}
