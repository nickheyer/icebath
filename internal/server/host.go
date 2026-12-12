package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// yieldWait bounds how long a starting server waits for the terminal window that hosts its settings folder to let go of the control
	// channel.
	yieldWait = 10 * time.Second
	// hostGrace bounds how long a window that stops hosting waits for the terminals attached to it to leave, and then for its listener
	// to finish the requests still open.
	hostGrace = 5 * time.Second
)

// Tenure is one stretch of this process hosting its settings folder for other terminals: as a server, or as a terminal window that
// serves the folder's sessions in its own process. It ends once, when the process stops hosting the folder.
type Tenure struct {
	// Window is set when a terminal window hosts the folder rather than a server.
	Window bool
	// PID is the hosting process.
	PID int

	gone     chan struct{}
	ending   sync.Once
	replaced atomic.Bool

	mu sync.Mutex
	// followers counts the terminals following the tenure, and alone is closed when that count falls to zero while someone waits.
	followers int
	alone     chan struct{}
}

// newTenure starts a tenure of this process.
func newTenure(window bool) *Tenure {
	return &Tenure{Window: window, PID: os.Getpid(), gone: make(chan struct{})}
}

// Gone is closed once the tenure ends.
func (t *Tenure) Gone() <-chan struct{} {
	return t.gone
}

// Replaced reports whether a server of the settings folder took the folder over from the window that hosted it, which ended the
// tenure.
func (t *Tenure) Replaced() bool {
	return t.replaced.Load()
}

// Follow counts a terminal following the tenure until the returned function runs.
func (t *Tenure) Follow() func() {
	t.mu.Lock()
	t.followers++
	t.mu.Unlock()
	return sync.OnceFunc(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.followers--
		if t.followers == 0 && t.alone != nil {
			close(t.alone)
			t.alone = nil
		}
	})
}

// Followers returns how many terminals follow the tenure now.
func (t *Tenure) Followers() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.followers
}

// end ends the tenure once. replaced records that a server took the folder over.
func (t *Tenure) end(replaced bool) {
	t.ending.Do(func() {
		t.replaced.Store(replaced)
		close(t.gone)
	})
}

// settle waits until no terminal follows the tenure any more, or ctx ends.
func (t *Tenure) settle(ctx context.Context) {
	t.mu.Lock()
	if t.followers == 0 {
		t.mu.Unlock()
		return
	}
	if t.alone == nil {
		t.alone = make(chan struct{})
	}
	alone := t.alone
	t.mu.Unlock()
	select {
	case <-alone:
	case <-ctx.Done():
	}
}

// Tenure returns the stretch of this process hosting its settings folder, or nil while it hosts nothing.
func (s *Server) Tenure() *Tenure {
	return s.tenure.Load()
}

// Hosted is a terminal window publishing its in-process server to the other terminals of its settings folder. It publishes exactly
// what a server publishes: the folder's control channel, with the same file modes and peer checks, single-use tickets minted over it,
// and a listener that admits ticketed connections, bound to a loopback port. A second window opened on the folder then attaches to
// this window and shares its sessions instead of serving the folder a second time.
type Hosted struct {
	s       *Server
	tenure  *Tenure
	tickets *Tickets
	address string
	since   time.Time
	http    *http.Server
	// stopControl closes the control channel, cancel ends the context of every request the listener serves, and served is closed
	// once the listener stopped serving.
	stopControl func()
	cancel      context.CancelFunc
	served      chan struct{}
	// yielded is closed when a server starting for the folder asked this window to hand the folder over, dropped when Drop closed the
	// control channel, and closed when Close starts.
	yielded, dropped, closed chan struct{}
	// left is set once Leave notified attached terminals that the window stops hosting, and drained once Drain stopped the listener.
	left     atomic.Bool
	drained  atomic.Bool
	yielding sync.Once
	leaving  sync.Once
	dropping sync.Once
	draining sync.Once
	closing  sync.Once
}

