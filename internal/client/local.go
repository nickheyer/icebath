package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"golang.org/x/net/http2"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/calls"
)

// ticketWait bounds a ticket request on the control channel.
const ticketWait = 2 * time.Second

// Local connects to the ready server of the settings folder dir at its loopback address. It authenticates with single-use tickets
// minted over the private control channel instead of the server password, so the connection proves it is this account on this machine
// and may declare itself the local desktop app. With the connection comes release, which the caller runs once it is done with the
// connection: it closes the connection for good, and every later request through it fails. A connection that is never released stays
// open on both ends, kept alive by its pings.
func Local(ctx context.Context, dir string, window *Window) (conn *connect.Client, identity server.Identity, release func(), err error) {
	conn, identity, transport, err := dialed(ctx, dir, window)
	if err != nil {
		return nil, identity, nil, err
	}
	return conn, identity, transport.release, nil
}

// dialed is Local that returns the transport that carries the connection in place of its release.
func dialed(ctx context.Context, dir string, window *Window) (*connect.Client, server.Identity, *ticketed, error) {
	var identity server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &identity); err != nil {
		return nil, identity, nil, err
	}
	if identity.State != server.StateReady || identity.Address == "" {
		return nil, identity, nil, errors.New("The icebath server for this settings folder is not ready yet. Try again in a moment.")
	}
	address := "http://" + loopback(identity.Address)
	// One HTTP/2 connection carries every call, so one ticket authenticates the window until the connection drops. This transport
	// speaks HTTP/2 without TLS to the loopback address, joins concurrent dials into one connection, and queues requests on the
	// open connection when the stream limit is reached instead of opening a second connection that would need a separate ticket.
	next := &http2.Transport{AllowHTTP: true, StrictMaxConcurrentStreams: true}
	var direct func(ctx context.Context, network, address string) (net.Conn, error)
	if wait := calls.Waited(window.waited()); wait > 0 {
		next.ReadIdleTimeout, next.PingTimeout = wait, min(wait, pingAnswer)
		direct = keptAlive(wait)
	}
	dial := vouched(dir, identity, direct)
	transport := &ticketed{dir: dir, identity: identity, window: window, next: next, live: map[uint64]bool{}}
	// The transport calls its TLS dial for every connection, and the address is plain HTTP on this machine, so no TLS is spoken.
	next.DialTLSContext = func(ctx context.Context, network, address string, _ *tls.Config) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		// Closing immediately handles release calls that arrived while dialing was in progress.
		tracked := transport.track(conn)
		if transport.over() {
			tracked.Close()
			return nil, errReleased
		}
		return tracked, nil
	}
	conn := connected(connecthttp.NewTransport(&http.Client{Transport: transport, CheckRedirect: unfollowed}, address), window,
		&served{dir: dir, instance: identity.Instance})
	return conn, identity, transport, nil
}

// errHostGone refuses a new connection to an address the folder's control channel no longer names for the server this client attached to.
var errHostGone = errors.New("The icebath server or window this terminal was attached to no longer serves this settings folder. Open " +
	"the window or run the command again to reach the one that serves it now.")

// vouched wraps dial so a connection to the attached server's address is only used while the folder's private control channel, which
// only this account can answer, names that same server instance at that address both before the connection is made and after it is
// open. A host's listener lives at least as long as the channel names it as serving: a window closes its channel before its listener,
// and a server answers draining before its listener closes. So the answer after the connection opened proves the listener that took it
// was the host's own, and no request, ticket included, ever reaches a process that bound the port after the host let it go.
func vouched(dir string, identity server.Identity, dial func(ctx context.Context, network, address string) (net.Conn, error)) func(
	ctx context.Context, network, address string) (net.Conn, error) {
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second}).DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if !serves(ctx, dir, identity) {
			return nil, errHostGone
		}
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if !serves(ctx, dir, identity) {
			conn.Close()
			return nil, errHostGone
		}
		return conn, nil
	}
}

// serves reports whether the control channel of dir names the server instance of identity at its address, with its listener open: a
// ready server, or a window that hosts the folder, whose listener outlasts its channel even while it drains.
func serves(ctx context.Context, dir string, identity server.Identity) bool {
	var now server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &now); err != nil {
		return false
	}
	return now.Instance == identity.Instance && now.Address == identity.Address &&
		(now.State == server.StateReady || now.Window && now.State == server.StateDraining)
}

// Ticket asks the server of the settings folder dir for a single-use ticket for purpose on profile, after checking the server is still
// the instance identity names.
func Ticket(ctx context.Context, dir string, identity server.Identity, profile, purpose, scope string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ticketWait)
	defer cancel()
	var answer server.TicketAnswer
	err := server.Query(ctx, dir, server.VerbTicket, server.TicketAsk{Profile: profile, Instance: identity.Instance, Purpose: purpose,
		Scope: scope}, &answer)
	return answer.Ticket, err
}

