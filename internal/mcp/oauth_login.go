package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Callback ports reserved between provider initialization and listener startup.
var (
	reservedMu sync.Mutex
	reserved   = map[int]net.Listener{}
	// CIMD ports claimed by this process for its lifetime.
	cimdTaken []int
)

// Reserve binds a loopback port (or an ephemeral port if port is 0) until listen claims it.
func Reserve(port int) (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return 0, err
	}
	port = listener.Addr().(*net.TCPAddr).Port
	reservedMu.Lock()
	defer reservedMu.Unlock()
	if old := reserved[port]; old != nil {
		old.Close()
	}
	reserved[port] = listener
	return port, nil
}

// listen returns the reserved listener for host:port, or opens a new TCP listener.
func listen(host string, port int) (net.Listener, error) {
	reservedMu.Lock()
	listener := reserved[port]
	delete(reserved, port)
	reservedMu.Unlock()
	if listener != nil && (host == "127.0.0.1" || host == "localhost") {
		return listener, nil
	}
	if listener != nil {
		listener.Close()
	}
	return net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

// cimdPort returns an available declared CIMD port, or reuses a previously claimed one.
func cimdPort() (int, bool) {
	reservedMu.Lock()
	taken := append([]int(nil), cimdTaken...)
	reservedMu.Unlock()
	for _, port := range cimdPorts {
		if slices.Contains(taken, port) {
			continue
		}
		if _, err := Reserve(port); err == nil {
			reservedMu.Lock()
			cimdTaken = append(cimdTaken, port)
			reservedMu.Unlock()
			return port, true
		}
	}
	if len(taken) > 0 {
		return taken[0], true
	}
	return 0, false
}

// Inputs treated as canceling interactive sign-in.
var skipWords = map[string]bool{"skip": true, "cancel": true, "s": true, "n": true, "no": true, "q": true, "quit": true}

// ErrSkipped indicates the user canceled sign-in.
var ErrSkipped = errors.New("sign-in skipped")

// Login coordinates an interactive OAuth sign-in via browser callback or pasted redirect URL.
type Login struct {
	ready  chan struct{}
	back   chan url.Values
	ended  chan struct{}
	end    sync.Once
	mu     sync.Mutex
	link   string
	device struct{ link, code string }
	// Redirect URI for the browser callback.
	redirect string
	// Terminal error, nil while running or on success.
	err error
}

func NewLogin() *Login {
	return &Login{ready: make(chan struct{}), back: make(chan url.Values, 1), ended: make(chan struct{})}
}

// Authorize publishes the sign-in URL, listens on redirect if loopback, and waits for the callback query.
func (l *Login) Authorize(ctx context.Context, link, redirect string) (url.Values, error) {
	stop, err := l.receive(redirect)
	if err != nil {
		return nil, err
	}
	defer stop()
	l.mu.Lock()
	l.link, l.redirect = link, redirect
	l.mu.Unlock()
	l.publish()
	select {
	case query := <-l.back:
		return query, nil
	case <-l.ended:
		l.mu.Lock()
		defer l.mu.Unlock()
		return nil, cmp.Or(l.err, ErrSkipped)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ShowDevice publishes the device-code verification URL and user code.
func (l *Login) ShowDevice(link, code string) {
	l.mu.Lock()
	l.device.link, l.device.code = link, code
	l.mu.Unlock()
	l.publish()
}

func (l *Login) publish() {
	select {
	case <-l.ready:
	default:
		close(l.ready)
	}
}

// Link waits for and returns the authorization URL (or device verification URL and code).
func (l *Login) Link(ctx context.Context) (link, code string, err error) {
	select {
	case <-l.ready:
	case <-l.ended:
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.device.link != "" {
		return l.device.link, l.device.code, nil
	}
	if l.link == "" {
		return "", "", cmp.Or(l.err, errors.New("sign-in ended before receiving an authorization URL"))
	}
	return l.link, "", nil
}

// Redirect returns the configured redirect URI, or "" before Authorize runs.
func (l *Login) Redirect() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.redirect
}

// Deliver parses a pasted callback URL, query string, or skip keyword.
func (l *Login) Deliver(pasted string) error {
	pasted = strings.TrimSpace(pasted)
	if skipWords[strings.ToLower(pasted)] {
		l.Fail(ErrSkipped)
		return nil
	}
	query := pasted
	if _, after, found := strings.Cut(pasted, "?"); found {
		query = after
	}
	values, err := url.ParseQuery(strings.TrimPrefix(query, "?"))
	if err != nil || values.Get("code") == "" && values.Get("error") == "" {
		return errors.New("Pasted URL contains neither a code nor an error. Copy the full URL from the browser's address bar.")
	}
	select {
	case l.back <- values:
		return nil
	default:
		return errors.New("sign-in already received a response")
	}
}

// Fail terminates the sign-in with err, preserving the first error.
func (l *Login) Fail(err error) {
	l.end.Do(func() {
		l.mu.Lock()
		l.err = err
		l.mu.Unlock()
		close(l.ended)
	})
}

// Ended returns a channel closed when the sign-in is aborted or fails.
func (l *Login) Ended() <-chan struct{} { return l.ended }

const callbackPage = `<html><head><meta charset="utf-8"><title>icebath</title></head><body>%s</body></html>`

// receive starts a loopback HTTP listener for redirect, or returns a no-op for non-loopback URIs.
func (l *Login) receive(redirect string) (func(), error) {
	u, err := url.Parse(redirect)
	if err != nil || u.Scheme != "http" || u.Port() == "" || !httpx.Loopback(u.Hostname()) {
		return func() {}, nil
	}
	port, _ := strconv.Atoi(u.Port())
	listener, err := listen(u.Hostname(), port)
	if err != nil {
		return nil, fmt.Errorf("failed to listen for browser callback on %s: %w", u.Host, err)
	}
	taken := false
	var mu sync.Mutex
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		query := r.URL.Query()
		code, failure := query.Get("code"), query.Get("error")
		if code == "" && failure == "" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, callbackPage, "<h2>Not found</h2>")
			return
		}
		mu.Lock()
		first := !taken
		taken = true
		mu.Unlock()
		switch {
		case !first:
			fmt.Fprintf(w, callbackPage, "<h2>You are already signed in</h2><p>You can close this tab and go back to icebath.</p>")
			return
		case code != "":
			fmt.Fprintf(w, callbackPage, "<h2>You are signed in</h2><p>You can close this tab and go back to icebath.</p>")
		default:
			fmt.Fprintf(w, callbackPage, "<h2>Sign-in failed</h2><p>Server error: "+html.EscapeString(failure)+"</p>")
		}
		select {
		case l.back <- query:
		default:
		}
	})}
	go server.Serve(listener)
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		server.Shutdown(ctx)
		cancel()
	}, nil
}
