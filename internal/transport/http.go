package transport

import (
	"cmp"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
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
	// ca is the file with the authorities that the provider adds, read from the setting, and caShown is the setting text that a warning shows
	ca, caShown string
	insecure    bool
	base        *http.Transport
	// plain reports whether the provider speaks only HTTP/1.1, without an ALPN protocol in the handshake
	plain bool
}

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
	key := trust{connect: connect, ca: strings.TrimSpace(settings.GetString(providerconfig.CACert)),
		caShown:  strings.TrimSpace(settings.WrittenString(providerconfig.CACert)),
		insecure: settings.Exists() && !settings.GetBool(providerconfig.VerifyTLS), base: httpx.Transport(settings.Getenv), plain: plain}
	pooled, ok := p.transports.Load(key)
	if !ok {
		transport := key.base.Clone()
		transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second})
		transport.TLSClientConfig = tlsConfig(key, settings.Getenv)
		transport.TLSHandshakeTimeout = connect
		transport.MaxIdleConns = 100
		transport.IdleConnTimeout = 90 * time.Second
		transport.ExpectContinueTimeout = time.Second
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

// tlsConfig returns the TLS settings for a provider: the authorities that the profile environment trusts plus the authorities that the
// provider adds, or no server check at all
func tlsConfig(t trust, env httpx.Env) *tls.Config {
	config := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: t.insecure, RootCAs: httpx.Roots(env)}
	if t.ca == "" {
		return config
	}
	pool := httpx.Pool(env)
	raw, err := os.ReadFile(t.ca)
	if err != nil || !pool.AppendCertsFromPEM(raw) {
		// The warning shows the file path from the setting text and never the value from a variable in that text
		shown, why := cmp.Or(t.caShown, t.ca), "it has no certificates"
		if err != nil {
			why = strings.ReplaceAll(err.Error(), t.ca, shown)
		}
		log.Warn().Str("file", shown).Str("error", why).
			Msg("A provider's CA certificate file could not be used, so its server is checked against the authorities the profile trusts")
		return config
	}
	config.RootCAs = pool
	return config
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
