package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	devicev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/device/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/device/v1/devicev1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

type testRPC struct {
	serverv1connect.UnimplementedServerServiceHandler
	devicev1connect.UnimplementedDeviceServiceHandler
	holdStream chan struct{}
}

func (r *testRPC) Mount(services *connect.Server) {
	serverv1connect.RegisterServerServiceHandler(services, r)
	devicev1connect.RegisterDeviceServiceHandler(services, r)
}

func (r *testRPC) Ping(context.Context, *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	return &serverv1.PingResponse{}, nil
}

func (r *testRPC) Hosting(ctx context.Context, _ *serverv1.HostingRequest, stream serverv1connect.ServerServiceHostingServerStream) error {
	if err := stream.Send(&serverv1.HostingEvent{}); err != nil {
		return err
	}
	if r.holdStream != nil {
		select {
		case <-r.holdStream:
		case <-ctx.Done():
		}
	}
	return nil
}

func (r *testRPC) Serve(_ context.Context, stream devicev1connect.DeviceServiceServeServerStream) error {
	if _, err := stream.Receive(); err != nil {
		return err
	}
	return stream.Send(&devicev1.ServeResponse{})
}

func hostedTestServer(t *testing.T, registrants ...server.Registrant) (string, server.Identity, *server.Hosted) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	for _, r := range registrants {
		srv.Register(r)
	}
	t.Cleanup(func() { srv.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Close)
	var identity server.Identity
	if err := server.Query(t.Context(), dir, server.VerbIdentify, nil, &identity); err != nil {
		t.Fatal(err)
	}
	return dir, identity, host
}

func h2cTransport(t *testing.T, dir string, identity server.Identity, tickets *ticketed) *http.Transport {
	t.Helper()
	transport := &http.Transport{Protocols: new(http.Protocols)}
	transport.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(transport.CloseIdleConnections)
	dial := vouched(dir, identity, nil)
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return tickets.track(conn), nil
	}
	return transport
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestConcurrentLocalCallsShareTicketRedemption(t *testing.T) {
	dir, identity, _ := hostedTestServer(t)
	tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
	transport := h2cTransport(t, dir, identity, tickets)
	tickets.next = transport

	target := "http://" + identity.Address + "/test"
	var group sync.WaitGroup
	var got [16]string
	for i := range got {
		group.Go(func() {
			token, err := tickets.ticket(t.Context(), target, false)
			if err != nil {
				t.Error(err)
			}
			got[i] = token
		})
	}
	group.Wait()
	for _, token := range got {
		if token == "" || token != got[0] {
			t.Fatal("concurrent callers did not share one authenticated connection")
		}
	}
	transport.CloseIdleConnections()
	if token, err := tickets.ticket(t.Context(), target, true); err != nil || token == "" || token == got[0] {
		t.Fatalf("reconnecting stream did not acquire a fresh ticket: %v", err)
	}
}

func TestRequestsSentWhileTheFirstAwaitsItsAnswerShareOneTicket(t *testing.T) {
	dir, identity, _ := hostedTestServer(t)
	tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
	transport := h2cTransport(t, dir, identity, tickets)

	const total = 16
	var mu sync.Mutex
	var recorded []string
	allSent := make(chan struct{})
	tickets.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodHead {
			return transport.RoundTrip(req)
		}
		mu.Lock()
		recorded = append(recorded, req.Header.Get(server.TicketHeader))
		n := len(recorded)
		if n == total {
			close(allSent)
		}
		mu.Unlock()
		resp, err := transport.RoundTrip(req)
		if n == 1 {
			<-allSent
		}
		return resp, err
	})

	client := &http.Client{Transport: tickets}
	target := "http://" + identity.Address + "/test"
	start := make(chan struct{})
	var group sync.WaitGroup
	for range total {
		group.Go(func() {
			<-start
			resp, err := client.Get(target)
			if err != nil {
				t.Errorf("GET failed: %v", err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				t.Errorf("GET answered 401 Unauthorized")
			}
		})
	}
	close(start)
	group.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != total {
		t.Fatalf("recorded %d requests, want %d", len(recorded), total)
	}
	distinct := map[string]struct{}{}
	for _, tok := range recorded {
		if tok == "" {
			t.Fatal("request carried empty ticket header")
		}
		distinct[tok] = struct{}{}
	}
	if len(distinct) != 1 {
		t.Fatalf("saw %d distinct ticket headers across %d concurrent requests, want 1", len(distinct), total)
	}
}

