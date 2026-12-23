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

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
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
	// waiting is true while an authorization waits for its answer, and answered once the browser's return or a pasted address gave it
	// one. An answer is taken only while waiting and not answered, under mu, and put on back before mu is let go, so a paste is told
	// whether it was used: never accepted after the wait ended or after another answer was taken, which nobody would read.
	waiting, answered bool
	// refusal is the server's error the answer taken carries, empty for a code, so a browser that comes back afterwards is shown what the
	// authorization goes on with.
	refusal string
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
	stop, err := l.receive(back)
	if err != nil {
		return nil, err
	}
	defer stop()
	// The authorization waits for its answer once it listens for it. Every way out ends the wait, before the listener closes, and drops
	// an answer taken that the authorization did not receive, so back is empty for the next one.
	l.mu.Lock()
	l.at, l.link = back, link
	l.waiting, l.answered = true, false
	l.mu.Unlock()
	defer l.settle(false)
	l.publish()
	select {
	case query := <-l.back:
		return query, nil
	case <-l.ended:
	case <-ctx.Done():
		// An answer taken as the wait ran out is the authorization's answer, so the sign-in goes on with it rather than time out after
		// the paste or the browser was told it was taken. A sign-in that ended, which stops its wait too, and a wait cancelled, as when
		// the manager closes, go on with nothing (the deferred settle drops an answer taken meanwhile).
		select {
		case <-l.ended:
		default:
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				if query, ok := l.settle(true); ok {
					return query, nil
				}
			}
			return nil, ctx.Err()
		}
	}
	// The sign-in ended: it goes on with nothing, not even an answer taken as it ended (the deferred settle drops it), so a paste or the
	// browser's return that comes afterwards is told it stopped waiting.
	l.mu.Lock()
	defer l.mu.Unlock()
	return nil, cmp.Or(l.err, ErrSkipped)
}

// settle ends the running authorization's wait: no answer is taken after it. An answer taken before it, which the wait has not received,
// is handed back with use, as the wait runs out; without, as the sign-in ends, it is dropped and the authorization has no answer, so a
// paste or the browser's return that comes afterwards is told it stopped waiting, never that it has its answer.
func (l *Login) settle(use bool) (url.Values, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waiting = false
	select {
	case query := <-l.back:
		if use {
			return query, true
		}
		l.answered = false
	default:
	}
	return nil, false
}

// take hands query to the running authorization when it waits for an answer and has none. It says why it did not: the authorization
// already has its answer, or it is not waiting. l.mu is held.
func (l *Login) take(query url.Values) error {
	switch {
	case l.answered:
		return errAnswered
	case !l.waiting:
		return errStopped
	}
	l.answered, l.refusal = true, query.Get("error")
	l.back <- query
	return nil
}

// Why an answer that matches the running authorization was not taken.
var (
	errAnswered = errors.New("This sign-in already has the address the browser came back to, so this pasted address was not used.")
	errStopped  = errors.New("This sign-in is no longer waiting for the browser, so the pasted address was not used.")
)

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
// Authorize publishes a link no answer can be this sign-in's: the state is empty then, which no answer that carries a state matches, and
// one that carries none is refused, so every answer is refused. l.mu is held.
func (l *Login) matches(values url.Values) bool {
	returned := values.Get("state")
	return returned != "" && subtle.ConstantTimeCompare([]byte(returned), []byte(l.at.State)) == 1
}

// Deliver parses a pasted callback URL, query string, or skip keyword. An answer that belongs to another sign-in is refused and the
// sign-in keeps waiting. One is refused too when the sign-in is not waiting for a browser address (it has not started one, it already
// has the address the browser came back to, or its wait ended), so a paste is never told it was used when nobody reads it.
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
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.at.State == "":
		return errors.New("This sign-in is not waiting for the browser, so the pasted address was not used.")
	case !l.matches(values):
		return errors.New("This address belongs to a different sign-in. Paste the address the browser shows after you approve this one.")
	}
	return l.take(values)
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
		return nil, fmt.Errorf("The sign-in callback port %d is already in use. Close any other sign-in in progress, or set a free port in "+
			"the server's redirect_port sign-in setting (tools.mcp.servers.<name>.oauth.redirect_port), then try again.", back.Port)
	}
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(l.returned)}
	go server.Serve(listener)
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		server.Shutdown(ctx)
		cancel()
	}, nil
}

// returned answers the browser coming back to the callback listener (receive). Its return is taken as a pasted address is (Deliver):
// only by the authorization it answers, while that one waits and has no answer yet. Its page says what the authorization goes on with,
// this answer or one taken before: the server's error, which the sign-in refuses even beside a code (grant), or a code.
func (l *Login) returned(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	query := r.URL.Query()
	if query.Get("code") == "" && query.Get("error") == "" {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, callbackPage, "<h2>Not found</h2>")
		return
	}
	l.mu.Lock()
	matched := l.matches(query)
	taken := errStopped
	if matched {
		taken = l.take(query)
	}
	refusal := l.refusal
	l.mu.Unlock()
	switch {
	case !matched:
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, callbackPage, "<h2>Sign-in not finished</h2><p>This answer belongs to a different sign-in. Approve the sign-in icebath "+
			"showed last, or start it again.</p>")
	case errors.Is(taken, errStopped):
		fmt.Fprintf(w, callbackPage, "<h2>Sign-in not finished</h2><p>icebath stopped waiting for this sign-in. Go back to icebath for "+
			"details.</p>")
	case refusal != "":
		fmt.Fprintf(w, callbackPage, "<h2>Sign-in failed</h2><p>Server error: "+html.EscapeString(refusal)+"</p>")
	case taken != nil:
		fmt.Fprintf(w, callbackPage, "<h2>You are already signed in</h2><p>You can close this tab and go back to icebath.</p>")
	default:
		fmt.Fprintf(w, callbackPage, "<h2>You are signed in</h2><p>You can close this tab and go back to icebath.</p>")
	}
}
