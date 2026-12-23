package packages

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default User-Agent header sent on asset requests.
const userAgent = "Mozilla/5.0 (X11; Linux x86_64) icebath-pm/1.0"

// Maximum consecutive failed requests without progress before aborting.
const networkAttempts = 4

// Caches customized HTTP transports keyed by the shared transport from httpx.Transport.
var fetchers sync.Map

// client returns an HTTP client configured for HTTP/1.1 downloads without transparent compression and with redirect validation.
func client(env httpx.Env) *http.Client {
	if env == nil {
		env = func(string) string { return "" }
	}
	shared := httpx.Transport(env)
	transport, ok := fetchers.Load(shared)
	if !ok {
		own := shared.Clone()
		own.DialContext = httpx.Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
		own.DisableCompression = true
		own.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		own.TLSClientConfig.NextProtos = []string{"http/1.1"}
		own.MaxIdleConnsPerHost = 2 * connections
		own.IdleConnTimeout = 90 * time.Second
		transport, _ = fetchers.LoadOrStore(shared, own)
	}
	return &http.Client{Transport: transport.(*http.Transport), CheckRedirect: redirected}
}

// redirected keeps the transport rule across redirects and delegates credential/Referer stripping to httpx.Redirect. An HTTPS hop
// never lands on plain HTTP. A request already on plain HTTP (a loopback server, or a plain-HTTP registry or mirror the source allows)
// may be redirected over plain HTTP only to the same host, as registries such as Nexus and Artifactory do to normalize paths or reach
// a blob port. Another plain-HTTP host is refused, so an injected redirect cannot aim the request at other LAN or loopback services.
// A refused redirect lets the next source serve the file, and the pinned digest still decides the bytes.
func redirected(req *http.Request, via []*http.Request) error {
	next := req.URL.String()
	previous := via[len(via)-1].URL
	sameHost := previous.Scheme == "http" && req.URL.Scheme == "http" && strings.EqualFold(previous.Hostname(), req.URL.Hostname())
	if !strings.HasPrefix(next, "https://") && !(loopback(previous.String()) && loopback(next)) && !sameHost {
		shown := url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host, Path: req.URL.Path, RawPath: req.URL.RawPath}
		from := url.URL{Scheme: previous.Scheme, Host: previous.Host, Path: previous.Path, RawPath: previous.RawPath}
		return &DownloadError{Kind: Unreachable, Message: "Server redirected to non-HTTPS URL: " + shown.String(), URL: from.String(), Fallback: true}
	}
	return httpx.Redirect(req, via)
}

// loopbackHosts are the host names a plain-HTTP loopback URL may name.
var loopbackHosts = []string{"127.0.0.1", "localhost", "::1"}

// loopback reports whether u is a plain HTTP URL whose host is this machine. The URL is parsed rather than prefix-matched, because
// http://127.0.0.1:@evil.example/ names evil.example as its host.
func loopback(u string) bool {
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || strings.Contains(parsed.Host, "@") {
		return false
	}
	return slices.Contains(loopbackHosts, strings.ToLower(parsed.Hostname()))
}

// HTTPError represents a non-2xx HTTP status response.
type HTTPError struct {
	Code   int
	Reason string
	Header http.Header
	URL    string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("server returned %d %s", e.Code, e.Reason)
}

// shortRead reports an HTTP body that ended before its expected byte count.
type shortRead struct{ expected int64 }

func (e *shortRead) Error() string {
	return fmt.Sprintf("download truncated (%s short)", strs.Size(float64(e.expected)))
}

// stalled indicates a response body timed out with no data received.
type stalled struct{}

func (stalled) Error() string   { return "transfer stalled (no data received before timeout)" }
func (stalled) Timeout() bool   { return true }
func (stalled) Temporary() bool { return true }

// watched wraps a response body to reset a stall deadline on every read.
type watched struct {
	io.ReadCloser
	timer   *time.Timer
	timeout time.Duration
	fired   *atomic.Bool
	cancel  context.CancelFunc
}

func (b *watched) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && b.fired.Load() {
		return n, stalled{}
	}
	b.timer.Reset(b.timeout)
	return n, err
}