func TestTheTicketIsCachedAgainAfterConnectionsOverlap(t *testing.T) {
	dir, identity, _ := hostedTestServer(t)
	tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
	transport := h2cTransport(t, dir, identity, tickets)
	tickets.next = transport

	target := "http://" + identity.Address + "/test"
	first, err := tickets.ticket(t.Context(), target, false)
	if err != nil || first == "" {
		t.Fatalf("initial ticket = (%q, %v)", first, err)
	}
	var warm sync.WaitGroup
	for range 16 {
		warm.Go(func() {
			tok, err := tickets.ticket(t.Context(), target, false)
			if err != nil || tok != first {
				t.Errorf("cached ticket = (%q, %v), want %q", tok, err, first)
			}
		})
	}
	warm.Wait()

	transport.CloseIdleConnections()

	start := make(chan struct{})
	var group sync.WaitGroup
	for range 16 {
		group.Go(func() {
			<-start
			req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, target, nil)
			if err != nil {
				t.Error(err)
				return
			}
			resp, err := tickets.RoundTrip(req)
			if err != nil {
				t.Errorf("RoundTrip HEAD failed: %v", err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				t.Errorf("HEAD answered 401")
			}
		})
	}
	close(start)
	group.Wait()

	a, err := tickets.ticket(t.Context(), target, false)
	if err != nil || a == "" {
		t.Fatalf("first ticket after overlap = (%q, %v)", a, err)
	}
	b, err := tickets.ticket(t.Context(), target, false)
	if err != nil || b != a {
		t.Fatalf("second ticket after overlap = (%q, %v), want cached %q", b, err, a)
	}
}

func TestASecondLiveConnectionDoesNotTurnEveryCallIntoAMint(t *testing.T) {
	dir, identity, _ := hostedTestServer(t)
	tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
	tr1 := h2cTransport(t, dir, identity, tickets)
	tr2 := h2cTransport(t, dir, identity, tickets)

	var useSecond atomic.Bool
	var mu sync.Mutex
	seen := map[string]struct{}{}
	tickets.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if tok := req.Header.Get(server.TicketHeader); tok != "" {
			mu.Lock()
			seen[tok] = struct{}{}
			mu.Unlock()
		}
		if useSecond.Load() {
			return tr2.RoundTrip(req)
		}
		return tr1.RoundTrip(req)
	})

	target := "http://" + identity.Address + "/test"
	sendHead := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tickets.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip HEAD failed: %v", err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			t.Fatal("HEAD answered 401 Unauthorized")
		}
	}

	// Open and grant the first connection on tr1.
	sendHead()
	// Open and grant a second live connection on tr2 while tr1 remains open.
	useSecond.Store(true)
	sendHead()
	useSecond.Store(false)

	for range 50 {
		sendHead()
	}

	mu.Lock()
	distinct := len(seen)
	mu.Unlock()
	if distinct > 2 {
		t.Fatalf("saw %d distinct tickets across 50 calls with two live connections, want <= 2", distinct)
	}

	tickets.mu.Lock()
	liveCount := len(tickets.live)
	allGranted := liveCount == 2
	for _, granted := range tickets.live {
		if !granted {
			allGranted = false
		}
	}
	tickets.mu.Unlock()
	if !allGranted {
		t.Fatalf("expected 2 granted live connections, got count=%d live=%v", liveCount, tickets.live)
	}
}

