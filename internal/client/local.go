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

// ticketWait bounds one ticket request on the control channel.
const ticketWait = 2 * time.Second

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
	next.DialContext = vouched(dir, identity, next.DialContext)
	transport := &ticketed{dir: dir, identity: identity, window: window, next: next}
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

// ticketed attaches the current ticket to each request. The server spends a ticket on a connection's first request and ignores it on
// later ones, so a refused request on a new connection gets a fresh ticket and is sent once more when its body can be replayed.
type ticketed struct {
	dir      string
	identity server.Identity
	window   *Window
	next     http.RoundTripper
	mu       sync.Mutex
	current  string
	// minting is closed when the ticket request under way ends, and nil while none is.
	minting chan struct{}
}

func (t *ticketed) RoundTrip(request *http.Request) (*http.Response, error) {
	text, err := t.ticket(request.Context(), "")
	if err != nil {
		return nil, err
	}
	response, err := t.send(request, text)
	if err != nil || response.StatusCode != http.StatusUnauthorized || request.Body != nil && request.GetBody == nil {
		return response, err
	}
	io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	response.Body.Close()
	if text, err = t.ticket(request.Context(), text); err != nil {
		return nil, err
	}
	retry := request.Clone(request.Context())
	if request.GetBody != nil {
		if retry.Body, err = request.GetBody(); err != nil {
			return nil, err
		}
	}
	return t.send(retry, text)
}

// send sends request with the ticket header set.
func (t *ticketed) send(request *http.Request, text string) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set(server.TicketHeader, text)
	return t.next.RoundTrip(request)
}

// ticket returns the current ticket, minting a new one when there is none or when spent is the current one. Requests that need a
// ticket while one is being minted wait for it instead of minting their own, and a request whose context ends stops waiting.
func (t *ticketed) ticket(ctx context.Context, spent string) (string, error) {
	for {
		t.mu.Lock()
		if t.current != "" && t.current != spent {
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
		t.mu.Unlock()
		profile := t.window.Profile()
		if !slices.Contains(t.identity.Profiles, profile) && len(t.identity.Profiles) > 0 {
			profile = t.identity.Profiles[0]
		}
		text, err := Ticket(ctx, t.dir, t.identity, profile, server.PurposeInteractive, server.ScopeHost)
		t.mu.Lock()
		if err == nil {
			t.current = text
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
