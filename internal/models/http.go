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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// requestDeadline caps how long one catalog or probe request may take, including its full body
const requestDeadline = 15 * time.Second

// bodyLimit caps the bytes read from one body
const bodyLimit = 64 << 20

// What is read of the body of a rejection, which is not waited on: what of it comes within half a second, at most 64 KiB
const (
	rejectionLimit = 64 << 10
	rejectionWait  = 500 * time.Millisecond
)

// routing has what a route carries on the provider requests made outside its transport, such as a model listing or a window probe,
// when they go to the route's origin. headers has what the provider adds (ANTHROPIC_CUSTOM_HEADERS, OpenAI-Project and the provider's
// own Headers), and query has the provider's Query parameters
type routing struct {
	origin httpx.Origin
	// twin is the origin of the route's address with localhost written as the IPv4 loopback, which the probes of a server on this machine
	// ask (ipv4), zero when the address names another host
	twin    httpx.Origin
	headers map[string]string
	query   url.Values
	trust   httpx.Trust // how the route's origin is checked: the provider's ssl_ca_cert and ssl_verify
}

// holds reports whether a request to the address goes to the route's origin, as the route's address writes it or with localhost written
// as the IPv4 loopback
func (r routing) holds(target string) bool {
	origin := httpx.BaseOrigin(target)
	return origin == r.origin || r.twin.Host != "" && origin == r.twin
}

type routingKey struct{}

// Routed returns a context with requests that carry the route's headers, under their own headers, and its Query parameters when they
// go to the route's base URL origin, the same scheme, host and port, localhost also as the IPv4 loopback the probes ask, and that check the
// server there as the provider's settings say. A route that AWS signs leaves its Query parameters out. The host asks every registrant about a route with this context, so every provider
// listing, probe or usage reading sends them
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

// carried adds the context route's headers and Query parameters to a request that goes to the route's origin, and returns the request
// address and headers. The route headers go under the request headers, so a header that icebath controls keeps the request value. A
// request to another scheme, host or port gets neither, so a secret in the route headers never follows it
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

// Unlisted explains why a provider has no model list: the last address asked, and the error status in the answer, the failure to reach
// the address, or an answer without a list. When none of those apply, the answer was an empty list
type Unlisted struct {
	URL    string
	Status int
	Err    error
	Shape  bool
	// None is true when no plugin lists the models for the route's kind and the route has no address to ask.
	None bool
}

// unlistedKey is the context key for the Unlisted where a listing notes what its requests met
type unlistedKey struct{}

// noting returns a context with requests that note what they meet in the Unlisted
func noting(ctx context.Context, unlisted *Unlisted) context.Context {
	return context.WithValue(ctx, unlistedKey{}, unlisted)
}

// noted notes what a listing request met, when the context belongs to a listing
func noted(ctx context.Context, note func(*Unlisted)) {
	if unlisted, ok := ctx.Value(unlistedKey{}).(*Unlisted); ok {
		note(unlisted)
	}
}

// Refused reports whether the provider turned the listing's key away or could not be reached at all.
func (u Unlisted) Refused() bool {
	return u.Err != nil || u.Status == http.StatusUnauthorized || u.Status == http.StatusForbidden
}

// Reason explains, in sentences for the user, why the named provider has no models to pick and what to do next
func (u Unlisted) Reason(name string) string {
	at := ""
	if u.URL != "" {
		at = " at " + u.URL
	}
	switch {
	case u.None:
		return fmt.Sprintf("icebath can't read a model list from %s. Type the model's id instead.", name)
	case u.Err != nil:
		return fmt.Sprintf("icebath could not reach %s%s, because %s. Check its address and that the server runs, then try again.", name, at,
			unreached(u.Err))
	case u.Status == http.StatusUnauthorized || u.Status == http.StatusForbidden:
		return fmt.Sprintf("%s refused to list its models%s, with HTTP status %d. Check its API key.", name, at, u.Status)
	case u.Status == http.StatusNotFound:
		return fmt.Sprintf("%s has no model list%s: it answered with HTTP status 404. Check its address.", name, at)
	case u.Status != 0:
		return fmt.Sprintf("%s answered with HTTP status %d when asked for its models%s. Try again later.", name, u.Status, at)
	case u.Shape:
		return fmt.Sprintf("%s answered%s with something other than a list of models. Check its address.", name, at)
	}
	return fmt.Sprintf("%s returned an empty model list%s.", name, at)
}