func TestAConnectionThatAnswersUnauthorizedIsNotGranted(t *testing.T) {
	c1, c2 := net.Pipe()
	t.Cleanup(func() {
		c1.Close()
		c2.Close()
	})
	tickets := &ticketed{live: map[uint64]bool{}}
	tracked := tickets.track(c1).(*trackedConn)

	statuses := []int{http.StatusUnauthorized, http.StatusOK}
	call := 0
	tickets.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.GotConn != nil {
			trace.GotConn(httptrace.GotConnInfo{Conn: tracked})
		}
		code := statuses[call]
		call++
		return &http.Response{StatusCode: code, Body: http.NoBody, Request: req}, nil
	})

	tickets.mu.Lock()
	tickets.current = "cached-token"
	tickets.mu.Unlock()

	req1, _ := http.NewRequestWithContext(t.Context(), http.MethodHead, "http://127.0.0.1/test", nil)
	if _, _, err := tickets.send(req1, "cached-token"); err != nil {
		t.Fatal(err)
	}
	tickets.mu.Lock()
	grantedAfter401 := tickets.live[tracked.id]
	currentAfter401 := tickets.current
	tickets.mu.Unlock()
	if grantedAfter401 || currentAfter401 != "" {
		t.Fatalf("after 401: granted=%v current=%q, want false and empty", grantedAfter401, currentAfter401)
	}

	req2, _ := http.NewRequestWithContext(t.Context(), http.MethodHead, "http://127.0.0.1/test", nil)
	if _, _, err := tickets.send(req2, "fresh-token"); err != nil {
		t.Fatal(err)
	}
	tickets.mu.Lock()
	grantedAfter200 := tickets.live[tracked.id]
	tickets.mu.Unlock()
	if !grantedAfter200 {
		t.Fatal("after 200: connection was not marked granted")
	}
}

func TestTheTicketIsGivenUpOnlyWhenTheLastGrantedConnectionCloses(t *testing.T) {
	pipe := func() net.Conn {
		a, b := net.Pipe()
		t.Cleanup(func() {
			a.Close()
			b.Close()
		})
		return a
	}

	tickets := &ticketed{live: map[uint64]bool{}}
	connA := tickets.track(pipe()).(*trackedConn)
	connB := tickets.track(pipe()).(*trackedConn)
	tickets.answered(connA.id, http.StatusOK)
	tickets.answered(connB.id, http.StatusOK)

	tickets.mu.Lock()
	tickets.current = "kept-ticket"
	tickets.mu.Unlock()

	// Tracking a new ungranted connection while A and B are granted keeps current.
	_ = tickets.track(pipe()).(*trackedConn)
	if tickets.current != "kept-ticket" {
		t.Fatalf("tracking C while granted connections exist cleared current: %q", tickets.current)
	}

	// Dropping A keeps current because B is still granted.
	tickets.dropped(connA.id)
	if tickets.current != "kept-ticket" {
		t.Fatalf("dropping A while B is granted cleared current: %q", tickets.current)
	}

	// Dropping B clears current because no granted connection remains.
	tickets.dropped(connB.id)
	if tickets.current != "" {
		t.Fatalf("dropping last granted connection B kept current: %q", tickets.current)
	}

	// Tracking a connection when nothing is granted clears current.
	tickets.mu.Lock()
	tickets.current = "unbacked-ticket"
	tickets.mu.Unlock()
	_ = tickets.track(pipe()).(*trackedConn)
	if tickets.current != "" {
		t.Fatalf("tracking when nothing is granted kept current: %q", tickets.current)
	}
}

func TestATicketIsKeptWhenTheTransportNamesNoConnection(t *testing.T) {
	dir, identity, _ := hostedTestServer(t)
	var probes atomic.Int32
	tickets := &ticketed{
		dir:      dir,
		identity: identity,
		live:     map[uint64]bool{},
		next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			probes.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
		}),
	}
	target := "http://" + identity.Address + "/test"
	first, err := tickets.ticket(t.Context(), target, false)
	if err != nil || first == "" {
		t.Fatalf("first ticket = (%q, %v)", first, err)
	}
	second, err := tickets.ticket(t.Context(), target, false)
	if err != nil || second != first {
		t.Fatalf("second ticket = (%q, %v), want %q", second, err, first)
	}
	if n := probes.Load(); n != 1 {
		t.Fatalf("probe count = %d, want 1", n)
	}
}

func TestSendJoinsTheCallersTrace(t *testing.T) {
	dir, identity, _ := hostedTestServer(t)
	tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
	tickets.next = h2cTransport(t, dir, identity, tickets)

	var fired atomic.Bool
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			fired.Store(true)
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "http://"+identity.Address+"/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tickets.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip failed: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if !fired.Load() {
		t.Fatal("caller httptrace GotConn hook did not fire")
	}
}

