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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Pool keeps the HTTP transports for a wire: one transport for each connect limit and certificate setup among the providers that the wire
// reaches, so connections are reused
type Pool struct {
	transports sync.Map
}

// trust is the certificate setup for the connections to a provider, with the profile environment transport that makes them. That transport
// sets the proxy and the authorities that the profile trusts
type trust struct {
	connect time.Duration
	// check is how the connections check the provider's server: the CA file the provider adds and its setting text, or no check at all
	check httpx.Trust
	base  *http.Transport
	// plain reports whether the provider speaks only HTTP/1.1, without an ALPN protocol in the handshake
	plain bool
}

const (
	// quietPing is how long a pooled HTTP/2 connection to a provider may bring nothing before it is pinged
	quietPing = 30 * time.Second
	// pingAnswer is how long that ping may go unanswered before the connection is dropped with every request on it
	pingAnswer = 15 * time.Second
)

// Client returns the HTTP client for a provider. The client goes through the proxy and authorities from the profile environment, bounds its
// dial and handshake by the connect limit and checks the server the way the provider settings say. With follow, the client follows
// redirects with httpx.Redirect, so a credential never leaves the first request's origin. Without follow, the client returns a redirect to
// the caller as the answer
func (p *Pool) Client(settings config.View, connect time.Duration, follow bool) *http.Client {
	return p.client(settings, connect, follow, false)
}

// Plain is Client for a provider with a program that speaks only HTTP/1.1 without an ALPN protocol, like the Antigravity hub (httpx.Plain)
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
		// Config tells a CA file it can't use in the log and leaves it out, so its error has nothing more for a connection
		transport.TLSClientConfig, _ = key.check.Config(settings.Getenv)
		transport.TLSHandshakeTimeout = connect
		transport.MaxIdleConns = 100
		transport.IdleConnTimeout = 90 * time.Second
		transport.ExpectContinueTimeout = time.Second
		// An HTTP/2 connection that died without a word, such as after the computer slept or the network changed, is found by a ping and
		// dropped, so no request waits on it until a stale limit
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

// Reset closes the idle connections of every pooled transport and forgets them, so the next client dials new ones. A connection in use is
// left to finish its request. false when the pool held none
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

// unfollowed is the CheckRedirect for a client that never follows a redirect. The client returns the redirect to the caller as the answer
func unfollowed(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// carried is the transport for a provider client. It passes each secret in the request headers to the log redactor before the request goes
// out, because a key from another program's sign-in, or a key that a renewal minted, is not in the settings
type carried struct {
	base    http.RoundTripper
	profile string
}

func (c carried) RoundTrip(request *http.Request) (*http.Response, error) {
	redact.Got(c.profile, redact.Carried(request.Header)...)
	return c.base.RoundTrip(request)
}

// queried is the transport for a provider with settings that add query parameters. Every request from the client gets the parameters,
// because every request to the provider passes through this transport. Two requests go without them: a request that AWS signed, because an
// added parameter would break the signature, and a redirect hop in a chain that has left the first request's origin, because an API key
// among the parameters must never reach another origin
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

// strayed reports whether the request is a redirect hop in a chain that has left its first request's origin: the request or an earlier hop
// has another scheme, host or effective port. Go sets Response on each redirect hop, and the Request field in that response is the hop
// before, so the walk reaches the first request. A chain that comes back to the origin stays strayed, and a first request without an origin
// counts as left, the same rule that httpx.Redirect applies to the headers
func strayed(request *http.Request) bool {
	first, hops := request, []*http.Request{}
	for first.Response != nil && first.Response.Request != nil {
		hops = append(hops, first)
		first = first.Response.Request
	}
	return slices.ContainsFunc(hops, func(hop *http.Request) bool { return !httpx.SameBaseOrigin(first.URL.String(), hop.URL.String()) })
}

// ExtraBody returns the fields the provider's settings add to the body of a request for the model: its extra_body, then the fields
// model_extra_body keeps for the model over them, the model found by its id as written, otherwise in any case. The map is the caller's
// own and empty when they add none. A wire puts them under the request's own Extra, so a field the request sets wins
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

// modelBody returns the fields that a model_extra_body table keeps for the model: the entry under the model's id as written, otherwise the
// first entry, in name order, whose name is the id in another case or with spaces around it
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

// Extra sets the provider headers on every request, over the request's own headers: the transports' extra headers for the OpenAI APIs
// that accept them, then the provider's additions (its kind's variables, such as OPENAI_PROJECT_ID, and its own Headers), and the
// request's affinity key under the provider's affinity header. The affinity key is the work's Affinity, otherwise its session's scope,
// which a summary that continues the session in a new session keeps. No added header replaces a header that icebath controls, or a keyed
// request's credential. When the route's credential sets an added header to another value, the credential's value stays. It returns a
// user-facing error for an added header or parameter that can't be sent, and the request is refused with that error, like every route on
// such a provider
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

// folded returns the value for the header name in a header map, with the name matched in any case, and false when the map has no such
// header
func folded(headers map[string]string, name string) (string, bool) {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}
