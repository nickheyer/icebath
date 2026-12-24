package client

import (
	"cmp"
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

	"github.com/lotekrelay/icebath/v2/internal/server"
)

// ticketWait bounds a ticket request on the control channel: the shortest wait any call is given, so a server that answers slowly on a
// busy computer still gives its ticket.
const ticketWait = Least

// Ticketing is what the tickets of a local connection ask the server for. The zero value is the standing of a person's own client: an
// interactive ticket that reaches every profile the server hosts, accepted while the server stops.
type Ticketing struct {
	// Purpose of each ticket, server.PurposeInteractive when empty
	Purpose string
	// Scope of each ticket, server.ScopeHost when empty, or server.ScopeProfile to bind the connection to the window's profile
	Scope string
	// RefuseDrain has the server refuse the connection while it stops, for a program that must never attach to a server on its way down
	RefuseDrain bool
}

// purpose returns the ticket purpose t asks for.
func (t Ticketing) purpose() string {
	return cmp.Or(t.Purpose, server.PurposeInteractive)
}

// scope returns the ticket scope t asks for.
func (t Ticketing) scope() string {
	return cmp.Or(t.Scope, server.ScopeHost)
}

// Local connects to the ready server of the settings folder dir at its loopback address. It authenticates with single-use tickets
// minted over the private control channel instead of the server password, so the connection proves it is this account on this
// computer and may declare itself desktop-local. With the connection comes release, which the caller runs once it is done with the
// connection: it closes the connection for good, and every later request through it fails. A connection that is never released stays
// open on both ends, kept alive by its pings.
func Local(ctx context.Context, dir string, id *Identity) (conn *connect.Client, identity server.Identity, release func(), err error) {
	return LocalAs(ctx, dir, id, Ticketing{})
}

// LocalAs is Local with the tickets of the connection asking for ticketing.
func LocalAs(ctx context.Context, dir string, id *Identity, ticketing Ticketing) (conn *connect.Client, identity server.Identity,
	release func(), err error) {
	conn, identity, transport, err := dialed(ctx, dir, id, ticketing)
	if err != nil {
		return nil, identity, nil, err
	}
	return conn, identity, transport.release, nil
}

// dialed is LocalAs that returns the transport that carries the connection in place of its release.
func dialed(ctx context.Context, dir string, id *Identity, ticketing Ticketing) (*connect.Client, server.Identity, *ticketed, error) {
	var identity server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &identity); err != nil {
		return nil, identity, nil, err
	}
	if identity.State != server.StateReady || identity.Address == "" {
		return nil, identity, nil, errors.New("The icebath server for this settings folder is not ready yet. Try again in a moment.")
	}
	address := LocalAddress(identity.Address)
	// One HTTP/2 connection carries every call, so one ticket authenticates the window until the connection drops. This transport
	// speaks HTTP/2 without TLS to the loopback address, joins concurrent dials into one connection, and queues requests on the
	// open connection when the stream limit is reached instead of opening a second connection that would need a separate ticket.
	next := &http2.Transport{AllowHTTP: true, StrictMaxConcurrentStreams: true}
	var direct func(ctx context.Context, network, address string) (net.Conn, error)
	if wait := Waited(id.waited()); wait > 0 {
		next.ReadIdleTimeout, next.PingTimeout = wait, min(wait, pingAnswer)
		direct = keptAlive(wait)
	}
	dial := vouched(dir, identity, direct)
	transport := &ticketed{dir: dir, identity: identity, id: id, ticketing: ticketing, next: next, live: map[uint64]bool{}}
	// The transport calls its TLS dial for every connection, and the address is plain HTTP on this computer, so no TLS is spoken.
	next.DialTLSContext = func(ctx context.Context, network, address string, _ *tls.Config) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		// A release that arrived while the dial was under way closes the new connection at once.
		tracked := transport.track(conn)
		if transport.over() {
			tracked.Close()
			return nil, errReleased
		}
		return tracked, nil
	}
	conn := connected(connecthttp.NewTransport(&http.Client{Transport: transport, CheckRedirect: unfollowed}, address), id,
		&served{dir: dir, instance: identity.Instance, ticketing: ticketing})
	return conn, identity, transport, nil
}

