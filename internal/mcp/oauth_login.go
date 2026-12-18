package mcp

import (
	"cmp"
	"context"
	"crypto/subtle"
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

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Callback ports reserved between provider initialization and listener startup. The map is made on the first reservation.
var (
	reservedMu sync.Mutex
	reserved   map[int]net.Listener
	// Reserved ports from oldest to newest, for evicting the oldest ephemeral reservation past reserveLimit.
	reservedOrder []int
	// CIMD ports claimed by this process for its lifetime.
	cimdTaken []int
)

// Most callback ports held at once. Only ephemeral reservations are evicted: losing a pinned CIMD port, the only ones the published
// document declares, in the middle of a sign-in would let another program take it.
const reserveLimit = 8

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
	if reserved == nil {
		reserved = map[int]net.Listener{}
	}
	reserved[port] = listener
	reservedOrder = append(slices.DeleteFunc(reservedOrder, func(held int) bool { return held == port }), port)
	for len(reserved) > reserveLimit {
		i := slices.IndexFunc(reservedOrder, func(held int) bool { return held != port && !slices.Contains(cimdPorts, held) })
		if i < 0 {
			break
		}
		stale := reservedOrder[i]
		reservedOrder = slices.Delete(reservedOrder, i, i+1)
		reserved[stale].Close()
		delete(reserved, stale)
	}
	return port, nil
}

// listen returns the reserved listener for host:port, or opens a new TCP listener.
func listen(host string, port int) (net.Listener, error) {
	reservedMu.Lock()
	listener := reserved[port]
	delete(reserved, port)
	reservedOrder = slices.DeleteFunc(reservedOrder, func(held int) bool { return held == port })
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
var skipWords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"skip": true, "cancel": true, "s": true, "n": true, "no": true, "q": true, "quit": true}
})

// ErrSkipped indicates the user canceled sign-in.
var ErrSkipped = errors.New("sign-in skipped")

// Callback is where the browser comes back after the user approves.
type Callback struct {
	// Redirect URI registered with the authorization server.
	Redirect string
	// Loopback port this machine listens on: the redirect's own port when it is a loopback URL, the configured port a proxy redirect
	// forwards to, or 0 when nothing listens here.
	Port int
	// State the authorization request carries, which a delivered callback must return.
	State string
}

// Login coordinates an interactive OAuth sign-in via browser callback or pasted redirect URL.
type Login struct {
	ready  chan struct{}
	back   chan url.Values
	ended  chan struct{}
	end    sync.Once
	mu     sync.Mutex
	link   string
	device struct{ link, code string }
	// Where the browser callback of the running authorization goes.
	at Callback
	// True when a client receives the browser callback and hands it over through Deliver, so no listener starts here.
	client bool
	// Terminal error, nil while running or on success.
	err error
}

// ByClient marks the redirect as received by the client, which delivers the callback through Deliver.
func (l *Login) ByClient() {
	l.mu.Lock()
	l.client = true
	l.mu.Unlock()
}

// ClientRedirect validates a redirect URI a client receives the browser callback on. Only a plain-http loopback URL with a port is
// accepted (RFC 8252); it is returned normalized, with /callback as the path when none is given.
func ClientRedirect(uri string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(uri))
	host := ""
	if err == nil {
		host = strings.ToLower(u.Hostname())
	}
	if err != nil || u.Scheme != "http" || (host != "127.0.0.1" && host != "localhost" && host != "::1") || u.Port() == "" || u.User != nil {
		return "", errors.New("The client redirect must be a loopback http URL such as http://127.0.0.1:<port>/callback.")
	}
	return "http://" + net.JoinHostPort(host, u.Port()) + cmp.Or(u.Path, "/callback"), nil
}

func NewLogin() *Login {
	return &Login{ready: make(chan struct{}), back: make(chan url.Values, 1), ended: make(chan struct{})}
}

