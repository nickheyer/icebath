package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/nickheyer/icebath/v2/internal/server"
)

// ticketWait bounds one ticket request on the control channel, and ticketFresh is how long an unredeemed ticket is reused before minting
// a replacement.
const (
	ticketWait  = 2 * time.Second
	ticketFresh = server.TicketLife - 5*time.Second
)

// Local connects to the ready server of the settings folder dir at its loopback address. It authenticates with single-use tickets
// minted over the private control channel instead of the server password, so the connection proves it is this account on this machine
// and may declare itself the local desktop app.
func Local(ctx context.Context, dir string, window *Window) (*connect.Client, server.Identity, error) {
	conn, identity, _, err := reach(ctx, dir, window)
	return conn, identity, err
}

// reach is Local that also returns the HTTP transport of the connection, whose idle connections a caller that uses the connection for
// one call closes once it is done.
func reach(ctx context.Context, dir string, window *Window) (*connect.Client, server.Identity, *http.Transport, error) {
	var identity server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &identity); err != nil {
		return nil, identity, nil, err
	}
	if identity.State != server.StateReady || identity.Address == "" {
		return nil, identity, nil, errors.New("The icebath server for this settings folder is not ready yet. Try again in a moment.")
	}
	address := "http://" + loopback(identity.Address)
	// One HTTP/2 connection carries every call, so one ticket authenticates the window until the connection drops.
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	shared := &http.Transport{Proxy: nil, Protocols: protocols}
	next := lively(shared, address, window.waited())
	dial := vouched(dir, identity, next.DialContext)
	transport := &ticketed{dir: dir, identity: identity, window: window, next: next, live: map[uint64]bool{}}
	next.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return transport.track(conn), nil
	}
	conn := connected(connecthttp.NewTransport(&http.Client{Transport: transport, CheckRedirect: unfollowed}, address), window,
		&served{dir: dir, instance: identity.Instance})
	return conn, identity, next, nil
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

// ticketed attaches the current ticket to each request. The server spends a ticket on a connection's first request and recalls that
// grant on later requests over the same connection, while a dropped connection clears the spent ticket so streaming and unary reconnects
// mint a fresh ticket.
type ticketed struct {
	dir      string
	identity server.Identity
	window   *Window
	next     http.RoundTripper

	mu         sync.Mutex
	current    string
	until      time.Time
	pending    bool
	usedOn     uint64
	redeemedOn uint64
	conns      uint64
	latest     uint64
	live       map[uint64]bool
	// minting is closed when an in-flight ticket request ends, or nil while idle.
	minting chan struct{}
}

func (t *ticketed) track(conn net.Conn) net.Conn {
	t.mu.Lock()
	t.conns++
	id := t.conns
	t.latest = id
	t.live[id] = true
	if t.pending && t.usedOn == 0 && t.redeemedOn == 0 {
		t.usedOn = id
		t.pending = false
	} else if t.usedOn != 0 || t.redeemedOn != 0 {
		t.current, t.pending, t.usedOn, t.redeemedOn = "", false, 0, 0
	}
	t.mu.Unlock()
	return &trackedConn{Conn: conn, tickets: t, id: id}
}

func (t *ticketed) dropped(id uint64) {
	t.mu.Lock()
	delete(t.live, id)
	if id == t.redeemedOn {
		t.redeemedOn = 0
	}
	if id == t.latest || id == t.usedOn || len(t.live) == 0 {
		t.current, t.pending, t.usedOn, t.redeemedOn = "", false, 0, 0
		if id == t.latest {
			t.latest = 0
		}
	}
	t.mu.Unlock()
}

func (t *ticketed) invalidate(text string) {
	if text == "" {
		return
	}
	t.mu.Lock()
	if t.current == text {
		t.current, t.pending, t.usedOn, t.redeemedOn = "", false, 0, 0
	}
	t.mu.Unlock()
}

func (t *ticketed) noteRedeemed(text string) {
	if text == "" {
		return
	}
	t.mu.Lock()
	if t.current == text && t.usedOn != 0 && t.live[t.usedOn] && t.latest == t.usedOn {
		t.redeemedOn = t.usedOn
	}
	t.mu.Unlock()
}

func (t *ticketed) RoundTrip(request *http.Request) (*http.Response, error) {
	streaming := request.Body != nil && request.Body != http.NoBody && request.GetBody == nil
	if streaming {
		if err := t.ensure(request); err != nil {
			return nil, err
		}
	}
	return t.roundTrip(request, streaming)
}

// ensure checks that an authenticated connection is ready before sending a streaming request body that cannot be replayed.
func (t *ticketed) ensure(request *http.Request) error {
	probe, err := http.NewRequestWithContext(request.Context(), http.MethodHead, request.URL.String(), nil)
	if err != nil {
		return err
	}
	response, err := t.roundTrip(probe, false)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		return errors.New("The local connection ticket could not be redeemed.")
	}
	return nil
}