// Host publishes this process's in-process server as the host of its settings folder for the other terminals of this computer. It
// fails with ErrControlConflict when another process holds the folder's control channel: a server, or a window that published first,
// which the caller attaches to instead. The publication lasts until Close, whatever happens to ctx, so the window decides when the
// next terminal may take the folder over.
func (s *Server) Host(ctx context.Context) (*Hosted, error) {
	// A publication that is closing still holds the control channel, so a new one conflicts with it until it is gone.
	if current := s.hosted.Load(); current != nil && current.Publishing() {
		return nil, errors.New("This window already hosts its settings folder.")
	}
	tickets, err := NewTickets(s.control.instance, s.config.Exists)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// The listener and the publication exist before the control channel opens, so whoever reaches the channel finds a window with its
	// address, and a server starting at the same moment is answered as a window that hands the folder over.
	listener, err := listenLoopback(life)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("No loopback port could be opened for the other terminals of this computer: %w", err)
	}
	// The server password stays the server's: without one, the listener admits tickets only.
	token := s.config.GetString(serverconfig.Token)
	if token == "" {
		token = strs.Random(32)
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	h := &Hosted{s: s, tenure: newTenure(true), tickets: tickets, address: listener.Addr().String(), since: time.Now(),
		cancel: cancel, served: make(chan struct{}), yielded: make(chan struct{}), dropped: make(chan struct{}), closed: make(chan struct{})}
	h.http = &http.Server{
		Handler:           s.handler(token),
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return life },
		// Each connection gets its own link, so the ticket redeemed on it authenticates the connection's later requests.
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context { return linked(ctx) },
	}
	tickets.window = h
	before := struct {
		tickets *Tickets
		tenure  *Tenure
		hosted  *Hosted
		sharing *Hosted
	}{s.tickets.Swap(tickets), s.tenure.Swap(h.tenure), s.hosted.Swap(h), s.sharing.Swap(h)}
	// A publication starts over from starting, whatever an earlier one that handed the folder over left.
	s.control.set(StateStarting)
	stopControl, err := s.startControl(life)
	if err != nil {
		s.tickets.CompareAndSwap(tickets, before.tickets)
		s.tenure.CompareAndSwap(h.tenure, before.tenure)
		s.hosted.CompareAndSwap(h, before.hosted)
		s.sharing.CompareAndSwap(h, before.sharing)
		listener.Close()
		cancel()
		return nil, err
	}
	h.stopControl = stopControl
	// A server that asked this window to hand the folder over as the channel opened keeps it draining.
	s.control.ready()
	go func() {
		defer close(h.served)
		if err := h.http.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Warn().Err(err).Msg("The listener this window shares its sessions on stopped")
		}
	}()
	log.Info().Str("address", h.address).Str("settings", s.config.Dir()).
		Msg("This window hosts the sessions of its settings folder for the other terminals of this computer")
	return h, nil
}

// Hosting returns the publication of this window's in-process server, or nil while this process publishes none.
func (s *Server) Hosting() *Hosted {
	return s.hosted.Load()
}

// listenLoopback listens on a free port of this computer's loopback interface, IPv4 first.
// It takes the port for itself alone where the system lets another account share a bound port (exclusive), so no other process can
// bind the same address while the window listens.
func listenLoopback(ctx context.Context) (net.Listener, error) {
	config := net.ListenConfig{Control: exclusive}
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err == nil {
		return listener, nil
	}
	if six, sixErr := config.Listen(ctx, "tcp", "[::1]:0"); sixErr == nil {
		return six, nil
	}
	return nil, err
}

// Address returns the loopback address the window listens on.
func (h *Hosted) Address() string {
	return h.address
}

// Since returns when the window started hosting.
func (h *Hosted) Since() time.Time {
	return h.since
}

// Attached returns how many terminals follow this window as their host now.
func (h *Hosted) Attached() int {
	return h.tenure.Followers()
}

// Yielded is closed when a server starting for the settings folder asked this window to hand the folder over. The window let go of
// the control channel then, so new terminals attach to that server, and it keeps serving itself and the terminals already attached to
// it until it closes: the sessions it created stay writable for them, which they would not be on the server while this window lives.
func (h *Hosted) Yielded() <-chan struct{} {
	return h.yielded
}

// Closed is closed when Close starts.
func (h *Hosted) Closed() <-chan struct{} {
	return h.closed
}

// Publishing reports whether the window still publishes the folder: no server took it over, and neither Leave, Drop nor Close ran.
func (h *Hosted) Publishing() bool {
	select {
	case <-h.yielded:
		return false
	case <-h.dropped:
		return false
	case <-h.closed:
		return false
	default:
		return !h.left.Load()
	}
}

// yield hands the folder over to the server that asked. The control channel closes once the answer is written, before the connection
// that asked does, so the server opens it the moment it reads the end of that connection. The terminals attached here stay until this
// window closes.
func (h *Hosted) yield() {
	h.yielding.Do(func() {
		if h.s.hosted.CompareAndSwap(h, nil) {
			h.s.control.set(StateDraining)
		}
		close(h.yielded)
	})
}

// Drop stops publishing at once while the process goes on, as when the window moves to another server: it closes the control channel
// and then tells the attached terminals, so they find the folder free when they look for its next host. Close finishes the rest.
func (h *Hosted) Drop() {
	h.dropping.Do(func() {
		close(h.dropped)
		h.stopControl()
		select {
		case <-h.yielded:
			// A server took the folder over from this window.
			h.tenure.end(true)
		default:
			h.tenure.end(false)
		}
	})
}

// Leave tells the terminals attached to this window that it stops hosting the folder, and answers the control channel as draining, so
// a terminal that looks for the folder's host waits for this window to finish closing instead of attaching to it. Nothing closes yet:
// the folder stays this window's until Close, so the next host finds no session of this window still owned by it. After a server took
// the folder over, the terminals would attach to that server at once, so they hear it only at Close, when this window holds none of
// its sessions any more.
func (h *Hosted) Leave() {
	h.leaving.Do(func() {
		select {
		case <-h.yielded:
			return
		default:
		}
		h.left.Store(true)
		if h.s.hosted.Load() == h {
			h.s.control.set(StateDraining)
		}
		h.tenure.end(false)
	})
}

