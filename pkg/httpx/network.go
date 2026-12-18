package httpx

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/net/http/httpproxy"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Env looks up an environment variable for a request, returning "" if unset. Callers can supply profile-scoped lookups to isolate proxy
// and CA settings.
type Env func(name string) string

// first returns the first non-empty trimmed value among names in env.
func (env Env) first(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(env(name)); value != "" {
			return value
		}
	}
	return ""
}

// proxyNames lists proxy environment variables in lookup order.
var proxyNames = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"}

// proxies builds an httpproxy.Config from env, ignoring HTTP_PROXY under CGI.
func proxies(env Env) *httpproxy.Config {
	all := env.first("ALL_PROXY", "all_proxy")
	return &httpproxy.Config{
		HTTPProxy:  cmp.Or(env.first("HTTP_PROXY", "http_proxy"), all),
		HTTPSProxy: cmp.Or(env.first("HTTPS_PROXY", "https_proxy"), all),
		NoProxy:    env.first("NO_PROXY", "no_proxy"),
		CGI:        env("REQUEST_METHOD") != "",
	}
}

// Proxy returns a request proxy selector backed by env instead of process-wide environment variables.
func Proxy(env Env) func(*http.Request) (*url.URL, error) {
	find := proxies(env).ProxyFunc()
	return func(req *http.Request) (*url.URL, error) { return find(req.URL) }
}

// ProxyChoices returns a request proxy selector like Proxy(env) together with every proxy URL that selector can return, both read
// from one look at env. NO_PROXY only narrows which requests go through a proxy, so the list holds the proxies configured for http and
// https requests whatever NO_PROXY says, except an HTTP_PROXY the selector refuses to use under CGI.
func ProxyChoices(env Env) (func(*http.Request) (*url.URL, error), []*url.URL) {
	settings := proxies(env)
	find := settings.ProxyFunc()
	settings.NoProxy = ""
	every := settings.ProxyFunc()
	var choices []*url.URL
	for _, scheme := range []string{"http", "https"} {
		// Without NO_PROXY the selector picks by scheme alone for any host that is neither localhost nor a loopback address.
		if via, err := every(&url.URL{Scheme: scheme, Host: "proxy.invalid"}); err == nil && via != nil {
			choices = append(choices, via)
		}
	}
	return func(req *http.Request) (*url.URL, error) { return find(req.URL) }, choices
}

// Proxied reports whether env configures any proxy.
func Proxied(env Env) bool {
	return env.first(proxyNames...) != ""
}

// authorityFiles lists environment variables specifying extra PEM CA certificate files.
var authorityFiles = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

// authorityDirs is the environment variable specifying extra PEM CA certificate directories.
const authorityDirs = "SSL_CERT_DIR"

// roots caches *x509.CertPool instances keyed by configured certificate paths.
var roots sync.Map

// authorities tracks a cached certificate pool along with file version metadata and last check time.
type authorities struct {
	versions string
	settled  bool
	pool     *x509.CertPool
	looked   time.Time
}

// rootsLook limits how often Roots re-stats cached certificate files.
const rootsLook = time.Second

// certificateVersions builds a version fingerprint for certificate files and directories so in-place edits are detected.
func certificateVersions(files, dirs []string) (string, bool) {
	var b strings.Builder
	all := true
	add := func(path string) {
		version, settled := fsx.Settled(path)
		b.WriteString(path + "\x00" + version + "\x00")
		all = all && settled
	}
	for _, path := range files {
		add(path)
	}
	for _, dir := range dirs {
		add(dir)
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if !entry.IsDir() {
				add(filepath.Join(dir, entry.Name()))
			}
		}
	}
	return b.String(), all
}

