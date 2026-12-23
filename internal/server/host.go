package server

import (
	"bytes"
	"context"
	"encoding/json"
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

	"github.com/lotekrelay/icebath/v2/internal/install"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// yieldWait bounds how long a starting server waits for the embedded server that hosts the settings folder to release the control
	// channel.
	yieldWait = 10 * time.Second
	// takeTries bounds how often in a row a starting server tries the control channel again because its holder let it go meanwhile.
	takeTries = 3
	// hostGrace bounds how long an embedded server that stops hosting waits for the clients attached to it to leave, and then for its
	// listener to finish the requests still open.
	hostGrace = 5 * time.Second
)

// Tenure is one stretch of this process hosting its settings folder for the other clients of this computer: as an icebath server, or as
// a program that runs an icebath server in its own process. It ends once, when the process stops hosting the folder.
type Tenure struct {
	// Embedded is set when a program that runs an icebath server in its own process hosts the folder through Host, rather than an
	// icebath server.
	Embedded bool
	// PID is the hosting process.
	PID int

	gone     chan struct{}
	ending   sync.Once
	replaced atomic.Bool

	mu sync.Mutex
	// followers counts the clients following the tenure, and alone is closed when that count falls to zero while someone waits.
	followers int
	alone     chan struct{}
}

// newTenure starts a tenure of this process, embedded when Host publishes the folder.
func newTenure(embedded bool) *Tenure {
	return &Tenure{Embedded: embedded, PID: os.Getpid(), gone: make(chan struct{})}
}

// Gone is closed once the tenure ends.
func (t *Tenure) Gone() <-chan struct{} {
	return t.gone
}

// Replaced reports whether an icebath server of the settings folder took the folder over from the embedded server that hosted it, which
// ended the tenure.
func (t *Tenure) Replaced() bool {
	return t.replaced.Load()
}

// Follow counts a client following the tenure until the returned function runs.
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

// Followers returns how many clients follow the tenure now.
func (t *Tenure) Followers() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.followers
}

// end ends the tenure once. replaced records that an icebath server took the folder over.
func (t *Tenure) end(replaced bool) {
	t.ending.Do(func() {
		t.replaced.Store(replaced)
		close(t.gone)
	})
}

// settle waits until no client follows the tenure any more, or ctx ends.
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

// Hosted is a program that runs an icebath server in its own process publishing that server to the other clients of this computer that
// use its settings folder. It publishes exactly what a server publishes: the folder's control channel, with the same file modes and peer
// checks, single-use tickets minted over it, and a listener that admits ticketed connections, bound to the address Embed named or to a
// loopback port. Another program opened on the folder then attaches to this server and shares its sessions instead of serving the
// folder a second time.
type Hosted struct {
	s       *Server
	tenure  *Tenure
	tickets *Tickets
	address string
	// The server password the listener accepts, empty when it admits tickets only
	password string
	since    time.Time
	http     *http.Server
	// stopControl closes the control channel, cancel ends the context of every request the listener serves, and served is closed
	// once the listener stopped serving.
	stopControl func()
	cancel      context.CancelFunc
	served      chan struct{}
	// yielded is closed when an icebath server starting for the folder asked this server to hand the folder over, dropped when Drop
	// closed the control channel, and closed when Close starts.
	yielded, dropped, closed chan struct{}
	// Features and PID from the server that took over, written before yielded closes and read only after
	successor    []string
	successorPID int
	// left is set once Leave told the attached clients that this server stops hosting, and drained once Drain stopped the listener.
	left     atomic.Bool
	drained  atomic.Bool
	yielding sync.Once
	leaving  sync.Once
	dropping sync.Once
	draining sync.Once
	closing  sync.Once
}

// Host publishes this process's server as the host of its settings folder for the other clients of this computer. It listens on the
// address Embed named, or on a free loopback port when Embed named none. It fails with ErrControlConflict when another process holds the
// folder's control channel: an icebath server, or a program that published first, which the caller attaches to instead. The publication
// lasts until Close, whatever happens to ctx, so the program decides when the next host may take the folder over.
func (s *Server) Host(ctx context.Context) (*Hosted, error) {
	// A publication that is closing still holds the control channel, so a new one conflicts with it until it is gone.
	if current := s.hosted.Load(); current != nil && current.Publishing() {
		return nil, errors.New("This server already hosts its settings folder.")
	}
	tickets, err := NewTickets(s.control.id(), s.config.Exists)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// The listener and the publication exist before the control channel opens, so whoever reaches the channel finds an embedded server
	// with its address, and a server starting at the same moment is answered as an embedded server that hands the folder over.
	listen := s.listen()
	listener, err := listenHost(life, listen)
	if err != nil {
		cancel()
		if listen != "" {
			return nil, fmt.Errorf("The icebath server could not listen on %s for the other programs of this computer: %w. Stop the "+
				"process using that address, or give the server another address to listen on.", listen, httpx.Unaddressed(err))
		}
		return nil, fmt.Errorf("The icebath server could not open a loopback port for the other programs of this computer: %w.",
			httpx.Unaddressed(err))
	}
	// The server password stays the server's: without one, the listener admits tickets only.
	password := s.config.GetString(serverconfig.Token)
	token := password
	if token == "" {
		token = strs.Random(32)
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	h := &Hosted{s: s, tenure: newTenure(true), tickets: tickets, address: listener.Addr().String(), password: password,
		since: time.Now(), cancel: cancel, served: make(chan struct{}), yielded: make(chan struct{}), dropped: make(chan struct{}),
		closed: make(chan struct{})}
	h.http = &http.Server{
		Handler:           s.handler(token),
		Protocols:         protocols,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: streamsMost},
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return life },
		// Each connection gets its own link, so the ticket redeemed on it authenticates the connection's later requests.
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context { return linked(ctx) },
	}
	tickets.embedded = h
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
	// A server that asked this one to hand the folder over as the channel opened keeps it draining.
	s.control.ready()
	go func() {
		defer close(h.served)
		if err := h.http.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Warn().Err(err).Msg("The listener this embedded server shares its sessions on stopped")
		}
	}()
	log.Info().Str("address", h.address).Str("settings", s.config.Dir()).
		Msg("This embedded server started hosting its settings folder for the other clients of this computer")
	return h, nil
}