func TestAWindowKeepsOneConnection(t *testing.T) {
	hold := make(chan struct{})
	rpc := &testRPC{holdStream: hold}
	dir, _, _ := hostedTestServer(t, rpc)

	conn, _, transport, err := dialed(t.Context(), dir, NewWindow("default"))
	if err != nil {
		t.Fatalf("dialed failed: %v", err)
	}
	defer transport.release()

	client := serverv1connect.NewServerServiceClient(conn)
	const streamCount = 300
	streamCtx, cancelStreams := context.WithCancel(t.Context())
	defer cancelStreams()

	streams := make([]serverv1connect.ServerServiceHostingClientStream, streamCount)
	for i := range streams {
		s, err := client.Hosting(streamCtx, &serverv1.HostingRequest{})
		if err != nil {
			t.Fatalf("open stream %d: %v", i, err)
		}
		if _, err := s.Receive(); err != nil {
			t.Fatalf("initial event on stream %d: %v", i, err)
		}
		streams[i] = s
	}

	if _, err := client.Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatalf("unary Ping while %d streams open failed: %v", streamCount, err)
	}

	transport.mu.Lock()
	conns := transport.conns
	live := len(transport.live)
	transport.mu.Unlock()
	if conns != 1 || live != 1 {
		t.Fatalf("connections dialed=%d live=%d, want 1 and 1", conns, live)
	}

	close(hold)
	cancelStreams()
	for _, s := range streams {
		s.Close()
	}
}

func TestReleaseClosesTheJoinedConnection(t *testing.T) {
	dir, _, _ := hostedTestServer(t, &testRPC{})

	conn1, _, first, err := dialed(t.Context(), dir, NewWindow("default"))
	if err != nil {
		t.Fatalf("first dialed: %v", err)
	}
	conn2, _, second, err := dialed(t.Context(), dir, NewWindow("default"))
	if err != nil {
		t.Fatalf("second dialed: %v", err)
	}
	defer second.release()

	c1 := serverv1connect.NewServerServiceClient(conn1)
	c2 := serverv1connect.NewServerServiceClient(conn2)
	if _, err := c1.Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatalf("first Ping: %v", err)
	}
	if _, err := c2.Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatalf("second Ping: %v", err)
	}

	first.release()

	first.mu.Lock()
	firstLive, firstOpen := len(first.live), len(first.open)
	first.mu.Unlock()
	if firstLive != 0 || firstOpen != 0 {
		t.Fatalf("released transport still holds live=%d open=%d", firstLive, firstOpen)
	}

	second.mu.Lock()
	secondLive := len(second.live)
	secondGranted := secondLive == 1
	for _, granted := range second.live {
		if !granted {
			secondGranted = false
		}
	}
	second.mu.Unlock()
	if !secondGranted {
		t.Fatalf("second transport live=%d, want 1 granted connection", secondLive)
	}
	if _, err := c2.Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatalf("Ping on second connection after releasing first: %v", err)
	}
}

func TestAReleasedConnectionRefusesRequests(t *testing.T) {
	dir, _, _ := hostedTestServer(t, &testRPC{})

	conn, _, tr, err := dialed(t.Context(), dir, NewWindow("default"))
	if err != nil {
		t.Fatalf("dialed: %v", err)
	}
	c := serverv1connect.NewServerServiceClient(conn)
	if _, err := c.Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatalf("initial Ping: %v", err)
	}
	tr.mu.Lock()
	connsBefore := tr.conns
	tr.mu.Unlock()

	tr.release()

	_, err = c.Ping(t.Context(), &serverv1.PingRequest{})
	if !errors.Is(err, errReleased) {
		t.Fatalf("Ping after release err = %v, want errReleased", err)
	}
	tr.mu.Lock()
	connsAfter := tr.conns
	tr.mu.Unlock()
	if connsAfter != connsBefore {
		t.Fatalf("released transport dialed new connection: before=%d after=%d", connsBefore, connsAfter)
	}
}

func TestLocalReturnsARelease(t *testing.T) {
	dir, _, _ := hostedTestServer(t, &testRPC{})

	conn, _, release, err := Local(t.Context(), dir, NewWindow("default"))
	if err != nil {
		t.Fatalf("Local: %v", err)
	}
	if conn == nil || release == nil {
		t.Fatalf("Local returned nil conn (%v) or release (%v)", conn != nil, release != nil)
	}
	c := serverv1connect.NewServerServiceClient(conn)
	if _, err := c.Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatalf("Ping through Local: %v", err)
	}

	release()

	if _, err := c.Ping(t.Context(), &serverv1.PingRequest{}); !errors.Is(err, errReleased) {
		t.Fatalf("Ping after Local release err = %v, want errReleased", err)
	}
}

