package transport

import (
	"cmp"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"os"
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

// HTTP transports of a wire, one for each connect limit and certificate setting of the providers it reaches, so connections are reused
type Pool struct {
	transports sync.Map
}

// Certificate settings of a provider's connections, and the transport of the profile's environment they are made over, which names their
// proxy and the authorities the profile trusts
type trust struct {
	connect time.Duration
	// File of the authorities the provider adds, as it is read and as its setting writes it, which a warning names
	ca, caShown string
	insecure    bool
	base        *http.Transport
	// Speaks HTTP/1.1 alone, offering no ALPN
	plain bool
}

// HTTP client of a provider: through the proxy and authorities of its profile's environment, its dial and handshake bounded by the
// connect limit, its server checked as the provider's settings say, and redirects left to the caller when follow is false
func (p *Pool) Client(settings config.View, connect time.Duration, follow bool) *http.Client {
	return p.client(settings, connect, follow, false)
}

// Plain is Client for a provider whose program speaks HTTP/1.1 alone and offers no ALPN, as Antigravity's hub does (httpx.Plain)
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
	client := &http.Client{Transport: carried{base: pooled.(*http.Transport), profile: settings.Profile()}}
	if query := provider.QueryOf(settings); len(query) > 0 {
		client.Transport = queried{base: client.Transport, query: query}
	}
	if !follow {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return client
}

// The transport of a provider's client that hands each secret a request carries to the logs before it goes, as a key another program's
// sign-in holds or one a renewal minted comes from nowhere the settings keep
type carried struct {
	base    http.RoundTripper
	profile string
}

func (c carried) RoundTrip(request *http.Request) (*http.Response, error) {
	redact.Got(c.profile, redact.Carried(request.Header)...)
	return c.base.RoundTrip(request)
}

// The transport of a provider whose settings add query parameters: every request of its client goes with them, the one place every
// request to the provider passes, except one AWS signed, whose signature an added parameter would break
type queried struct {
	base  http.RoundTripper
	query url.Values
}

func (q queried) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasPrefix(request.Header.Get("Authorization"), "AWS4-") {
		return q.base.RoundTrip(request)
	}
	out := request.Clone(request.Context())
	out.URL, _ = url.Parse(provider.Queried(request.URL.String(), q.query))
	if out.URL == nil {
		return q.base.RoundTrip(request)
	}
	return q.base.RoundTrip(out)
}

// TLS settings of a provider: the authorities its profile's environment trusts with its own added, or no check at all
func tlsConfig(t trust, env httpx.Env) *tls.Config {
	config := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: t.insecure, RootCAs: httpx.Roots(env)}
	if t.ca == "" {
		return config
	}
	pool := httpx.Pool(env)
	raw, err := os.ReadFile(t.ca)
	if err != nil || !pool.AppendCertsFromPEM(raw) {
		// The file is named as its setting writes it, never with the value of a variable it names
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
// that accept them, then the provider's additions (its kind's variables, such as OPENAI_PROJECT_ID, and its own Headers), and the request's
// affinity key under the provider's affinity header. The affinity key is the work's Affinity, otherwise its session's scope, which a summary
// that continues the session in a new session keeps. No added header replaces a header that icebath controls, or the credential of a
// keyed request. When the route's credential sets an added header to another value, the credential's value stays. It returns a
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

// Value of the header of the name in a map of headers, its name in any case
func folded(headers map[string]string, name string) (string, bool) {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}
