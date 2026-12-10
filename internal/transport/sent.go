package transport

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// What a client of the host puts on the context of each request it streams, on which Send records every attempt of the request as it
// finally goes out, after each registrant standing on the wire and each middleware changed it
type attempts struct {
	// Client the attempts go out through, whose route each attempt is recorded with
	client  provider.Client
	request *provider.Request
	mu      sync.Mutex
	// The attempt that went out last, nil before one did
	last *provider.Sent
}

type recordingKey struct{}

// record keeps the attempt the call and its body make as it goes out: its route and API, its address with any credential in it masked, its
// headers but the credentials, its body as JSON with the encoding undone, when it went, what it asks of the provider's prompt cache and
// reasoning, what each registrant standing on the wire did to it, and the data use limits of its content. It tells the request's Sending.
// Nil records nothing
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

// sent returns the attempt that went out last, nil when none did
func (r *attempts) sent() *provider.Sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// Client that records each attempt of a request its wire sends through Send, tells the request's Sending of each as it goes out, and sets
// the response to the attempt it answers. A wire that sends nothing through Send, such as a program run on this computer, leaves the
// response's Sent nil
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

// A count goes out through no attempt of the request, so nothing is recorded for it
func (r *recorded) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, r.client, request)
}

// An estimate sends nothing, so nothing is recorded for it
func (r *recorded) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, r.client, request)
}

// An estimate of replayed reasoning sends nothing, so nothing is recorded for it
func (r *recorded) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, r.client, request)
}
