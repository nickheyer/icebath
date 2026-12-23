package transport

import (
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Pool caches http.Transport instances keyed by connect timeout, TLS trust settings, and protocol mode.
type Pool struct {
	transports sync.Map
}

// trust keys pooled HTTP transports by connect timeout, TLS configuration, proxy environment, and HTTP/1.1 mode.
type trust struct {
	connect time.Duration
	// TLS verification and custom CA certificate configuration.
	check httpx.Trust
	base  *http.Transport
	// Disable HTTP/2 ALPN negotiation for HTTP/1.1-only servers.
	plain bool
}

const (
	// Idle duration before sending an HTTP/2 keepalive ping.
	quietPing = 30 * time.Second
	// Timeout waiting for an HTTP/2 ping response before closing the connection.
	pingAnswer = 15 * time.Second
)

// Client returns a pooled *http.Client configured with proxy, TLS trust, connect timeout, and redirect handling.
// When follow is true, redirects strip credentials across origin boundaries via httpx.Redirect.
func (p *Pool) Client(settings config.View, connect time.Duration, follow bool) *http.Client {
	return p.client(settings, connect, follow, false)
}

// Plain returns a Client forced to HTTP/1.1 without ALPN negotiation (for HTTP/1.1-only local servers).
func (p *Pool) Plain(settings config.View, connect time.Duration, follow bool) *http.Client {
	return p.client(settings, connect, follow, true)
}

func (p *Pool) client(settings config.View, connect time.Duration, follow, plain bool) *http.Client {
	key := trust{connect: connect, check: httpx.Trust{CA: strings.TrimSpace(settings.GetString(providerconfig.CACert)),
		Shown:    strings.TrimSpace(settings.WrittenString(providerconfig.CACert)),
		Insecure: settings.Exists() && !settings.GetBool(providerconfig.VerifyTLS)}, base: httpx.Transport(settings.Getenv), plain: plain}
	pooled, ok := p.transports.Load(key)
	if !ok {
		transport := key.base.Clone()
		transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second})
		// Config logs and ignores unusable CA files, leaving TLSClientConfig nil when invalid.
		transport.TLSClientConfig, _ = key.check.Config(settings.Getenv)
		transport.TLSHandshakeTimeout = connect
		transport.MaxIdleConns = 100
		transport.IdleConnTimeout = 90 * time.Second
		transport.ExpectContinueTimeout = time.Second
		// Ping idle HTTP/2 connections to evict dead sockets after sleep or network changes before requests stall.
		transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: quietPing, PingTimeout: pingAnswer}
		if plain {
			transport = httpx.Plain(transport)
		}
		pooled, _ = p.transports.LoadOrStore(key, transport)
	}
	client := &http.Client{Transport: carried{base: pooled.(*http.Transport), profile: settings.Profile()}, CheckRedirect: httpx.Redirect}
	if query := provider.QueryOf(settings); len(query) > 0 {
		client.Transport = queried{base: client.Transport, query: query}
	}
	if !follow {
		client.CheckRedirect = unfollowed
	}
	return client
}

// Reset closes idle connections across all pooled transports and clears the pool, returning false if empty.
func (p *Pool) Reset() bool {
	held := false
	p.transports.Range(func(key, pooled any) bool {
		if p.transports.CompareAndDelete(key, pooled) {
			pooled.(*http.Transport).CloseIdleConnections()
			held = true
		}
		return true
	})
	return held
}

// unfollowed disables automatic redirect following so the caller receives redirect responses directly.
func unfollowed(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// carried registers dynamic or runtime request credentials with the log redactor before sending.
type carried struct {
	base    http.RoundTripper
	profile string
}

func (c carried) RoundTrip(request *http.Request) (*http.Response, error) {
	redact.Got(c.profile, redact.Carried(request.Header)...)
	return c.base.RoundTrip(request)
}

// queried appends configured query parameters to outgoing requests, omitting them on AWS-signed requests
// and cross-origin redirect hops to protect signatures and credentials.
type queried struct {
	base  http.RoundTripper
	query url.Values
}

func (q queried) RoundTrip(request *http.Request) (*http.Response, error) {
	if strayed(request) || strings.HasPrefix(request.Header.Get("Authorization"), "AWS4-") {
		return q.base.RoundTrip(request)
	}
	out := request.Clone(request.Context())
	out.URL, _ = url.Parse(provider.Queried(request.URL.String(), q.query))
	if out.URL == nil {
		return q.base.RoundTrip(request)
	}
	return q.base.RoundTrip(out)
}

// strayed reports whether request is a redirect hop in a chain that ever left the initial request's origin.
func strayed(request *http.Request) bool {
	first, hops := request, []*http.Request{}
	for first.Response != nil && first.Response.Request != nil {
		hops = append(hops, first)
		first = first.Response.Request
	}
	return slices.ContainsFunc(hops, func(hop *http.Request) bool { return !httpx.SameBaseOrigin(first.URL.String(), hop.URL.String()) })
}

// ExtraBody merges provider extra_body and model-specific model_extra_body fields into a new map.
func ExtraBody(settings config.View, model string) map[string]any {
	body := map[string]any{}
	if fields, ok := settings.Get(providerconfig.ExtraBody).(map[string]any); ok {
		maps.Copy(body, fields)
	}
	if fields, ok := modelBody(settings.Get(providerconfig.ModelBodies), model); ok {
		maps.Copy(body, fields)
	}
	return body
}

// modelBody looks up model-specific body overrides by exact match first, then case-insensitively in sorted key order.
func modelBody(table any, model string) (map[string]any, bool) {
	models, _ := table.(map[string]any)
	model = strings.TrimSpace(model)
	if model == "" || len(models) == 0 {
		return nil, false
	}
	if fields, ok := models[model].(map[string]any); ok {
		return fields, true
	}
	for _, name := range slices.Sorted(maps.Keys(models)) {
		if fields, ok := models[name].(map[string]any); ok && strings.EqualFold(strings.TrimSpace(name), model) {
			return fields, true
		}
	}
	return nil, false
}

// Extra populates default transport headers, provider additions, and affinity headers onto h
// without overriding icebath-controlled headers or route credentials.
func Extra(h http.Header, cfg *config.Config, spec provider.Spec, route provider.Route, settings config.View, affinity string, openai bool) error {
	keyed := strings.TrimSpace(route.APIKey) != "" || route.Sign != nil
	if headers, ok := cfg.Get(transportconfig.DefaultHeaders).(map[string]any); ok && openai {
		for name, value := range headers {
			if value != nil && !provider.Controlled(name, keyed) {
				h.Set(name, cast.ToString(value))
			}
		}
	}
	additions, err := spec.Additional(settings, route.BaseURL, keyed, route.Sign != nil)
	if err != nil {
		return err
	}
	for _, added := range additions.Headers {
		if given, ok := folded(route.Headers, added.Name); ok && given != added.Value {
			continue
		}
		h.Set(added.Name, added.Value)
	}
	if name := strings.TrimSpace(settings.GetString(providerconfig.AffinityHeader)); name != "" && affinity != "" {
		h.Set(name, affinity)
	}
	return nil
}

// folded performs a case-insensitive header lookup in a string map.
func folded(headers map[string]string, name string) (string, bool) {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}