func dropOpen(transport *http.Transport, tickets *ticketed) {
	transport.CloseIdleConnections()
	tickets.mu.Lock()
	open := append([]*trackedConn(nil), tickets.open...)
	tickets.mu.Unlock()
	for _, conn := range open {
		conn.Close()
	}
}

func TestAStreamRefusedOnANewConnectionFailsAsUnavailable(t *testing.T) {
	dir, identity, _ := hostedTestServer(t, &testRPC{})
	tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
	transport := h2cTransport(t, dir, identity, tickets)

	var dropNext atomic.Bool
	tickets.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodHead && dropNext.CompareAndSwap(true, false) {
			dropOpen(transport, tickets)
		}
		return transport.RoundTrip(req)
	})

	target := "http://" + identity.Address + "/test"
	if _, err := tickets.ticket(t.Context(), target, false); err != nil {
		t.Fatalf("warm ticket: %v", err)
	}

	dropNext.Store(true)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, io.NopCloser(strings.NewReader("x")))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = nil
	resp, err := tickets.RoundTrip(req)
	if !errors.Is(err, errRedemption) || resp != nil {
		t.Fatalf("streaming RoundTrip after drop = (%v, %v), want (nil, errRedemption)", resp, err)
	}
	tickets.mu.Lock()
	current := tickets.current
	tickets.mu.Unlock()
	if current != "" {
		t.Fatalf("tickets.current = %q after stream refusal, want empty", current)
	}

	// Through a Connect client calling a bidi-streaming RPC, the refusal surfaces as CodeUnavailable and a retry succeeds.
	if _, err := tickets.ticket(t.Context(), target, false); err != nil {
		t.Fatalf("re-warm ticket: %v", err)
	}
	dropNext.Store(true)
	cc := connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: tickets}, "http://"+identity.Address))
	dev := devicev1connect.NewDeviceServiceClient(cc)

	callBidi := func() error {
		stream, err := dev.Serve(t.Context())
		if err != nil {
			return err
		}
		defer stream.Close()
		// A send reports io.EOF when the stream ended before it finished: the call failed, or the server answered and returned
		// first. Either way Receive says how the call went.
		if err := stream.Send(&devicev1.ServeRequest{}); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if err := stream.CloseSend(); err != nil {
			return err
		}
		_, err = stream.Receive()
		return err
	}

	if err := callBidi(); err == nil || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("first bidi call after drop err = %v (code %v), want CodeUnavailable", err, connect.CodeOf(err))
	}
	if err := callBidi(); err != nil {
		t.Fatalf("second bidi call failed: %v", err)
	}
}

func TestAStreamMintsAgainWhenItsConnectionClosedAfterTheProbe(t *testing.T) {
	dir, identity, _ := hostedTestServer(t)
	target := "http://" + identity.Address + "/test"

	// Close after the first two HEAD probes: third probe succeeds with a distinct third ticket.
	t.Run("recovers on third probe", func(t *testing.T) {
		tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
		transport := h2cTransport(t, dir, identity, tickets)
		var mu sync.Mutex
		var headTokens []string
		tickets.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := transport.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			if req.Method == http.MethodHead {
				mu.Lock()
				headTokens = append(headTokens, req.Header.Get(server.TicketHeader))
				n := len(headTokens)
				mu.Unlock()
				if n <= 2 {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					resp.Body = http.NoBody
					dropOpen(transport, tickets)
				}
			}
			return resp, nil
		})
		got, err := tickets.ticket(t.Context(), target, true)
		if err != nil || got == "" {
			t.Fatalf("ticket(streaming=true) = (%q, %v)", got, err)
		}
		if len(headTokens) != 3 {
			t.Fatalf("HEAD count = %d, want 3", len(headTokens))
		}
		if got != headTokens[2] || got == headTokens[0] || got == headTokens[1] {
			t.Fatalf("returned ticket %q did not match distinct third ticket %q", got, headTokens)
		}
	})

	// Closing after every HEAD probe fails after redemptions probes for streaming, but succeeds on first probe for non-streaming.
	t.Run("gives up after redemptions probes for streaming and keeps first for unary", func(t *testing.T) {
		tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
		transport := h2cTransport(t, dir, identity, tickets)
		var heads atomic.Int32
		tickets.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := transport.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			if req.Method == http.MethodHead {
				heads.Add(1)
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				resp.Body = http.NoBody
				dropOpen(transport, tickets)
			}
			return resp, nil
		})
		if _, err := tickets.ticket(t.Context(), target, true); !errors.Is(err, errRedemption) {
			t.Fatalf("always-closing streaming ticket err = %v, want errRedemption", err)
		}
		if n := heads.Load(); n != redemptions {
			t.Fatalf("streaming HEAD count = %d, want %d", n, redemptions)
		}

		heads.Store(0)
		tok, err := tickets.ticket(t.Context(), target, false)
		if err != nil || tok == "" {
			t.Fatalf("non-streaming ticket = (%q, %v)", tok, err)
		}
		if n := heads.Load(); n != 1 {
			t.Fatalf("non-streaming HEAD count = %d, want 1", n)
		}
	})
}

