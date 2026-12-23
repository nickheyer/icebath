package models

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// requestDeadline caps the total duration of a catalog or probe HTTP request, including body reads.
const requestDeadline = 15 * time.Second

// bodyLimit caps the maximum response body size read.
const bodyLimit = 64 << 20

// Error response body read limits so slow error bodies do not stall requests.
const (
	rejectionLimit = 64 << 10
	rejectionWait  = 500 * time.Millisecond
)

// routing stores per-route headers, query parameters, and TLS trust applied to off-transport requests to the route's origin.
type routing struct {
	origin httpx.Origin
	// twin is the IPv4 loopback origin equivalent when the route uses localhost, or zero otherwise.
	twin    httpx.Origin
	headers map[string]string
	query   url.Values
	trust   httpx.Trust // TLS verification from provider ssl_ca_cert and ssl_verify settings
}

// holds reports whether target matches the route's origin or its IPv4 loopback twin.
func (r routing) holds(target string) bool {
	origin := httpx.BaseOrigin(target)
	return origin == r.origin || r.twin.Host != "" && origin == r.twin
}

type routingKey struct{}

// Routed attaches the route's headers, query parameters, and TLS trust to ctx for requests to the route's origin.
func Routed(ctx context.Context, cfg *config.Config, route provider.Route) context.Context {
	r := routing{origin: httpx.BaseOrigin(route.BaseURL), headers: route.Headers}
	if twin := httpx.BaseOrigin(ipv4(strings.TrimSpace(route.BaseURL))); twin != r.origin {
		r.twin = twin
	}
	if route.Provider != "" {
		view := cfg.View(providerconfig.Key).View(route.Provider)
		r.trust = httpx.Trust{CA: strings.TrimSpace(view.GetString(providerconfig.CACert)),
			Shown:    strings.TrimSpace(view.WrittenString(providerconfig.CACert)),
			Insecure: view.Exists() && !view.GetBool(providerconfig.VerifyTLS)}
		if route.Sign == nil {
			r.query = provider.QueryOf(view)
		}
	}
	if r.origin.Host == "" || len(r.headers) == 0 && len(r.query) == 0 && r.trust == (httpx.Trust{}) && r.twin.Scheme != "https" {
		return ctx
	}
	return context.WithValue(ctx, routingKey{}, r)
}

// carried merges route headers under request headers and appends route query parameters when target matches the route's origin.
func carried(ctx context.Context, target string, headers map[string]string) (string, map[string]string) {
	r, ok := ctx.Value(routingKey{}).(routing)
	if !ok || !r.holds(target) {
		return target, headers
	}
	out := map[string]string{}
	for name, value := range r.headers {
		out[name] = value
	}
	for name, value := range headers {
		for prior := range out {
			if strings.EqualFold(prior, name) {
				delete(out, prior)
			}
		}
		out[name] = value
	}
	return provider.Queried(target, r.query), out
}

// Unlisted records why a provider's model listing was unavailable.
type Unlisted struct {
	URL    string
	Status int
	Err    error
	Shape  bool
	// None is true when no plugin lists models for the route's kind and the route has no base URL.
	None bool
}

// unlistedKey is the context key for recording listing request failures.
type unlistedKey struct{}

// noting attaches an Unlisted pointer to ctx.
func noting(ctx context.Context, unlisted *Unlisted) context.Context {
	return context.WithValue(ctx, unlistedKey{}, unlisted)
}

// noted updates the Unlisted value attached to ctx, if any.
func noted(ctx context.Context, note func(*Unlisted)) {
	if unlisted, ok := ctx.Value(unlistedKey{}).(*Unlisted); ok {
		note(unlisted)
	}
}

// Refused reports whether the listing request was unauthorized, forbidden, or failed to connect.
func (u Unlisted) Refused() bool {
	return u.Err != nil || u.Status == http.StatusUnauthorized || u.Status == http.StatusForbidden
}

