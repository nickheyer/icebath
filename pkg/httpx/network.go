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

// Authorities read for files and folders of certificates as they last were, by their paths and versions
var roots sync.Map

// Authorities a TLS client trusts in the environment: the system's with those of the files and folders its variables name, nil when they
// name none, which leaves the system's. A file that can't be read is said in the log and left out. The pool is shared by every request
// of the same files: a caller that adds its own takes Pool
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
		if info, err := os.Stat(path); err == nil {
			fmt.Fprintf(&key, "%d.%d\x00", info.ModTime().UnixNano(), info.Size())
		}
	}
	if pool, ok := roots.Load(key.String()); ok {
		return pool.(*x509.CertPool)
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
	shared, _ := roots.LoadOrStore(key.String(), pool)
	return shared.(*x509.CertPool)
}

// Adds the certificates of the PEM file to the pool, saying in the log when it holds none that can be read
func trust(pool *x509.CertPool, path string) {
	data, err := os.ReadFile(path)
	if err == nil && !pool.AppendCertsFromPEM(data) {
		err = fmt.Errorf("it holds no PEM certificate")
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
// copy of Roots, else of the system's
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