func (b *watched) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// open performs an HTTP GET request with stall detection and returns an error for non-2xx responses.
func open(ctx context.Context, env httpx.Env, rawURL string, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Encoding", "identity")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	fired := new(atomic.Bool)
	timer := time.AfterFunc(timeout, func() { fired.Store(true); cancel() })
	resp, err := client(env).Do(req)
	if err != nil {
		timer.Stop()
		cancel()
		if de, ok := errors.AsType[*DownloadError](err); ok {
			return nil, de
		}
		if fired.Load() {
			return nil, &url.Error{Op: "Get", URL: rawURL, Err: stalled{}}
		}
		return nil, err
	}
	timer.Reset(timeout)
	resp.Body = &watched{ReadCloser: resp.Body, timer: timer, timeout: timeout, fired: fired, cancel: cancel}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		reason := http.StatusText(resp.StatusCode)
		if _, text, ok := strings.Cut(resp.Status, " "); ok && text != "" {
			reason = text
		}
		return nil, &HTTPError{Code: resp.StatusCode, Reason: reason, Header: resp.Header, URL: rawURL}
	}
	return resp, nil
}

// transient reports whether err is a retryable network or HTTP condition.
func transient(err error) bool {
	if he, ok := errors.AsType[*HTTPError](err); ok {
		switch he.Code {
		case 408, 429, 500, 502, 503, 504:
			return true
		}
		return false
	}
	if tlsFailure(err) {
		return false
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return dns.IsTemporary || dns.IsTimeout
	}
	if _, ok := errors.AsType[*shortRead](err); ok {
		return true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return true
	}
	for _, errno := range []syscall.Errno{syscall.ECONNABORTED, syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ENETDOWN, syscall.ENETRESET,
		syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EPIPE, syscall.ETIMEDOUT} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// tlsFailure reports whether err is a non-retryable TLS certificate or handshake error.
func tlsFailure(err error) bool {
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var verification *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	return errors.As(err, &unknown) || errors.As(err, &hostname) || errors.As(err, &invalid) || errors.As(err, &verification) ||
		errors.As(err, &record) || errors.As(err, &alert)
}

// edgeBlock returns an explanatory message if a 403 or 429 response came from a CDN WAF.
func edgeBlock(err error) string {
	he, ok := errors.AsType[*HTTPError](err)
	if !ok || (he.Code != 403 && he.Code != 429) || he.Header == nil {
		return ""
	}
	cdn := ""
	switch {
	case he.Header.Get("x-vercel-mitigated") != "":
		cdn = "Vercel"
	case he.Header.Get("cf-mitigated") != "":
		cdn = "Cloudflare"
	default:
		return ""
	}
	who := "the server"
	if u, err := url.Parse(he.URL); err == nil && u.Hostname() != "" {
		who = strings.ToLower(u.Hostname())
	}
	return fmt.Sprintf("Blocked by %s firewall in front of %s. This is a network restriction rather than an install issue, so try another "+
		"network.", cdn, who)
}

// backoff computes exponential retry delay, respecting Retry-After headers when longer.
func backoff(err error, attempt int) time.Duration {
	delay := time.Duration(math.Pow(2, float64(attempt)) * float64(time.Second))
	if he, ok := errors.AsType[*HTTPError](err); ok && he.Header != nil {
		if wait, ok := httpx.RetryAfter(he.Header.Get("Retry-After")); ok {
			delay = max(delay, wait)
		}
	}
	return delay
}

// retrying configures retry backoff and progress tracking.
type retrying struct {
	// Callback returning durable bytes saved. An increase resets the retry counter.
	progress func() int64
	// True when fallback mirrors exist, capping long backoff waits.
	mirror bool
}

// retry executes operation with exponential backoff on transient failures.
func retry[T any](ctx context.Context, operation func() (T, error), opts retrying) (T, error) {
	failures, attempt := 0, 0
	var saved int64
	if opts.progress != nil {
		saved = opts.progress()
	}
	for {
		value, err := operation()
		if err == nil || !transient(err) || ctx.Err() != nil {
			return value, err
		}
		if current := saved; opts.progress != nil && opts.progress() > current {
			failures, attempt, saved = 0, 0, opts.progress()
		} else {
			failures++
		}
		if failures >= networkAttempts {
			return value, err
		}
		delay := backoff(err, attempt)
		limit := 30 * time.Second
		if opts.progress != nil && !opts.mirror {
			limit = 300 * time.Second
		}
		if opts.progress == nil {
			delay = min(delay, limit)
		} else if delay > limit {
			return value, err
		}
		attempt++
		log.Warn().Msgf("network request failed (%s), retrying in %gs (%d/%d failures without progress)", err, delay.Seconds(), failures,
			networkAttempts)
		select {
		case <-ctx.Done():
			return value, err
		case <-time.After(delay):
		}
	}
}