// Hosting returns the publication Host made of this embedded server, or nil while this process publishes none.
func (s *Server) Hosting() *Hosted {
	return s.hosted.Load()
}

// listenHost opens the listener of a publication: on listen when it is not empty, and otherwise on a free port of this computer's
// loopback interface, IPv4 first. It takes the port for itself alone where the system lets another account share a bound port
// (exclusive), so no other process can bind the same address while the embedded server listens.
func listenHost(ctx context.Context, listen string) (net.Listener, error) {
	config := net.ListenConfig{Control: exclusive}
	if listen != "" {
		return config.Listen(ctx, "tcp", listen)
	}
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err == nil {
		return listener, nil
	}
	if six, sixErr := config.Listen(ctx, "tcp", "[::1]:0"); sixErr == nil {
		return six, nil
	}
	return nil, err
}

// Address returns the address the embedded server listens on for the other clients of this computer.
func (h *Hosted) Address() string {
	return h.address
}

// Since returns when the embedded server started hosting.
func (h *Hosted) Since() time.Time {
	return h.since
}

// Attached returns how many clients follow this embedded server as their host now.
func (h *Hosted) Attached() int {
	return h.tenure.Followers()
}

// Yielded is closed when an icebath server starting for the settings folder asked this embedded server to hand the folder over. The
// program let go of the control channel then, so new clients attach to that server, and it keeps serving itself and the clients already
// attached to it until it closes: the sessions it created stay writable for them, which they would not be on that server while this
// program lives.
func (h *Hosted) Yielded() <-chan struct{} {
	return h.yielded
}

// SuccessorOffers reports whether the server that took over advertised feature.
func (h *Hosted) SuccessorOffers(feature string) bool {
	select {
	case <-h.yielded:
		return slices.Contains(h.successor, feature)
	default:
		return false
	}
}

// Closed is closed when Close starts.
func (h *Hosted) Closed() <-chan struct{} {
	return h.closed
}

// Publishing reports whether the program still publishes the folder: no icebath server took it over, and neither Leave, Drop nor Close
// ran.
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
// that asked does, so the server opens it the moment it reads the end of that connection. The clients attached here stay until this
// publication closes.
func (h *Hosted) yield(features []string, pid int) {
	h.yielding.Do(func() {
		if h.s.hosted.CompareAndSwap(h, nil) {
			h.s.control.set(StateDraining)
		}
		h.successor, h.successorPID = features, pid
		close(h.yielded)
	})
}

// Successor returns the takeover server's PID, or 0 if none has taken over.
func (h *Hosted) Successor() int {
	select {
	case <-h.yielded:
		return h.successorPID
	default:
		return 0
	}
}

// Drop stops publishing at once while the program goes on, as when it moves to another server: it closes the control channel and then
// tells the attached clients, so they find the folder free when they look for its next host. Close finishes the rest.
func (h *Hosted) Drop() {
	h.dropping.Do(func() {
		close(h.dropped)
		h.stopControl()
		select {
		case <-h.yielded:
			// An icebath server took the folder over from this embedded server.
			h.tenure.end(true)
		default:
			h.tenure.end(false)
		}
	})
}

// Leave tells the clients attached to this embedded server that it stops hosting the folder, and answers the control channel as
// draining, so a client that looks for the folder's host waits for this server to finish closing instead of attaching to it. Nothing
// closes yet: the folder stays this program's until Close, so the next host finds no session of this program still owned by it. After an
// icebath server took the folder over, the clients would attach to that server at once, so they hear it only at Close, when this program
// holds none of its sessions any more.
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

// Drain tells the attached clients that hosting is ending, waits up to hostGrace for them to leave, cancels the requests the listener
// still serves, shuts the listener down and revokes unredeemed tickets, while the control channel stays open and draining until Close
// runs.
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
		log.Info().Str("address", h.address).Msg("This embedded server stopped hosting its settings folder")
	})
}