// redeemHost binds text as a host-scoped grant on the active HTTP/2 connection without sending a profile header that might have been removed.
func (t *ticketed) redeemHost(ctx context.Context, targetURL, text string) error {
	probe, err := http.NewRequestWithContext(ctx, http.MethodHead, targetURL, nil)
	if err != nil {
		return err
	}
	response, err := t.send(probe, text)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		return errors.New("The local connection ticket could not be redeemed.")
	}
	return nil
}

func (t *ticketed) roundTrip(request *http.Request, streaming bool) (*http.Response, error) {
	text, err := t.ticket(request.Context(), "")
	if err != nil {
		return nil, err
	}
	response, err := t.send(request, text)
	if err != nil {
		if request.Context().Err() == nil {
			t.invalidate(text)
		}
		return nil, err
	}
	if response.StatusCode != http.StatusUnauthorized {
		t.noteRedeemed(text)
		return response, nil
	}
	t.invalidate(text)
	if streaming {
		return response, nil
	}
	io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	response.Body.Close()
	if text, err = t.ticket(request.Context(), text); err != nil {
		return nil, err
	}
	if request.Header.Get(server.ProfileHeader) != "" {
		if err := t.redeemHost(request.Context(), request.URL.String(), text); err == nil {
			t.noteRedeemed(text)
		}
	}
	retry := request.Clone(request.Context())
	if request.GetBody != nil {
		if retry.Body, err = request.GetBody(); err != nil {
			return nil, err
		}
	}
	response, err = t.send(retry, text)
	if err != nil {
		if request.Context().Err() == nil {
			t.invalidate(text)
		}
		return nil, err
	}
	if response.StatusCode != http.StatusUnauthorized {
		t.noteRedeemed(text)
	} else {
		t.invalidate(text)
	}
	return response, nil
}

// send sends request with the ticket header set, claiming the ticket on the latest live connection or marking it pending for the next dial.
func (t *ticketed) send(request *http.Request, text string) (*http.Response, error) {
	t.mu.Lock()
	if t.current == text && t.usedOn == 0 {
		if t.latest != 0 && t.live[t.latest] {
			t.usedOn = t.latest
			t.pending = false
		} else {
			t.pending = true
		}
	}
	t.mu.Unlock()
	request = request.Clone(request.Context())
	request.Header.Set(server.TicketHeader, text)
	return t.next.RoundTrip(request)
}

// ticket returns the current ticket, minting a new ticket when none is cached or when spent matches the current ticket. Concurrent
// callers wait for an in-flight mint rather than minting duplicates, stopping early when ctx ends.
func (t *ticketed) ticket(ctx context.Context, spent string) (string, error) {
	for {
		t.mu.Lock()
		redeemed := t.redeemedOn != 0 && t.live[t.redeemedOn] && t.latest == t.redeemedOn
		unclaimed := t.usedOn == 0 && !t.pending && time.Now().Before(t.until)
		if t.current != "" && t.current != spent && (redeemed || unclaimed) {
			current := t.current
			t.mu.Unlock()
			return current, nil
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
		identity := t.identity
		t.mu.Unlock()
		profile := ""
		if t.window != nil {
			profile = t.window.Profile()
		}
		var text string
		var err error
		if profile != "" {
			text, err = Ticket(ctx, t.dir, identity, profile, server.PurposeInteractive, server.ScopeHost)
		}
		if (profile == "" || err != nil) && ctx.Err() == nil {
			var now server.Identity
			if qErr := server.Query(ctx, t.dir, server.VerbIdentify, nil, &now); qErr == nil && now.Instance == identity.Instance &&
				len(now.Profiles) > 0 {
				t.mu.Lock()
				t.identity.Profiles = slices.Clone(now.Profiles)
				identity = t.identity
				t.mu.Unlock()
				fallback := now.Profiles[0]
				if slices.Contains(now.Profiles, profile) {
					fallback = profile
				}
				text, err = Ticket(ctx, t.dir, identity, fallback, server.PurposeInteractive, server.ScopeHost)
			} else if profile == "" && len(identity.Profiles) > 0 {
				text, err = Ticket(ctx, t.dir, identity, identity.Profiles[0], server.PurposeInteractive, server.ScopeHost)
			} else if err == nil {
				err = errors.New("The icebath server has no hosted profiles to mint a ticket for.")
			}
		}
		t.mu.Lock()
		if err == nil {
			t.current = text
			t.until = time.Now().Add(ticketFresh)
			t.pending, t.usedOn, t.redeemedOn = false, 0, 0
		}
		t.minting = nil
		close(done)
		t.mu.Unlock()
		return text, err
	}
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
