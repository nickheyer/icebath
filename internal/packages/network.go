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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// userAgent is the agent that every asset host accepts
const userAgent = "Mozilla/5.0 (X11; Linux x86_64) icebath-pm/1.0"

// networkAttempts is how many times a request may fail with no progress before it gives up
const networkAttempts = 4

// fetchers maps each environment's shared transport to the fetch transport cloned from it, so every environment reuses its connections
var fetchers sync.Map

// client returns the HTTP client for every fetch in the environment: its proxy and authorities, one HTTP/1.1 connection per range, no
// transparent decompression, and the redirect checks in redirected. A nil environment gives a direct connection and the system
// authorities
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

// redirected allows a redirect to an https address, and a redirect from a plain http address on this machine to another one. Then
// httpx.Redirect applies the credential rule, so a source's own headers, every credential and the Referer stay with the first address's
// origin, and the chain stops after 10 redirects. The refusal shows the target without its user info, query and fragment, so it never
// repeats a credential that the address carries
func redirected(req *http.Request, via []*http.Request) error {
	next := req.URL.String()
	if !strings.HasPrefix(next, "https://") && !(loopback(via[len(via)-1].URL.String()) && loopback(next)) {
		shown := url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host, Path: req.URL.Path, RawPath: req.URL.RawPath}
		return &DownloadError{Kind: Failed, Message: "The server tried to send icebath to " + shown.String() + ", which is not an https address."}
	}
	return httpx.Redirect(req, via)
}

// Plain http on this machine, the one place http is allowed
func loopback(u string) bool {
	for _, prefix := range []string{"http://127.0.0.1:", "http://localhost:", "http://[::1]:"} {
		if strings.HasPrefix(u, prefix) {
			return true
		}
	}
	return false
}

// HTTPError is an answer with a status outside 2xx
type HTTPError struct {
	Code   int
	Reason string
	Header http.Header
	URL    string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("The server answered %d %s.", e.Code, e.Reason)
}

// Body that ended before the bytes it declared
type shortRead struct{ expected int64 }

func (e *shortRead) Error() string {
	return fmt.Sprintf("the download ended %s short", strs.Size(float64(e.expected)))
}

// stalled reports a body that stopped sending bytes for longer than its timeout
type stalled struct{}

func (stalled) Error() string   { return "no data came for too long" }
func (stalled) Timeout() bool   { return true }
func (stalled) Temporary() bool { return true }

// watched wraps a body, and each read renews its stall timer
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

// Opens an address in the environment with the package manager's headers, cancelled when no byte comes within the timeout. Anything but
// 2xx fails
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

// Whether a failure is a network condition worth trying again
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

// A certificate or handshake failure, which trying again never heals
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

// Why a 403 or 429 came from a CDN's firewall rather than the server, empty otherwise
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
	return fmt.Sprintf("The %s firewall in front of %s refused this network. Nothing is wrong with your install, so try again from another network.", cdn, who)
}

// backoff returns the wait before the next attempt, doubling with each attempt, or the server's Retry-After when that is longer
func backoff(err error, attempt int) time.Duration {
	delay := math.Pow(2, float64(attempt))
	if he, ok := errors.AsType[*HTTPError](err); ok && he.Header != nil {
		if wait, ok := httpx.RetryAfter(he.Header.Get("Retry-After")); ok {
			delay = math.Max(delay, wait.Seconds())
		}
	}
	return time.Duration(delay * float64(time.Second))
}

// How a retried request waits and learns of progress
type retrying struct {
	// Bytes kept so far: progress gives the request a fresh budget of tries
	progress func() int64
	// A pinned mirror can take over, so a long server backoff is not waited out
	mirror bool
}

// Runs an idempotent request again on transient failures, waiting longer each time, kept bytes renewing its tries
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