// Roots returns a CertPool combining system CAs with any PEM files or directories configured in env, or nil if none are configured. Pools
// are cached while files remain unchanged. Callers that modify the pool should use Pool instead.
func Roots(env Env) *x509.CertPool {
	var files, dirs []string
	for _, name := range authorityFiles {
		if path := strings.TrimSpace(env(name)); path != "" && !slices.Contains(files, path) {
			files = append(files, path)
		}
	}
	for _, dir := range filepath.SplitList(env(authorityDirs)) {
		if dir = strings.TrimSpace(dir); dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if len(files)+len(dirs) == 0 {
		return nil
	}
	var key strings.Builder
	for _, path := range append(slices.Clone(files), dirs...) {
		key.WriteString(path + "\x00")
	}
	held, ok := roots.Load(key.String())
	if ok && held.(authorities).settled && time.Since(held.(authorities).looked) < rootsLook {
		return held.(authorities).pool
	}
	versions, settled := certificateVersions(files, dirs)
	if ok && held.(authorities).settled && held.(authorities).versions == versions {
		roots.Store(key.String(), authorities{versions: versions, settled: true, pool: held.(authorities).pool, looked: time.Now()})
		return held.(authorities).pool
	}
	pool := system()
	for _, path := range files {
		trust(pool, path)
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			log.Warn().Str("folder", dir).Err(err).
				Msg("Failed to read configured certificate directory, skipping its authorities")
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				trust(pool, filepath.Join(dir, entry.Name()))
			}
		}
	}
	// Reuse the previous CertPool if the parsed certificates did not change so shared transports stay deduplicated.
	if ok && held.(authorities).pool.Equal(pool) {
		pool = held.(authorities).pool
	}
	roots.Store(key.String(), authorities{versions: versions, settled: settled, pool: pool, looked: time.Now()})
	return pool
}

// trust appends PEM certificates from path to pool, logging a warning if unreadable or empty.
func trust(pool *x509.CertPool, path string) {
	data, err := os.ReadFile(path)
	if err == nil && !pool.AppendCertsFromPEM(data) {
		err = fmt.Errorf("no PEM certificates found")
	}
	if err != nil {
		log.Warn().Str("file", path).Err(err).
			Msg("Failed to load configured certificate file, skipping its authorities")
	}
}

// system returns the system CertPool, or an empty pool if unavailable.
func system() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		return x509.NewCertPool()
	}
	return pool
}

// Pool returns a cloned CertPool from Roots(env), or the system pool if Roots returns nil.
func Pool(env Env) *x509.CertPool {
	if pool := Roots(env); pool != nil {
		return pool.Clone()
	}
	return system()
}

// route keys cached *http.Transport instances by proxy and CA configuration.
type route struct {
	http, https, direct string
	cgi                 bool
	roots               *x509.CertPool
}

// transports caches shared *http.Transport instances by route.
var transports sync.Map

// Transport returns a shared *http.Transport configured with env's proxy and CA roots.
func Transport(env Env) *http.Transport {
	settings := proxies(env)
	key := route{http: settings.HTTPProxy, https: settings.HTTPSProxy, direct: settings.NoProxy, cgi: settings.CGI, roots: Roots(env)}
	if shared, ok := transports.Load(key); ok {
		return shared.(*http.Transport)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Use Dialing so IPv4 preference applies dynamically to all connections.
	transport.DialContext = Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
	find := settings.ProxyFunc()
	transport.Proxy = func(req *http.Request) (*url.URL, error) { return find(req.URL) }
	transport.TLSClientConfig = &tls.Config{RootCAs: key.roots, MinVersion: tls.VersionTLS12}
	transport.HTTP2 = Lively()
	shared, _ := transports.LoadOrStore(key, transport)
	return shared.(*http.Transport)
}

// Lively returns an HTTP/2 config that pings idle connections after 30s and closes them after a 15s timeout.
func Lively() *http.HTTP2Config {
	return &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second}
}

// Client returns an *http.Client using Transport(env), the given timeout, and Redirect.
func Client(env Env, timeout time.Duration) *http.Client {
	return &http.Client{Transport: Transport(env), Timeout: timeout, CheckRedirect: Redirect}
}

// plain caches HTTP/1.1-only transports keyed by their base transport.
var plain sync.Map

// Plain returns a shared HTTP/1.1-only clone of base with ALPN disabled and at most two idle connections per host for 30s.
func Plain(base *http.Transport) *http.Transport {
	if shared, ok := plain.Load(base); ok {
		return shared.(*http.Transport)
	}
	out := base.Clone()
	one := new(http.Protocols)
	one.SetHTTP1(true)
	out.Protocols = one
	out.ForceAttemptHTTP2 = false
	out.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	settings := &tls.Config{MinVersion: tls.VersionTLS12}
	if out.TLSClientConfig != nil {
		settings = out.TLSClientConfig.Clone()
	}
	settings.NextProtos = nil
	out.TLSClientConfig = settings
	out.MaxIdleConnsPerHost = 2
	out.IdleConnTimeout = 30 * time.Second
	shared, _ := plain.LoadOrStore(base, out)
	return shared.(*http.Transport)
}

// PlainClient returns an *http.Client using Plain(Transport(env)), the given timeout, and Redirect.
func PlainClient(env Env, timeout time.Duration) *http.Client {
	return &http.Client{Transport: Plain(Transport(env)), Timeout: timeout, CheckRedirect: Redirect}
}