// Reason formats a user-facing explanation of why the named provider's model list is unavailable.
func (u Unlisted) Reason(name string) string {
	at := ""
	if u.URL != "" {
		at = " at " + u.URL
	}
	switch {
	case u.None:
		return fmt.Sprintf("icebath cannot read a model list from %s. Enter the model ID manually.", name)
	case u.Err != nil:
		return fmt.Sprintf("icebath could not reach %s%s because %s. Check the address and verify the server is running, then try again.", name, at,
			unreached(u.Err))
	case u.Status == http.StatusUnauthorized || u.Status == http.StatusForbidden:
		return fmt.Sprintf("%s refused to list models%s with HTTP status %d. Check the API key.", name, at, u.Status)
	case u.Status == http.StatusNotFound:
		return fmt.Sprintf("%s has no model list%s, returning HTTP status 404. Check the address.", name, at)
	case u.Status != 0:
		return fmt.Sprintf("%s returned HTTP status %d when listing models%s. Try again later.", name, u.Status, at)
	case u.Shape:
		return fmt.Sprintf("%s returned an unexpected response format instead of a model list%s. Check the address.", name, at)
	}
	return fmt.Sprintf("%s returned an empty model list%s.", name, at)
}

// unreached formats a network error reason as a sentence clause.
func unreached(err error) string {
	var dns *net.DNSError
	var certificate *tls.CertificateVerificationError
	switch {
	case errors.As(err, &dns):
		return "the hostname could not be resolved"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the connection was refused"
	case errors.As(err, &certificate):
		return "the TLS certificate is not trusted"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded):
		return "the request timed out"
	}
	if failure, ok := errors.AsType[net.Error](err); ok && failure.Timeout() {
		return "the request timed out"
	}
	text := err.Error()
	if i := strings.LastIndex(text, ": "); i >= 0 {
		text = text[i+2:]
	}
	return "of an error: " + text
}

// GetJSON sends an HTTP GET request using profile proxy and TLS settings and decodes the JSON response.
func GetJSON(ctx context.Context, cfg *config.Config, target string, timeout time.Duration, headers map[string]string) (any, error) {
	reply, err := send(ctx, cfg.Getenv, http.MethodGet, target, headers, nil, timeout, true)
	if err != nil {
		return nil, err
	}
	if !reply.ok() {
		return nil, &StatusError{Status: reply.status, URL: target, Body: reply.body}
	}
	data, err := reply.json()
	if err != nil {
		noted(ctx, func(u *Unlisted) { u.Shape = true })
	}
	return data, err
}

// StatusError represents a non-2xx HTTP response.
type StatusError struct {
	Status int
	URL    string
	// Body contains the raw response payload.
	Body []byte
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s returned HTTP status %d", e.URL, e.Status)
}

// HTTPStatus returns the HTTP status code.
func (e *StatusError) HTTPStatus() int {
	return e.Status
}

// Status extracts the HTTP status code from err, or returns 0.
func Status(err error) int {
	if status, ok := errors.AsType[*StatusError](err); ok {
		return status.Status
	}
	return 0
}

// answer stores the HTTP status, headers, and body of a completed request.
type answer struct {
	status int
	header http.Header
	body   []byte
}

func (a *answer) ok() bool {
	return a.status >= 200 && a.status < 300
}

// json decodes the response body as JSON.
func (a *answer) json() (any, error) {
	var data any
	if err := json.Unmarshal(bytes.TrimPrefix(a.body, []byte("\xef\xbb\xbf")), &data); err != nil {
		return nil, err
	}
	return data, nil
}

// object decodes the response body as a JSON object, returning an empty map otherwise.
func (a *answer) object() map[string]any {
	data, _ := a.json()
	if object, ok := data.(map[string]any); ok {
		return object
	}
	return map[string]any{}
}