func TestRedemptionIsNotBoundToTheTicketWait(t *testing.T) {
	var seenDeadline time.Time
	var hasDeadline bool
	tickets := &ticketed{
		live: map[uint64]bool{},
		next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			seenDeadline, hasDeadline = req.Context().Deadline()
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
		}),
	}

	// Without a Window or caller deadline, the probe context carries no deadline.
	if _, err := tickets.redeemHost(context.Background(), "http://127.0.0.1/test", "tok"); err != nil {
		t.Fatal(err)
	}
	if hasDeadline {
		t.Fatalf("expected no deadline when window is nil, got %v", seenDeadline)
	}

	// With a Window configured for 40s, the probe deadline reflects the window wait rather than ticketWait.
	win := NewWindow("default")
	win.Waits(func() time.Duration { return 40 * time.Second }, nil)
	tickets.window = win
	before := time.Now()
	if _, err := tickets.redeemHost(context.Background(), "http://127.0.0.1/test", "tok"); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	if !hasDeadline {
		t.Fatal("expected deadline from window wait")
	}
	if left := seenDeadline.Sub(before); left <= ticketWait || seenDeadline.After(after.Add(40*time.Second)) {
		t.Fatalf("probe deadline offset = %v, want > %v and <= 40s", left, ticketWait)
	}

	// A shorter caller deadline takes precedence over the window wait.
	short := time.Now().Add(5 * time.Second)
	shortCtx, cancel := context.WithDeadline(context.Background(), short)
	defer cancel()
	if _, err := tickets.redeemHost(shortCtx, "http://127.0.0.1/test", "tok"); err != nil {
		t.Fatal(err)
	}
	if !hasDeadline || !seenDeadline.Equal(short) {
		t.Fatalf("short caller deadline = (%v, %v), want %v", seenDeadline, hasDeadline, short)
	}
}

func TestAUnaryCallRefusedOnANewConnectionIsSentAgain(t *testing.T) {
	dir, identity, _ := hostedTestServer(t, &testRPC{})
	tickets := &ticketed{dir: dir, identity: identity, live: map[uint64]bool{}}
	transport := h2cTransport(t, dir, identity, tickets)

	var dropNext atomic.Bool
	var mu sync.Mutex
	var postTokens []string
	tickets.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodHead {
			mu.Lock()
			postTokens = append(postTokens, req.Header.Get(server.TicketHeader))
			mu.Unlock()
			if dropNext.CompareAndSwap(true, false) {
				dropOpen(transport, tickets)
			}
		}
		return transport.RoundTrip(req)
	})

	target := "http://" + identity.Address + "/test"
	if _, err := tickets.ticket(t.Context(), target, false); err != nil {
		t.Fatalf("warm ticket: %v", err)
	}

	dropNext.Store(true)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader("replayable"))
	if err != nil {
		t.Fatal(err)
	}
	if req.GetBody == nil {
		t.Fatal("expected strings.Reader request to carry GetBody")
	}
	resp, err := tickets.RoundTrip(req)
	if err != nil {
		t.Fatalf("replayable RoundTrip failed: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		t.Fatalf("replayable POST still answered 401")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(postTokens) != 2 || postTokens[0] == "" || postTokens[1] == "" || postTokens[0] == postTokens[1] {
		t.Fatalf("POST tokens = %q, want 2 distinct non-empty tickets", postTokens)
	}
}
