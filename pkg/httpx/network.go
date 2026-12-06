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

// Variable of the environment a request is made in, empty when it is not set: a profile's, such as the settings of the profile read it,
// so the proxy and the authorities of its requests are its own and never those of another profile this process serves
type Env func(name string) string

// First of the variables the environment sets, in the order named
func (env Env) first(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(env(name)); value != "" {
			return value
		}
	}
	return ""
}

// Variables that name a proxy: of https and http requests, upper case before lower as Go reads them, then the one of every scheme
var proxyNames = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"}

// Proxy settings of the environment: ALL_PROXY standing in for the proxy of a scheme it leaves unset, and none for http under CGI, where
// HTTP_PROXY is a header a client sent
func proxies(env Env) *httpproxy.Config {
	all := env.first("ALL_PROXY", "all_proxy")
	return &httpproxy.Config{
		HTTPProxy:  cmp.Or(env.first("HTTP_PROXY", "http_proxy"), all),
		HTTPSProxy: cmp.Or(env.first("HTTPS_PROXY", "https_proxy"), all),
		NoProxy:    env.first("NO_PROXY", "no_proxy"),
		CGI:        env("REQUEST_METHOD") != "",
	}
}

// Proxy of each request as the environment says, the hosts NO_PROXY names and this machine reached directly: what a transport of the
// environment's requests is given in place of http.ProxyFromEnvironment, which reads this process's variables
func Proxy(env Env) func(*http.Request) (*url.URL, error) {
	find := proxies(env).ProxyFunc()
	return func(req *http.Request) (*url.URL, error) { return find(req.URL) }
}

// Whether the environment sets a proxy, which then resolves the names of the hosts itself
func Proxied(env Env) bool {
	return env.first(proxyNames...) != ""
}

// Variables naming files of PEM certificates of authorities to trust beyond the system's, as Go, OpenSSL, Python's requests, curl and
// Node read them
var authorityFiles = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

// Variable naming folders of PEM certificates of authorities to trust beyond the system's
const authorityDirs = "SSL_CERT_DIR"

// Authorities read for each set of files and folders of certificates, by their paths, as they were when last read
var roots sync.Map

// Authorities read for one set of files and folders of certificates, the versions of every file they were read from, whether every one
// was settled then (fsx.Settled), so the pool serves while they stay, and when they were last looked at
type authorities struct {
	versions string
	settled  bool
	pool     *x509.CertPool
	looked   time.Time
}

// How long a pool serves before the files of certificates are looked at again, so a folder of hundreds of them is not looked through for
// every client made
const rootsLook = time.Second

// Versions of the files of certificates and of each folder and every file in it, so a certificate rewritten in place in a folder, which
// moves no time of the folder, is read again. And whether every one was settled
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

// Authorities a TLS client trusts in the environment: the system's with those of the files and folders its variables name, nil when they
// name none, which leaves the system's. A file that can't be read is said in the log and left out. The pool is shared by every request
// of the same files while none of them changes: a caller that adds its own takes Pool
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

// Adds the certificates of the PEM file to the pool, saying in the log when it holds none that can be read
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

// Authorities of this system, none when it has no pool icebath can read
func system() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		return x509.NewCertPool()
	}
	return pool
}

// Pool of the authorities the environment trusts that a caller adds its own to, such as the certificate a provider's settings name: a
// copy of Roots, otherwise of the system's
func Pool(env Env) *x509.CertPool {
	if pool := Roots(env); pool != nil {
		return pool.Clone()
	}
	return system()
}

// What makes two environments' transports differ
type route struct {
	http, https, direct string
	cgi                 bool
	roots               *x509.CertPool
}

// Transports by what makes them differ
var transports sync.Map

// Transport of requests made in the environment: Go's default one with the environment's proxy and authorities, shared by every
// environment that sets the same, so connections are reused. A caller that changes it takes a Clone
func Transport(env Env) *http.Transport {
	settings := proxies(env)
	key := route{http: settings.HTTPProxy, https: settings.HTTPSProxy, direct: settings.NoProxy, cgi: settings.CGI, roots: Roots(env)}
	if shared, ok := transports.Load(key); ok {
		return shared.(*http.Transport)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Its connections dial as every connection of icebath does, IPv4 first while the process prefers it
	transport.DialContext = Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
	find := settings.ProxyFunc()
	transport.Proxy = func(req *http.Request) (*url.URL, error) { return find(req.URL) }
	transport.TLSClientConfig = &tls.Config{RootCAs: key.roots, MinVersion: tls.VersionTLS12}
	shared, _ := transports.LoadOrStore(key, transport)
	return shared.(*http.Transport)
}

// HTTP client of requests made in the environment on the Transport they share, a request given up after the timeout, never for none
func Client(env Env, timeout time.Duration) *http.Client {
	return &http.Client{Transport: Transport(env), Timeout: timeout}
}

// Transports Plain made, by the one each was made from
var plain sync.Map

// Plain is the transport as a client that speaks HTTP/1.1 alone sends: no HTTP/2, no ALPN offered in its TLS handshake, two idle
// connections kept for each host for 30 seconds, as Antigravity's hub keeps them. One is made for each transport and shared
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

// PlainClient is Client over the Plain transport of the environment
func PlainClient(env Env, timeout time.Duration) *http.Client {
	return &http.Client{Transport: Plain(Transport(env)), Timeout: timeout}
}