// unreached returns the reason that reaching an address failed, worded as the end of a sentence
func unreached(err error) string {
	var dns *net.DNSError
	var certificate *tls.CertificateVerificationError
	switch {
	case errors.As(err, &dns):
		return "its host name was not found"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "nothing answered there"
	case errors.As(err, &certificate):
		return "its certificate is not trusted"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded):
		return "it did not answer in time"
	}
	if failure, ok := errors.AsType[net.Error](err); ok && failure.Timeout() {
		return "it did not answer in time"
	}
	text := err.Error()
	if i := strings.LastIndex(text, ": "); i >= 0 {
		text = text[i+2:]
	}
	return "of this error: " + text
}

// GetJSON sends a GET to the address through the proxy and authorities in the profile environment and returns the JSON answer. Any
// status other than success is an error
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

// StatusError is an answer to a request with a status other than success
type StatusError struct {
	Status int
	URL    string
	// Body is what the server answered with
	Body []byte
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s answered with HTTP status %d", e.URL, e.Status)
}

// HTTPStatus returns the status the server answered with, which a reader outside this package finds by this method
func (e *StatusError) HTTPStatus() int {
	return e.Status
}

// Status returns the HTTP status in a request error, or 0 when the request did not get an answer
func Status(err error) int {
	if status, ok := errors.AsType[*StatusError](err); ok {
		return status.Status
	}
	return 0
}

// answer has the status, headers and body that answer one request
type answer struct {
	status int
	header http.Header
	body   []byte
}

func (a *answer) ok() bool {
	return a.status >= 200 && a.status < 300
}

// json returns the body as any JSON value
func (a *answer) json() (any, error) {
	var data any
	if err := json.Unmarshal(bytes.TrimPrefix(a.body, []byte("\xef\xbb\xbf")), &data); err != nil {
		return nil, err
	}
	return data, nil
}

// object returns the body when it is a JSON object, and otherwise an empty object
func (a *answer) object() map[string]any {
	data, _ := a.json()
	if object, ok := data.(map[string]any); ok {
		return object
	}
	return map[string]any{}
}

// send sends one request through the proxy and authorities in the profile environment, under the timeout for connecting and for each
// read and the deadline for the full request. A redirect is followed when asked, with httpx.Redirect: once a hop leaves the first
// request's origin, that hop and every later hop keep only the portable headers and lose the Referer, the user info and each repeated
// credential query parameter, and a hop off the origin that would send the body again ends the chain with the redirect as the answer. A
// redirect that is not followed is the answer
func send(ctx context.Context, env httpx.Env, method, target string, headers map[string]string, body []byte, timeout time.Duration, follow bool) (*answer,
	error) {
	// Nothing is sent inside the offline scope, and nothing is noted for a listing either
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
	// A request to the route's own origin checks its server as the provider's settings say: its CA file added, or no check at all
	if r, ok := ctx.Value(routingKey{}).(routing); ok && (r.trust != (httpx.Trust{}) || r.twin.Scheme == "https") {
		own := transport.Clone()
		// Config tells a CA file it can't use in the log and leaves it out, so its error has nothing more for a request
		own.TLSClientConfig, _ = r.trust.Config(env)
		// A request to the IPv4 loopback in place of localhost checks the certificate by the name the route's address gives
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
		// A rejection is not waited on for its body: what of it comes at once is kept, for a reader that tells refusals apart by their
		// words, and the rest is left unread
		limit = rejectionLimit
		cut := time.AfterFunc(rejectionWait, cancel)
		defer cut.Stop()
	}
	stream := io.Reader(read)
	if strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") && !response.Uncompressed {
		zipped, err := gzip.NewReader(read)
		switch {
		case err == nil:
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

// paced reads the body of an answer and cancels its request once a read waits longer than wait for the next bytes, as a read timeout of
// the socket would; that read then fails with os.ErrDeadlineExceeded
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

// trusted sends each hop of a request to the route's origin through the transport that checks the server as the provider's settings say,
// and every hop to another origin, such as a redirect away from it, through the one that checks the server against the profile's
// authorities alone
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

// connectTimeout reports whether the request failed while connecting. A server that took the connection and then went quiet does not
// count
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

// Request sends one request through the proxy and authorities in the profile environment and returns the JSON object in the answer. An
// empty body gives an empty object, and any status other than success gives a StatusError. Redirects are followed, without the
// credentials when they lead to another origin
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
	return nil, fmt.Errorf("%s answered with something other than a set of fields", target)
}
