package proxy

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Bounds on a forwarded request.
const (
	// Largest request body read, which bounds every way a body arrives, chunked bodies included.
	maxRequest = 10_000_000
	// Largest refused response body read to decide on a retry. The rest still reaches the app when no retry happens.
	maxRefusal = 1 << 20
	// How long an app may take to send request headers.
	headerWait = 10 * time.Second
	// How long the upstream may take to accept a connection, and to send the next byte of a response.
	connectWait = 15 * time.Second
	readWait    = 5 * time.Minute
)

// hopHeaders are dropped from a forwarded request and response. Host and Content-Length are set again for the next hop, client auth
// headers and cookies are stripped before attaching the upstream sign-in, and the rest belong to one connection only.
var hopHeaders = []string{"Host", "Content-Length", "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer",
	"Trailers", "Transfer-Encoding", "Upgrade", "Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key", "Cookie"}

// retried lists the upstream statuses that earn one retry with a renewed or other sign-in: a refused or expired sign-in, a plan that
// lacks access, and a rate or spending limit on one account.
var retried = []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests}

// filtered returns a copy of header without hop-by-hop headers, the headers its Connection header names, and drop.
func filtered(header http.Header, drop ...string) http.Header {
	out := header.Clone()
	if out == nil {
		out = http.Header{}
	}
	for _, value := range header.Values("Connection") {
		for name := range strings.SplitSeq(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				out.Del(name)
			}
		}
	}
	for _, name := range slices.Concat(hopHeaders, drop) {
		out.Del(name)
	}
	return out
}

// gate serves one listener. It turns away requests a web page or a foreign host name sent, answers the health check, and forwards the
// allowed paths under /v1 with the upstream's sign-in attached. It never reads, logs or rewrites a forwarded body, except to add one
// missing [DONE] frame after an event stream that ended cleanly.
type gate struct {
	// Title of the upstream, shown by the health check, and the paths under /v1 forwarded to it.
	title string
	paths []string
	guard guard
	// Access key required for /v1 requests when the listener is not bound to loopback.
	accessKey string
	// Client that sends upstream requests.
	client *http.Client
	// Provider kinds whose error wording classifies a refused request, or nil for the wording every format shares.
	kinds *provider.Registry
	// route resolves the upstream route with a ready sign-in. ready reports without network access whether a sign-in exists.
	route func(ctx context.Context) (provider.Route, error)
	ready func() bool
}