// errHostGone refuses a new connection to an address the folder's control channel no longer names for the server this client attached to.
var errHostGone = errors.New("The icebath server this client was attached to no longer serves this settings folder. Connect again to " +
	"reach the one that serves it now.")

// vouched wraps dial so a connection to the attached server's address is only used while the folder's private control channel, which
// only this account can answer, names that same server instance at that address both before the connection is made and after it is
// open. A host's listener lives at least as long as the channel names it as serving: an embedded server closes its channel before its
// listener, and a server answers draining before its listener closes. So the answer after the connection opened proves the listener
// that took it was the host's own, and no request, ticket included, ever reaches a process that bound the port after the host let it go.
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
// ready server, or an embedded server that hosts the folder, whose listener outlasts its channel even while it drains.
func serves(ctx context.Context, dir string, identity server.Identity) bool {
	var now server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &now); err != nil {
		return false
	}
	return now.Instance == identity.Instance && now.Address == identity.Address &&
		(now.State == server.StateReady || now.Embedded && now.State == server.StateDraining)
}

// Ticket asks the server of the settings folder dir for a single-use ticket for purpose on profile, after checking the server is still
// the instance identity names.
func Ticket(ctx context.Context, dir string, identity server.Identity, profile, purpose, scope string) (string, error) {
	return ticketFor(ctx, dir, server.TicketAsk{Profile: profile, Instance: identity.Instance, Purpose: purpose, Scope: scope})
}

// ticketFor sends ask over the control channel of dir within ticketWait and returns the ticket the server minted.
func ticketFor(ctx context.Context, dir string, ask server.TicketAsk) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ticketWait)
	defer cancel()
	var answer server.TicketAnswer
	err := server.Query(ctx, dir, server.VerbTicket, ask, &answer)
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

// ticketed attaches the current ticket to each request. The server consumes a ticket on a connection's first request and caches the
// grant for later requests over that connection, keeping the current ticket valid while at least one granted connection remains open.
// Each open connection tracks whether the server has granted it based on responses, and the ticket is cleared only once the last
// granted connection closes so the next request mints a fresh ticket.
type ticketed struct {
	dir      string
	identity server.Identity
	id       *Identity
	// What each minted ticket asks the server for
	ticketing Ticketing
	next      http.RoundTripper

	mu      sync.Mutex
	current string
	conns   uint64
	// live holds each open connection and whether the server has granted it: a response other than 401 came back over it, and for tickets
	// that refuse a stopping server, the redeeming probe got no 503.
	live map[uint64]bool
	// minting spans the control channel request and the first HTTP response on the new connection.
	minting chan struct{}
	// open holds the connections behind live, which a release closes
	open []*trackedConn
	// released is set once the owner releases the transport, refusing every later request
	released bool
}

// errReleased refuses requests sent after the owner released the connection.
var errReleased = errors.New("This connection to the icebath server was closed because the client joined a server again. Try again.")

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

// release shuts the transport down for good. Every later request fails with errReleased, and every open connection is closed directly,
// ending its streams, because CloseIdleConnections leaves connections with active streams open.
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

// settle clears the cached ticket once no granted connection remains open. The caller holds mu. A spent ticket cannot authenticate
// another connection, but stays valid while any granted connection stays open.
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

