package transport

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// attempts tracks outgoing HTTP attempts on the request context for Send to populate Sent records.
type attempts struct {
	// Client supplying the route recorded on each outgoing attempt.
	client  provider.Client
	request *provider.Request
	mu      sync.Mutex
	// Most recent outgoing attempt, or nil if none has been sent.
	last *provider.Sent
}

type recordingKey struct{}

// record captures the final outgoing request metadata, scrubbed headers, decoded body,
// attempt features, middleware trace, and data-use limits, and notifies request.Sending.
func (r *attempts) record(call *http.Request, body []byte, trace []map[string]any) {
	if r == nil {
		return
	}
	plain := body
	if decoded, _, ok := Decoded(call, body); ok {
		plain = decoded
	}
	route := r.client.Route()
	address := *call.URL
	address.User = nil
	address.RawQuery = redact.Query(address.RawQuery)
	header := http.Header{}
	for name, values := range call.Header {
		if !Withheld(name) {
			header[name] = slices.Clone(values)
		}
	}
	plain = bytes.Clone(plain)
	sent := provider.Sent{Route: route, Mode: route.Mode, URL: address.String(), Header: header, Body: plain, At: time.Now(),
		Attempt: Attempted(route.Mode, plain), Trace: append([]map[string]any{}, trace...)}
	if r.request != nil {
		sent.DataUse = slices.Clone(r.request.DataUse)
	}
	r.mu.Lock()
	r.last = &sent
	r.mu.Unlock()
	if r.request != nil && r.request.Sending != nil {
		r.request.Sending(sent)
	}
}

// sent returns the most recent recorded attempt, or nil if none was sent.
func (r *attempts) sent() *provider.Sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// recorded wraps a client to attach attempt tracking to the context and set response.Sent on completion.
// Transports that do not go through Send (such as local subprocesses) leave response.Sent nil.
type recorded struct {
	client provider.Client
}

func (r *recorded) Route() provider.Route {
	return r.client.Route()
}

func (r *recorded) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	tried := &attempts{client: r.client, request: request}
	response, err := r.client.Stream(context.WithValue(ctx, recordingKey{}, tried), request, fn)
	if response != nil {
		if sent := tried.sent(); sent != nil {
			response.Sent = sent
		}
	}
	return response, err
}

// Count bypasses attempt recording because no request is sent through Send.
func (r *recorded) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, r.client, request)
}

// Wired bypasses attempt recording because token estimation is local.
func (r *recorded) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, r.client, request)
}

// Replayed bypasses attempt recording because reasoning token estimation is local.
func (r *recorded) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, r.client, request)
}