// trackedConn reports when a connection opened for a ticketed transport fails or closes so the next request mints a fresh ticket.
type trackedConn struct {
	net.Conn
	tickets *ticketed
	id      uint64
	once    sync.Once
}

func (c *trackedConn) drop() {
	c.once.Do(func() { c.tickets.dropped(c.id) })
}

func (c *trackedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil && !timedOut(err) {
		c.drop()
	}
	return n, err
}

func (c *trackedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err != nil && !timedOut(err) {
		c.drop()
	}
	return n, err
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.drop()
	return err
}

func timedOut(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// ticketed attaches the current ticket to each request. The server consumes a ticket on a connection's first request
// and caches the grant for subsequent requests over that connection, keeping the current ticket valid while at least
// one granted connection remains open. Each open connection tracks whether the server has granted it based on responses,
// and the ticket is cleared only once the last granted connection closes so the next request mints a fresh ticket.
type ticketed struct {
	dir      string
	identity server.Identity
	window   *Window
	next     http.RoundTripper

	mu      sync.Mutex
	current string
	conns   uint64
	// live holds each open connection and whether the server has granted it: a response other than 401 came back over it.
	live map[uint64]bool
	// minting spans the control channel request and the first HTTP response on the new connection.
	minting chan struct{}
	// open holds the connections behind live, which a release closes
	open []*trackedConn
	// released is set once the owner releases the transport, rejecting all future requests
	released bool
}

// errReleased rejects requests sent after the owner released the connection.
var errReleased = errors.New("This connection to the icebath server was closed because the terminal joined a server again. Try again.")

func (t *ticketed) track(conn net.Conn) net.Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.conns++
	id := t.conns
	t.live[id] = false
	// Dialing when no granted connection is open means the next request will use a fresh connection that needs a new ticket.
	t.settle()
	tracked := &trackedConn{Conn: conn, tickets: t, id: id}
	t.open = append(t.open, tracked)
	return tracked
}

func (t *ticketed) dropped(id uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.live, id)
	t.open = slices.DeleteFunc(t.open, func(conn *trackedConn) bool { return conn.id == id })
	t.settle()
}

// over reports whether the owner has released the transport.
func (t *ticketed) over() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.released
}

// release permanently shuts down the transport. All future requests fail with errReleased and every open
// connection is closed directly (ending active streams) because CloseIdleConnections leaves active streams open.
func (t *ticketed) release() {
	t.mu.Lock()
	t.released = true
	open := slices.Clone(t.open)
	t.mu.Unlock()
	for _, conn := range open {
		conn.Close()
	}
	if idle, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		idle.CloseIdleConnections()
	}
}

// settle clears the cached ticket (caller must hold mu) once no granted connections remain open.
// A spent ticket cannot authenticate another connection, but stays valid while any granted connection stays open.
func (t *ticketed) settle() {
	for _, granted := range t.live {
		if granted {
			return
		}
	}
	t.current = ""
}

// answered records what a response over connection id says about the connection: the server granted it unless it answered 401. A
// connection the transport did not name, id 0, or one that has closed since, is left alone.
func (t *ticketed) answered(id uint64, status int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, open := t.live[id]; !open {
		return
	}
	t.live[id] = status != http.StatusUnauthorized
	if status == http.StatusUnauthorized {
		t.settle()
	}
}

func (t *ticketed) invalidate(text string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current == text {
		t.current = ""
	}
}

// granted reports whether connection id is open and the server has granted it. A connection the transport did not name, id 0, counts,
// since nothing says otherwise.
func (t *ticketed) granted(id uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return id == 0 || t.live[id]
}

// errRedemption reports that the server did not take the ticket on the connection the request went over. It reaches a caller as a
// transport failure, which is Unavailable to an RPC, so the caller's reconnect path sends the call again with a new ticket.
var errRedemption = errors.New("The local connection ticket could not be redeemed. Try again.")

// redemptions is how many tickets a stream mints in a row when the connection each was redeemed on closes before the stream is sent.
const redemptions = 3

// redeemHost binds a host-scoped grant before sending a body (a window can still have a stale profile header during a rename).
// Returns the tracked connection ID used, or 0 if unreported by the transport. Because this exchange may establish the initial
// connection (control channel checks, dial, and HTTP/2 preface), it uses the prompt call timeout under the caller's context.
func (t *ticketed) redeemHost(ctx context.Context, targetURL, text string) (uint64, error) {
	if wait := calls.Deadline(calls.Prompt, t.window.waited()); wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	probe, err := http.NewRequestWithContext(ctx, http.MethodHead, targetURL, nil)
	if err != nil {
		return 0, err
	}
	response, used, err := t.send(probe, text)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		return 0, errRedemption
	}
	return used, nil
}