// refused records that the server turned connection id away without granting it: a stopping server does that to every request on a
// connection with tickets that refuse it (Ticketing.RefuseDrain). A connection the transport did not name, id 0, or one that has closed
// since, is left alone.
func (t *ticketed) refused(id uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, open := t.live[id]; !open {
		return
	}
	t.live[id] = false
	t.settle()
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

// errStopping reports that the server is stopping and refused the connection, which asked to be refused by a server on its way down
// (Ticketing.RefuseDrain). It reaches a caller as a transport failure, which is Unavailable to an RPC, so the caller connects again once
// the next server serves.
var errStopping = errors.New("The icebath server is stopping. Connect again once it restarts.")

// redemptions is how many tickets a stream mints in a row when the connection each was redeemed on closes before the stream is sent.
const redemptions = 3

// redeem binds the ticket's grant to a connection before a body is sent, since a window can still carry a stale profile header during
// a rename. It returns the tracked connection ID used, or 0 when the transport named none. This exchange may open the first connection
// (control channel checks, dial and HTTP/2 preface), so it is bounded by the prompt call wait under the caller's context.
func (t *ticketed) redeem(ctx context.Context, targetURL, text string) (uint64, error) {
	if wait := Deadline(Prompt, t.id.waited()); wait > 0 {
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
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return 0, errRedemption
	case response.StatusCode == http.StatusServiceUnavailable && t.ticketing.RefuseDrain:
		// A stopping server answers 503 to a connection with tickets that refuse it, on the request that redeems such a ticket and on every
		// later request, and the connection stays ungranted.
		t.refused(used)
		return 0, errStopping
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
		// A streaming body cannot be sent again here, so the request fails as a transport error and the caller's reconnect path
		// sends it again with a fresh ticket.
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

// send sends request with ticket text and returns the response and the tracked connection ID that carried it, or 0 when the
// transport named none. Each response updates whether the server has granted that connection.
func (t *ticketed) send(request *http.Request, text string) (*http.Response, uint64, error) {
	var used atomic.Uint64
	// A client trace records which tracked HTTP/2 connection carries this request, and keeps the caller's own trace hooks.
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

// ticket shares one mint and redemption among concurrent requests. A stream that cannot be sent again probes even a cached grant to
// catch a stale connection before any body is sent, and takes the ticket only when the probed connection stays open and granted. When
// it does not, the stream mints and redeems a fresh ticket, up to redemptions times in a row.
func (t *ticketed) ticket(ctx context.Context, targetURL string, streaming bool) (string, error) {
	for lost := 0; ; {
		if lost == redemptions {
			return "", errRedemption
		}
		t.mu.Lock()
		if text := t.current; text != "" {
			t.mu.Unlock()
			if streaming {
				used, err := t.redeem(ctx, targetURL, text)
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
			used, err = t.redeem(ctx, targetURL, text)
		}
		t.mu.Lock()
		// The ticket stays cached while the connection that answered stays open, which saves a mint for the requests that follow. When
		// that connection already closed, the next request mints a fresh one.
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

// mint asks the server for a ticket for the window's profile. When that fails, it identifies the server again, refuses a server that
// replaced the one the connection was made to, and, for a ticket that reaches every hosted profile, mints for the first profile the
// server hosts instead, since the window's profile may have been renamed or removed.
func (t *ticketed) mint(ctx context.Context) (string, error) {
	profile := t.id.Profile()
	ask := server.TicketAsk{Instance: t.identity.Instance, Purpose: t.ticketing.purpose(), Scope: t.ticketing.scope()}
	if t.ticketing.RefuseDrain {
		refuse := "refuse"
		ask.RestartWait = &refuse
	}
	if profile != "" {
		ask.Profile = profile
		text, err := ticketFor(ctx, t.dir, ask)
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
		if ask.Scope == server.ScopeProfile {
			return "", errProfileUnhosted
		}
		profile = now.Profiles[0]
	}
	ask.Profile = profile
	return ticketFor(ctx, t.dir, ask)
}

// errProfileUnhosted refuses a connection bound to one profile when its window names no profile the server hosts.
var errProfileUnhosted = errors.New("A local connection bound to one profile needs a profile the icebath server hosts. Choose one of " +
	"its profiles and connect again.")

// LocalAddress returns the URL by which a client on this computer reaches a server that listens at listening, with loopback for an
// unspecified host.
func LocalAddress(listening string) string {
	return "http://" + loopback(listening)
}

// loopback returns a dialable form of a listening address on this computer, using loopback for an unspecified host.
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
