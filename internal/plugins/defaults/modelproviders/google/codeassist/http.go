package codeassist

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum response body size read from Google APIs.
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

// send executes an HTTP request using environment proxy settings and reads the full response.
// Plain requests use HTTP/1.1 without ALPN and send only explicit headers; non-plain requests default Accept to application/json.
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
		return nil, fmt.Errorf("response from %s exceeded %s limit", request.URL.Host, strs.Size(float64(maxReply)))
	}
	return &credentials.Reply{Status: response.StatusCode, Header: response.Header, Body: data}, nil
}