func (t *ticketed) RoundTrip(request *http.Request) (*http.Response, error) {
	if t.over() {
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, errReleased
	}
	streaming := request.Body != nil && request.Body != http.NoBody && request.GetBody == nil
	text, err := t.ticket(request.Context(), request.URL.String(), streaming)
	if err != nil {
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, err
	}
	response, _, err := t.send(request, text)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusUnauthorized {
		return response, nil
	}
	// The request landed on a connection the ticket could not open.
	t.invalidate(text)
	io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	response.Body.Close()
	if streaming {
		// Streaming bodies cannot be replayed here, so report a transport error and let the reconnect loop retry with a fresh ticket.
		return nil, errRedemption
	}
	if text, err = t.ticket(request.Context(), request.URL.String(), false); err != nil {
		return nil, err
	}
	retry := request.Clone(request.Context())
	if request.GetBody != nil {
		if retry.Body, err = request.GetBody(); err != nil {
			return nil, err
		}
	}
	response, _, err = t.send(retry, text)
	if err == nil && response.StatusCode == http.StatusUnauthorized {
		t.invalidate(text)
	}
	return response, err
}

// send sends request with ticket text and returns the response plus the tracked connection ID (or 0 if unreported).
// Each response updates whether the server has granted that connection.
func (t *ticketed) send(request *http.Request, text string) (*http.Response, uint64, error) {
	var used atomic.Uint64
	// Attaching an HTTP client trace records which tracked HTTP/2 connection handles this request.
	ctx := httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if conn, ok := info.Conn.(*trackedConn); ok {
			used.Store(conn.id)
		}
	}})
	request = request.Clone(ctx)
	request.Header.Set(server.TicketHeader, text)
	response, err := t.next.RoundTrip(request)
	if err != nil {
		return nil, 0, err
	}
	t.answered(used.Load(), response.StatusCode)
	return response, used.Load(), nil
}

// ticket shares one mint and redemption among concurrent requests. Non-replayable streams probe even a cached
// grant to catch stale connections before sending body bytes, returning the ticket only if the probed connection
// stays open and granted (otherwise minting and redeeming a fresh ticket, up to redemptions consecutive attempts).
func (t *ticketed) ticket(ctx context.Context, targetURL string, streaming bool) (string, error) {
	for lost := 0; ; {
		if lost == redemptions {
			return "", errRedemption
		}
		t.mu.Lock()
		if text := t.current; text != "" {
			t.mu.Unlock()
			if streaming {
				used, err := t.redeemHost(ctx, targetURL, text)
				switch {
				case errors.Is(err, errRedemption):
					t.invalidate(text)
					continue
				case err != nil:
					return "", err
				case !t.granted(used):
					lost++
					continue
				}
			}
			return text, nil
		}
		if minting := t.minting; minting != nil {
			t.mu.Unlock()
			select {
			case <-minting:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		done := make(chan struct{})
		t.minting = done
		t.mu.Unlock()
		text, err := t.mint(ctx)
		var used uint64
		if err == nil {
			used, err = t.redeemHost(ctx, targetURL, text)
		}
		t.mu.Lock()
		// Keeping the ticket cached while the answering connection stays open avoids redundant mints.
		// If that connection already closed, clear it so the next request mints a fresh one.
		_, open := t.live[used]
		kept := err == nil && (open || used == 0)
		if kept {
			t.current = text
		}
		t.minting = nil
		close(done)
		t.mu.Unlock()
		if err == nil && streaming && !kept {
			lost++
			continue
		}
		return text, err
	}
}

// mint refreshes the available profiles when the window's selection disappears.
func (t *ticketed) mint(ctx context.Context) (string, error) {
	profile := t.window.Profile()
	if profile != "" {
		text, err := Ticket(ctx, t.dir, t.identity, profile, server.PurposeInteractive, server.ScopeHost)
		if err == nil || ctx.Err() != nil {
			return text, err
		}
	}
	var now server.Identity
	if err := server.Query(ctx, t.dir, server.VerbIdentify, nil, &now); err != nil {
		return "", err
	}
	if now.Instance != t.identity.Instance {
		return "", errHostGone
	}
	if len(now.Profiles) == 0 {
		return "", errors.New("The icebath server has no hosted profiles to mint a ticket for.")
	}
	if !slices.Contains(now.Profiles, profile) {
		profile = now.Profiles[0]
	}
	return Ticket(ctx, t.dir, t.identity, profile, server.PurposeInteractive, server.ScopeHost)
}

// loopback returns a dialable form of a listening address on this machine, using loopback for an unspecified host.
func loopback(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	return net.JoinHostPort(host, port)
}