// Authorize publishes the sign-in URL, listens on the callback's loopback port when there is one, and waits for the callback query.
// A second authorization in the same sign-in starts from a clean slate, so an answer to the first never completes it.
func (l *Login) Authorize(ctx context.Context, link string, back Callback) (url.Values, error) {
	l.mu.Lock()
	l.at = back
	l.mu.Unlock()
	select {
	case <-l.back:
	default:
	}
	stop, err := l.receive(back)
	if err != nil {
		return nil, err
	}
	defer stop()
	l.mu.Lock()
	l.link = link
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
	return l.at.Redirect
}

// Note explains how to finish the sign-in when icebath runs on a machine reached over SSH, or "" when the browser can reach the
// callback directly. A loopback redirect reaches only this machine, so the user pastes the address or forwards the port; a proxy redirect
// forwards to the listener here, so no tunnel is needed.
func (l *Login) Note() string {
	l.mu.Lock()
	at, client := l.at, l.client
	l.mu.Unlock()
	u, err := url.Parse(at.Redirect)
	if client || err != nil || at.Redirect == "" || !credentials.Remote() {
		return ""
	}
	if !httpx.Loopback(u.Hostname()) {
		if at.Port == 0 {
			return ""
		}
		return fmt.Sprintf("This session runs on a remote machine. After you authorize, the server redirects to %s, which forwards to the "+
			"listener on this machine, so no SSH tunnel is needed.", at.Redirect)
	}
	port := u.Port()
	return fmt.Sprintf("This session runs on a remote machine, so after you authorize, the browser cannot reach %s, which only this machine "+
		"receives. Paste the address the browser shows, or forward the port first with ssh -N -L %s:127.0.0.1:%s to this host and let the "+
		"redirect finish.", at.Redirect, port, port)
}

// matches reports whether a callback query answers the running authorization: it carries the state that authorization sent. Before
// Authorize publishes a link no answer can be this sign-in's, so every answer is refused.
func (l *Login) matches(values url.Values) bool {
	l.mu.Lock()
	state := l.at.State
	l.mu.Unlock()
	returned := values.Get("state")
	return state != "" && returned != "" && subtle.ConstantTimeCompare([]byte(returned), []byte(state)) == 1
}

// Deliver parses a pasted callback URL, query string, or skip keyword. An answer that belongs to another sign-in is refused and the
// sign-in keeps waiting.
func (l *Login) Deliver(pasted string) error {
	pasted = strings.TrimSpace(pasted)
	if skipWords()[strings.ToLower(pasted)] {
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
	if !l.matches(values) {
		return errors.New("This address belongs to a different sign-in. Paste the address the browser shows after you approve this one.")
	}
	select {
	case l.back <- values:
		return nil
	default:
		return errors.New("This sign-in already received the answer from the browser.")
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

// receive starts the loopback HTTP listener for the callback: on the redirect's own host and port when it is a loopback URL, or on
// 127.0.0.1 at the port a proxy redirect forwards to. It returns a no-op when a client receives the callback or nothing listens here.
func (l *Login) receive(back Callback) (func(), error) {
	l.mu.Lock()
	client := l.client
	l.mu.Unlock()
	if client || back.Port == 0 {
		return func() {}, nil
	}
	host := "127.0.0.1"
	if u, err := url.Parse(back.Redirect); err == nil && u.Scheme == "http" && httpx.Loopback(u.Hostname()) {
		host = u.Hostname()
	}
	listener, err := listen(host, back.Port)
	if err != nil {
		return nil, fmt.Errorf("The sign-in callback port %d is already in use. Close any other sign-in in progress, or set a free Port "+
			"under Advanced > Sign-in in /mcp, then try again.", back.Port)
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
		if !l.matches(query) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, callbackPage, "<h2>Sign-in not finished</h2><p>This answer belongs to a different sign-in. Approve the sign-in icebath "+
				"showed last, or start it again.</p>")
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