// send executes an HTTP request using profile proxy, TLS, and redirect-sanitization settings.
func send(ctx context.Context, env httpx.Env, method, target string, headers map[string]string, body []byte, timeout time.Duration, follow bool) (*answer,
	error) {
	// Never send network requests or record listing errors in offline mode.
	if IsOffline(ctx) {
		return nil, ErrOffline
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, requestDeadline)
	defer cancel()
	target, headers = carried(ctx, target, headers)
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		request.Header.Set(name, headers[name])
	}
	if body != nil && request.Header.Get("Content-Type") == "" {
		request.Header.Set("Content-Type", "application/json")
	}
	transport := httpx.Transport(env).Clone()
	transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: min(timeout, 5*time.Second), KeepAlive: 30 * time.Second})
	transport.TLSHandshakeTimeout = min(timeout, 5*time.Second)
	transport.ResponseHeaderTimeout = timeout
	defer transport.CloseIdleConnections()
	trip := http.RoundTripper(transport)
	// Apply custom CA or insecure TLS settings for requests to the route's own origin.
	if r, ok := ctx.Value(routingKey{}).(routing); ok && (r.trust != (httpx.Trust{}) || r.twin.Scheme == "https") {
		own := transport.Clone()
		// Config logs unusable CA files directly and omits them here.
		own.TLSClientConfig, _ = r.trust.Config(env)
		// Verify localhost certificates against the configured hostname when dialing 127.0.0.1.
		if r.twin.Host != "" {
			own.TLSClientConfig.ServerName = r.origin.Host
		}
		defer own.CloseIdleConnections()
		trip = trusted{route: r, own: own, other: transport}
	}
	client := &http.Client{Transport: trip, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if !follow {
			return http.ErrUseLastResponse
		}
		return httpx.Redirect(next, via)
	}}
	response, err := client.Do(request)
	if err != nil {
		noted(ctx, func(u *Unlisted) { *u = Unlisted{URL: target, Err: err} })
		return nil, err
	}
	defer response.Body.Close()
	noted(ctx, func(u *Unlisted) {
		*u = Unlisted{URL: target}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			u.Status = response.StatusCode
		}
	})
	answered := &answer{status: response.StatusCode, header: response.Header}
	read := &paced{body: response.Body, wait: timeout}
	read.timer = time.AfterFunc(timeout, func() {
		read.idle.Store(true)
		cancel()
	})
	defer read.timer.Stop()
	limit := int64(bodyLimit)
	if !answered.ok() {
		// Cap error body reads so stalled rejections do not block error handling.
		limit = rejectionLimit
		cut := time.AfterFunc(rejectionWait, cancel)
		defer cut.Stop()
	}
	stream := io.Reader(read)
	if strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") && !response.Uncompressed {
		zipped, err := gzip.NewReader(read)
		switch {
		case err == nil:
			defer zipped.Close()
			stream = zipped
		case answered.ok():
			return nil, err
		default:
			return answered, nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(stream, limit))
	answered.body = data
	if err != nil && answered.ok() {
		return nil, err
	}
	return answered, nil
}

// paced wraps an io.Reader with an idle read timeout that cancels the request if stalled.
type paced struct {
	body  io.Reader
	wait  time.Duration
	timer *time.Timer
	idle  atomic.Bool
}

func (p *paced) Read(b []byte) (int, error) {
	p.timer.Reset(p.wait)
	n, err := p.body.Read(b)
	if err != nil && !errors.Is(err, io.EOF) && p.idle.Load() {
		err = os.ErrDeadlineExceeded
	}
	return n, err
}

// trusted routes same-origin requests through the custom TLS transport and cross-origin redirects through the default transport.
type trusted struct {
	route      routing
	own, other *http.Transport
}

func (t trusted) RoundTrip(request *http.Request) (*http.Response, error) {
	if t.route.holds(request.URL.String()) {
		return t.own.RoundTrip(request)
	}
	return t.other.RoundTrip(request)
}

// connectTimeout reports whether err is a TCP dial timeout.
func connectTimeout(err error) bool {
	if op, ok := errors.AsType[*net.OpError](err); ok {
		return op.Op == "dial" && op.Timeout()
	}
	return false
}

// ConnectTimeout reports whether err represents a TCP dial timeout.
func ConnectTimeout(err error) bool {
	return connectTimeout(err)
}

// ProbeGet performs an HTTP GET request for endpoint discovery and returns status, body, 2xx flag, and error.
func ProbeGet(ctx context.Context, cfg *config.Config, target string, headers map[string]string, timeout time.Duration, follow bool) (status int, body []byte, ok bool, err error) {
	reply, err := send(ctx, cfg.Getenv, http.MethodGet, target, headers, nil, timeout, follow)
	if err != nil {
		return 0, nil, false, err
	}
	return reply.status, reply.body, reply.ok(), nil
}

// Request executes an HTTP request and decodes the JSON object response, returning StatusError on non-2xx status.
func Request(ctx context.Context, cfg *config.Config, method, target string, headers map[string]string, body []byte, timeout time.Duration) (map[string]any,
	error) {
	reply, err := send(ctx, cfg.Getenv, method, target, headers, body, timeout, true)
	if err != nil {
		return nil, err
	}
	if !reply.ok() {
		return nil, &StatusError{Status: reply.status, URL: target, Body: reply.body}
	}
	if len(bytes.TrimSpace(reply.body)) == 0 {
		return map[string]any{}, nil
	}
	data, err := reply.json()
	if err != nil {
		return nil, err
	}
	switch v := data.(type) {
	case map[string]any:
		return v, nil
	case nil:
		return map[string]any{}, nil
	}
	return nil, fmt.Errorf("%s returned an unexpected JSON response type", target)
}