// Close stops hosting: it closes the control channel so the next client finds the folder free, and drains the attached clients and the
// listener if Drain has not run yet.
func (h *Hosted) Close() {
	h.closing.Do(func() {
		h.Drop()
		h.Drain()
		h.s.hosted.CompareAndSwap(h, nil)
	})
}

// yieldRequest is the parameter object for VerbYield: the features offered by the server taking over the folder.
type yieldRequest struct {
	Features []string `json:"features,omitempty"`
}

// yield handles VerbYield: an embedded server that hosts the settings folder through Host hands it over to an icebath server that starts
// for it, and a server that serves the folder itself never yields. Only a verified same-account peer registered as an icebath server of
// this folder can ask for the hand-over: the icebath program, or a program that runs a dedicated embedded server. A program that runs any
// other embedded server publishes the folder only while nobody holds it, so it never takes it over.
func (s *Server) yield(peer Peer, params json.RawMessage) (any, error) {
	hosted := s.hosted.Load()
	switch {
	case peer.Subject == "":
		return nil, errors.New("Only a verified process running under this account can take over this settings folder.")
	case peer.Agent:
		return nil, errors.New("A server started by the agent cannot take over this settings folder. Start the server from a terminal you " +
			"opened yourself.")
	case !s.serverPeer(peer.PID):
		return nil, errors.New("Only an icebath server of this settings folder can take it over from the program that hosts it.")
	case hosted == nil:
		return nil, errors.New("An icebath server already owns this settings folder. Stop that server before starting another one.")
	}
	var request yieldRequest
	if trimmed := bytes.TrimSpace(params); len(trimmed) > 0 {
		if !bytes.HasPrefix(trimmed, []byte{'{'}) || strict(trimmed, &request) != nil {
			return nil, errors.New("The hand-over request may include only a list of features.")
		}
	}
	hosted.yield(request.Features, peer.PID)
	return struct{}{}, nil
}

// serverPeer reports whether pid is a live icebath server of this settings folder other than this process that keeps the folder as the
// icebath program does: the icebath program, or a program that runs a dedicated embedded server (install.Process.Keeps).
func (s *Server) serverPeer(pid int) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	return slices.ContainsFunc(install.OfSettings(install.Processes(), s.config.Dir()), func(p install.Process) bool {
		return p.PID == pid && p.Keeps()
	})
}

// takenError reports that the program that hosts the settings folder did not hand it over. It matches ErrControlConflict.
type takenError struct {
	text string
}

func (e *takenError) Error() string {
	return e.text
}

func (e *takenError) Is(target error) bool {
	return target == ErrControlConflict
}

// takeOver asks the embedded server that hosts the settings folder to release the control channel and opens the channel again, until
// yieldWait expires. A server that serves the folder itself, and a holder that cannot be identified, are left alone, so
// ErrControlConflict is returned. The holder is given the whole of yieldWait to say who it is, as it is to hand the folder over, so a
// program that answers slowly on a busy computer is not taken for a server that keeps the folder.
func (s *Server) takeOver(ctx context.Context) (func(), error) {
	dir := s.config.Dir()
	bounded, cancel := context.WithTimeout(ctx, yieldWait)
	defer cancel()
	asked := map[string]bool{}
	freed := 0
	for {
		stop, err := s.startControl(ctx)
		if !errors.Is(err, ErrControlConflict) {
			return stop, err
		}
		var holder Identity
		err = Query(bounded, dir, VerbIdentify, nil, &holder)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, ErrControlAbsent) && freed < takeTries && bounded.Err() == nil:
			// The holder let the folder go since the channel was tried, so the next try takes it.
			freed++
			continue
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
			return nil, &takenError{text: fmt.Sprintf("The process that holds this settings folder did not say within %s which server it "+
				"runs, so this server did not take the folder over. Stop that process, then start the server again.", yieldWait)}
		case err != nil, !holder.Embedded:
			return nil, ErrControlConflict
		}
		if asked[holder.Instance] {
			return nil, &takenError{text: fmt.Sprintf("The program process %d that runs an icebath server still hosts this settings "+
				"folder after it was asked to hand it over. Stop that program, then start the server again.", holder.PID)}
		}
		asked[holder.Instance] = true
		log.Info().Int("pid", holder.PID).Msg("Asking the program that hosts this settings folder with an embedded server to hand it over")
		request := yieldRequest{Features: s.offered().Features}
		if err := query(bounded, dir, VerbYield, request, nil, true); err != nil {
			why := err.Error()
			switch {
			case ctx.Err() != nil:
				return nil, ctx.Err()
			case bounded.Err() != nil:
				why = "It did not release the folder in time."
			}
			return nil, &takenError{text: fmt.Sprintf("The program process %d that runs an icebath server hosts this settings folder and "+
				"did not hand it over. %s Stop that program, then start the server again.", holder.PID, why)}
		}
	}
}
