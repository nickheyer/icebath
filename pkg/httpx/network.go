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

// Env looks up a variable in the request environment, and returns an empty string when the variable is not set. A profile passes its own
// lookup, which reads the profile settings, so its requests use its own proxy and certificate authorities and never those that another
// profile in this process uses
type Env func(name string) string

// first returns the trimmed value for the first variable in names that the environment sets. It returns an empty string when every
// variable in names is unset or blank
func (env Env) first(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(env(name)); value != "" {
			return value
		}
	}
	return ""
}

// proxyNames lists the variables that set a proxy: the https and http proxy variables, upper case before lower case like Go reads them,
// then the proxy variables for every scheme
var proxyNames = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"}

// proxies returns the proxy settings that the environment sets. ALL_PROXY sets the proxy for each scheme without its own proxy variable.
// Under CGI, http requests go direct, because HTTP_PROXY there is a header that a client sent
func proxies(env Env) *httpproxy.Config {
	all := env.first("ALL_PROXY", "all_proxy")
	return &httpproxy.Config{
		HTTPProxy:  cmp.Or(env.first("HTTP_PROXY", "http_proxy"), all),
		HTTPSProxy: cmp.Or(env.first("HTTPS_PROXY", "https_proxy"), all),
		NoProxy:    env.first("NO_PROXY", "no_proxy"),
		CGI:        env("REQUEST_METHOD") != "",
	}
}

// Proxy returns the proxy for each request from the environment settings, and reaches the hosts in NO_PROXY and this machine directly. A
// transport for the environment requests takes it in place of http.ProxyFromEnvironment, which reads the process variables
func Proxy(env Env) func(*http.Request) (*url.URL, error) {
	find := proxies(env).ProxyFunc()
	return func(req *http.Request) (*url.URL, error) { return find(req.URL) }
}

// Proxied reports whether the environment sets a proxy. A proxy resolves host names itself
func Proxied(env Env) bool {
	return env.first(proxyNames...) != ""
}

// authorityFiles lists the variables that set PEM certificate files for authorities to trust beyond the system authorities. Go, OpenSSL,
// the Python requests library, curl and Node read these variables
var authorityFiles = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

// authorityDirs is the variable that lists PEM certificate folders for authorities to trust beyond the system authorities
const authorityDirs = "SSL_CERT_DIR"

// roots caches the authorities that each set of certificate files and folders gave at the last read, keyed by their paths
var roots sync.Map

// authorities is one cached read for a set of certificate files and folders: the file versions at that read, whether every file was
// settled (fsx.Settled) then, the pool, and the time of the last look. A settled read keeps serving its pool while the versions stay the
// same
type authorities struct {
	versions string
	settled  bool
	pool     *x509.CertPool
	looked   time.Time
}

// rootsLook is how long a cached pool serves before Roots checks the certificate files again, so a folder with hundreds of certificates
// is not scanned for every new client
const rootsLook = time.Second

// certificateVersions returns a text that lists the version for each certificate file, each folder and every file in each folder, so
// Roots reads a certificate again after it is rewritten in place, which leaves the folder time unchanged. It also reports whether every
// version was settled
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

// Roots returns the authorities that a TLS client trusts in the environment: the system authorities plus the certificates in the files
// and folders that the environment variables set. It returns nil when no variable sets a file or folder, so the client uses the system
// authorities. Roots logs each file it cannot read and skips that file. Every request for the same files shares one pool while no file
// changes, so a caller that adds its own certificates takes Pool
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
				Msg("A folder of certificates the environment names could not be read, so its authorities are not trusted")
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				trust(pool, filepath.Join(dir, entry.Name()))
			}
		}
	}
	// The same authorities read again keep the pool they had, so the transports keyed by it stay shared
	if ok && held.(authorities).pool.Equal(pool) {
		pool = held.(authorities).pool
	}
	roots.Store(key.String(), authorities{versions: versions, settled: settled, pool: pool, looked: time.Now()})
	return pool
}

// trust adds the certificates in the PEM file at path to the pool, and logs a warning when the file cannot be read or has no PEM
// certificate
func trust(pool *x509.CertPool, path string) {
	data, err := os.ReadFile(path)
	if err == nil && !pool.AppendCertsFromPEM(data) {
		err = fmt.Errorf("it has no PEM certificate")
	}
	if err != nil {
		log.Warn().Str("file", path).Err(err).
			Msg("A file of certificates the environment names could not be used, so its authorities are not trusted")
	}
}

// system returns the system authorities, or an empty pool when icebath cannot read the system pool
func system() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		return x509.NewCertPool()
	}
	return pool
}

// Pool returns a copy of the authorities that the environment trusts, for a caller that adds its own certificates such as a provider
// certificate. The copy comes from Roots, or from the system authorities when Roots is nil
func Pool(env Env) *x509.CertPool {
	if pool := Roots(env); pool != nil {
		return pool.Clone()
	}
	return system()
}

// route has the settings that make the transports for two environments differ
type route struct {
	http, https, direct string
	cgi                 bool
	roots               *x509.CertPool
}

// transports caches the shared transports by route
var transports sync.Map

// Transport returns the transport for requests in the environment: a clone of the Go default transport with the environment proxy and
// authorities. Every environment with the same settings shares one transport, so connections are reused. A caller that changes the
// transport takes a Clone
func Transport(env Env) *http.Transport {
	settings := proxies(env)
	key := route{http: settings.HTTPProxy, https: settings.HTTPSProxy, direct: settings.NoProxy, cgi: settings.CGI, roots: Roots(env)}
	if shared, ok := transports.Load(key); ok {
		return shared.(*http.Transport)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The transport dials through Dialing like every icebath connection, so IPv4 goes first while the process prefers IPv4
	transport.DialContext = Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
	find := settings.ProxyFunc()
	transport.Proxy = func(req *http.Request) (*url.URL, error) { return find(req.URL) }
	transport.TLSClientConfig = &tls.Config{RootCAs: key.roots, MinVersion: tls.VersionTLS12}
	transport.HTTP2 = Lively()
	shared, _ := transports.LoadOrStore(key, transport)
	return shared.(*http.Transport)
}

// Lively returns the HTTP/2 settings of a transport whose connections are pinged once quiet for 30 seconds and dropped when the ping has
// no answer in 15, so a connection that died without a word, such as after the computer slept or the network changed, holds no request
// until TCP gives up. A live server answers within the round trip, so no healthy connection is dropped
func Lively() *http.HTTP2Config {
	return &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second}
}

// Client returns an HTTP client for requests in the environment on the shared Transport. A request fails after the timeout, and a zero
// timeout lets a request run without a time limit. The client follows redirects with Redirect, so a credential never leaves the first
// address's origin. A caller that sets its own CheckRedirect afterwards replaces Redirect
func Client(env Env, timeout time.Duration) *http.Client {
	return &http.Client{Transport: Transport(env), Timeout: timeout, CheckRedirect: Redirect}
}

// plain caches the transports that Plain made, keyed by their base transport
var plain sync.Map

// Plain returns a clone of the base transport that sends requests the way an HTTP/1.1-only client does: no HTTP/2, no ALPN protocol
// offered in the TLS handshake, and two idle connections kept for each host for 30 seconds, like the Antigravity hub. Plain makes one
// clone for each base transport and shares it, and leaves the base transport unchanged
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

// PlainClient returns a client like Client over the environment's Plain transport, with the same timeout and the same Redirect rule
func PlainClient(env Env, timeout time.Duration) *http.Client {
	return &http.Client{Transport: Plain(Transport(env)), Timeout: timeout, CheckRedirect: Redirect}
}