func (g *gate) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	_, hasOrigin := request.Header["Origin"]
	_, hasSite := request.Header["Sec-Fetch-Site"]
	if code := g.guard.refusal(request.Host, request.Header.Get("Origin"), hasOrigin, request.Header.Get("Sec-Fetch-Site"), hasSite); code != "" {
		failed(w, http.StatusForbidden, code, "Request refused: this proxy accepts no browser requests and no foreign host names.")
		return
	}
	switch path := request.URL.Path; {
	case path == "/health":
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			failed(w, http.StatusMethodNotAllowed, "method_not_allowed", "The health check answers GET requests only.")
			return
		}
		// The health check never goes upstream.
		answer(w, http.StatusOK, map[string]any{"status": "ok", "upstream": g.title, "authenticated": g.ready()})
	case strings.HasPrefix(path, "/v1/"):
		if !g.guard.local && !g.authorized(request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="icebath"`)
			failed(w, http.StatusUnauthorized, keyRequired, "Access key required. Send Authorization: Bearer <key> or X-Api-Key: <key>.")
			return
		}
		g.forward(w, request, "/"+strings.TrimLeft(strings.TrimPrefix(path, "/v1/"), "/"))
	default:
		g.unknown(w, path)
	}
}

// authorized reports whether request carries g.accessKey in Authorization: Bearer or X-Api-Key.
func (g *gate) authorized(request *http.Request) bool {
	if g.accessKey == "" {
		return false
	}
	want := []byte(g.accessKey)
	if auth := strings.TrimSpace(request.Header.Get("Authorization")); len(auth) > len("bearer ") && strings.EqualFold(auth[:len("bearer ")], "bearer ") {
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(auth[len("bearer "):])), want) == 1 {
			return true
		}
	}
	if key := strings.TrimSpace(request.Header.Get("X-Api-Key")); key != "" {
		if subtle.ConstantTimeCompare([]byte(key), want) == 1 {
			return true
		}
	}
	return false
}

// unknown answers a request for a path this proxy does not forward.
func (g *gate) unknown(w http.ResponseWriter, path string) {
	allowed := make([]string, 0, len(g.paths))
	for _, held := range slices.Sorted(slices.Values(g.paths)) {
		allowed = append(allowed, "/v1"+held)
	}
	failed(w, http.StatusNotFound, "path_not_allowed", fmt.Sprintf("Path %s is not forwarded by this proxy. Allowed paths: %s.", path,
		strings.Join(allowed, ", ")))
}

// forward sends the request for rel, a path under /v1, upstream with the sign-in attached, retries once with a renewed or other
// sign-in when the upstream refuses the first, and relays the response.
func (g *gate) forward(w http.ResponseWriter, request *http.Request, rel string) {
	if !slices.Contains(g.paths, rel) {
		g.unknown(w, "/v1"+rel)
		return
	}
	// The body is read once so a retry can send it again.
	body, err := io.ReadAll(http.MaxBytesReader(w, request.Body, maxRequest))
	if err != nil {
		if _, large := errors.AsType[*http.MaxBytesError](err); large {
			failed(w, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("The request body is larger than %d bytes.",
				maxRequest))
			return
		}
		failed(w, http.StatusBadRequest, "request_unread", "The request body could not be read.")
		return
	}
	ctx := request.Context()
	route, err := g.route(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Sign-in proxy could not resolve the upstream sign-in")
		failed(w, http.StatusUnauthorized, "upstream_auth_failed", strs.Full(err.Error()))
		return
	}
	response, key, err := g.send(request, rel, body, route)
	if err != nil {
		g.unreached(ctx, w, err)
		return
	}
	var held io.Reader = response.Body
	if slices.Contains(retried, response.StatusCode) && route.Keeper != nil && route.Keeper.Recover != nil {
		refused, _ := io.ReadAll(io.LimitReader(response.Body, maxRefusal))
		held = io.MultiReader(bytes.NewReader(refused), response.Body)
		if next, ok := g.retry(ctx, route, key, response, refused); ok {
			log.Info().Int("status", response.StatusCode).Msg("Sign-in proxy retrying with a renewed or other upstream sign-in")
			response.Body.Close()
			if response, _, err = g.send(request, rel, body, next); err != nil {
				g.unreached(ctx, w, err)
				return
			}
			held = response.Body
		}
	}
	relay(w, response, held)
}

// retry asks the route's keeper for a renewed or other sign-in after the upstream refused the first, returning it when its key
// differs from the refused one. A rate limit never renews: it cools the limited account and moves to another, as a refresh would hit
// the same limit.
func (g *gate) retry(ctx context.Context, route provider.Route, key string, response *http.Response, refused []byte) (provider.Route,
	bool) {
	var spec provider.Spec
	if route.Resolved != nil {
		spec = *route.Resolved
	}
	failure := transport.Refused{Route: route, Spec: spec, Kinds: g.kinds}.HTTP(response.StatusCode, refused, response.Header)
	if response.StatusCode == http.StatusTooManyRequests {
		failure.Rotate = new(true)
	}
	next, ok := route.Keeper.Recover(ctx, failure)
	if !ok {
		return provider.Route{}, false
	}
	again, err := next.Key(ctx)
	if err != nil || again != "" && again == key {
		return provider.Route{}, false
	}
	return next, true
}

// send makes the upstream request for rel with route's sign-in, returning the response and the key it carried. The response body
// cancels the request once nothing arrives for readWait, and closing it ends the request.
func (g *gate) send(request *http.Request, rel string, body []byte, route provider.Route) (*http.Response, string, error) {
	ctx := request.Context()
	key, err := route.Key(ctx)
	if err != nil {
		return nil, "", &signing{err: err}
	}
	target := strings.TrimRight(route.BaseURL, "/") + rel
	if request.URL.RawQuery != "" {
		target += "?" + request.URL.RawQuery
	}
	ctx, cancel := context.WithCancel(ctx)
	out, err := http.NewRequestWithContext(ctx, request.Method, target, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, "", err
	}
	// The app's Accept-Encoding is dropped so the body arrives decoded and an event stream can be read for its end.
	out.Header = filtered(request.Header, "Accept-Encoding")
	for name, value := range route.Headers {
		out.Header.Set(name, value)
	}
	route.KeyForm().Set(out.Header, key)
	if route.Sign != nil {
		if err := route.Sign(out, body); err != nil {
			cancel()
			return nil, "", &signing{err: err}
		}
	}
	response, err := g.client.Do(out)
	if err != nil {
		cancel()
		return nil, "", err
	}
	response.Body = &idle{ReadCloser: response.Body, timer: time.AfterFunc(readWait, cancel), cancel: cancel}
	return response, key, nil
}

// signing is a sign-in that could not be added to the upstream request.
type signing struct {
	err error
}

func (s *signing) Error() string { return s.err.Error() }
func (s *signing) Unwrap() error { return s.err }

// unreached answers a request the upstream never answered.
func (g *gate) unreached(ctx context.Context, w http.ResponseWriter, err error) {
	if ctx.Err() != nil {
		return
	}
	if _, sign := errors.AsType[*signing](err); sign {
		failed(w, http.StatusUnauthorized, "upstream_auth_failed", strs.Full(err.Error()))
		return
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		failed(w, http.StatusGatewayTimeout, "upstream_timeout", "The upstream request timed out.")
		return
	}
	log.Warn().Err(err).Msg("Sign-in proxy could not reach the upstream")
	failed(w, http.StatusBadGateway, "upstream_unreachable", "Upstream connection failed: "+strs.Full(httpx.Unaddressed(err).Error()))
}

// idle is an upstream response body that cancels its request once nothing arrives for readWait.
type idle struct {
	io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
}

func (b *idle) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.timer.Reset(readWait)
	return n, err
}

func (b *idle) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// relay sends the upstream status, the response headers without hop-by-hop ones, and then body as it arrives. After an event stream
// that ended cleanly with a finished choice but without [DONE], it adds one [DONE] frame.
func relay(w http.ResponseWriter, response *http.Response, body io.Reader) {
	defer response.Body.Close()
	header := w.Header()
	for name, values := range filtered(response.Header) {
		header[name] = values
	}
	w.WriteHeader(response.StatusCode)
	control := http.NewResponseController(w)
	control.Flush()
	var watch *tracker
	if streamed(response.Header) {
		watch = &tracker{}
	}
	buffer := make([]byte, 32<<10)
	for {
		n, err := body.Read(buffer)
		if n > 0 {
			if watch != nil {
				watch.feed(buffer[:n])
			}
			if _, err := w.Write(buffer[:n]); err != nil {
				// The app hung up.
				return
			}
			control.Flush()
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if watch != nil {
				watch.interrupt()
			}
			log.Warn().Err(err).Msg("Sign-in proxy stream from the upstream was interrupted")
			return
		}
	}
	if watch != nil && watch.owed() {
		if _, err := w.Write(doneFrame); err == nil {
			control.Flush()
		}
	}
}

// failed answers with an OpenAI-style error body.
func failed(w http.ResponseWriter, status int, code, message string) {
	answer(w, status, map[string]any{"error": map[string]any{"message": message, "type": code, "code": code}})
}

// answer writes body as JSON with status.
func answer(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