// Drain notifies attached terminals that hosting is ending, waits up to hostGrace for followers to disconnect, cancels active listener
// requests, shuts down the HTTP listener and revokes unredeemed tickets while keeping the control channel open in draining state until
// Close runs.
func (h *Hosted) Drain() {
	h.draining.Do(func() {
		close(h.closed)
		h.s.tickets.CompareAndSwap(h.tickets, nil)
		h.tickets.Revoke()
		select {
		case <-h.yielded:
			h.tenure.end(true)
		default:
			h.Leave()
		}
		waited, stop := context.WithTimeout(context.Background(), hostGrace)
		h.tenure.settle(waited)
		stop()
		// Clear the advertised address before shutting down the listener so later dials do not pass vouched.
		h.drained.Store(true)
		h.cancel()
		shut, done := context.WithTimeout(context.Background(), hostGrace)
		if err := h.http.Shutdown(shut); err != nil {
			h.http.Close()
		}
		done()
		<-h.served
		h.s.tenure.CompareAndSwap(h.tenure, nil)
		h.s.sharing.CompareAndSwap(h, nil)
		log.Info().Str("address", h.address).Msg("This window stopped hosting the sessions of its settings folder")
	})
}

// Close stops hosting by closing the control channel so the next terminal finds the folder free and draining attached clients and the
// HTTP listener if Drain has not run yet.
func (h *Hosted) Close() {
	h.closing.Do(func() {
		h.Drop()
		h.Drain()
		h.s.hosted.CompareAndSwap(h, nil)
	})
}

// yield answers VerbYield: a window that hosts the folder hands it over to the server that asks, and a server never yields. Only a
// server of this settings folder may ask: the peer is a verified process of this account, and the process the operating system
// recorded for its end of the connection is live and registered in this account's process registry as a server of this folder, which
// only a process started to serve it is. A window or a command of the same person never takes the folder from the window that hosts it.
func (s *Server) yield(peer Peer) (any, error) {
	hosted := s.hosted.Load()
	switch {
	case peer.Subject == "":
		return nil, errors.New("Only a verified process of this account may take this settings folder over.")
	case !s.serverPeer(peer.PID):
		return nil, errors.New("Only an icebath server of this settings folder may take it over from the window that hosts it.")
	case hosted == nil:
		return nil, errors.New("A server serves this settings folder and keeps it. Stop that server before starting another one.")
	}
	hosted.yield()
	return struct{}{}, nil
}

// serverPeer reports whether pid is a live icebath server of this settings folder other than this process.
func (s *Server) serverPeer(pid int) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	return slices.ContainsFunc(install.OfSettings(install.Processes(), s.config.Dir()), func(p install.Process) bool {
		return p.PID == pid && p.Purpose == install.Server
	})
}

// takenError refuses a server the folder that a terminal window hosts and did not hand over. It counts as ErrControlConflict.
type takenError struct {
	text string
}

func (e *takenError) Error() string {
	return e.text
}

func (e *takenError) Is(target error) bool {
	return target == ErrControlConflict
}

// takeOver opens the control channel that a terminal window of this folder holds, once that window handed the folder over. The window
// closes the channel before it closes the connection that asked, so the channel is opened the moment that connection ends. A window
// that took the folder in between is asked as well, until yieldWait ends. A server that holds the channel, or a holder this process
// cannot identify, is never asked, and the conflict stands.
func (s *Server) takeOver(ctx context.Context) (func(), error) {
	dir := s.config.Dir()
	bounded, cancel := context.WithTimeout(ctx, yieldWait)
	defer cancel()
	asked := map[string]bool{}
	for {
		stop, err := s.startControl(ctx)
		if !errors.Is(err, ErrControlConflict) {
			return stop, err
		}
		var holder Identity
		if err := Query(ctx, dir, VerbIdentify, nil, &holder); err != nil || !holder.Window {
			return nil, ErrControlConflict
		}
		if asked[holder.Instance] {
			return nil, &takenError{text: fmt.Sprintf("The icebath window process %d still hosts this settings folder after it handed it "+
				"over to this server. Close that window, then start the server again.", holder.PID)}
		}
		asked[holder.Instance] = true
		log.Info().Int("window", holder.PID).Msg("Asking the icebath window that hosts this settings folder to hand it over to this server")
		if err := query(bounded, dir, VerbYield, nil, nil, true); err != nil {
			why := err.Error()
			switch {
			case ctx.Err() != nil:
				return nil, ctx.Err()
			case bounded.Err() != nil:
				why = "It did not let go of it in time."
			}
			return nil, &takenError{text: fmt.Sprintf("The icebath window process %d hosts this settings folder and did not hand it over "+
				"to this server. %s Close that window, then start the server again.", holder.PID, why)}
		}
	}
}
