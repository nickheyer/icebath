package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	browsertools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// token is a 40-character synthetic cloud browser path token (distinct from DevTools target IDs).
const token = "k1e2y3s4e5c6r7e8t9p0a1t2h3t4o5k6e7n8x9y0"

// keys lists synthetic secrets embedded in test URLs (query key, password, and path token).
var keys = []string{"key-secret-a", "pass-secret-a", token}

// served starts an in-process BrowserService server with a fresh default profile and returns its client, browser manager, and config.
func served(t *testing.T) (browserv1connect.BrowserServiceClient, *browsertools.Browser, *config.Config) {
	client, b, cfg, _ := servedWithHost(t)
	return client, b, cfg
}

// servedWithHost starts an in-process BrowserService server and also returns its browser host.
func servedWithHost(t *testing.T) (browserv1connect.BrowserServiceClient, *browsertools.Browser, *config.Config, *browser.Browser) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	host := browser.New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	b := browsertools.Register(&tools.Registry{}, &sessions.Registry{}, &profile.Registry{}, cfg, host, nil, nil, nil, nil)
	services := connect.NewServer()
	(&service{config: cfg, browser: b, host: host, verbs: &Verbs{browser: b, host: host}}).Mount(services)
	return browserv1connect.NewBrowserServiceClient(connect.NewClient(connectinprocess.New(services))), b, cfg, host
}

// connectTo calls Connect for address and collects all streamed events and any terminal error.
func connectTo(client browserv1connect.BrowserServiceClient, address string) ([]*browserv1.ConnectEvent, error) {
	stream, err := client.Connect(context.Background(), &browserv1.ConnectRequest{Url: address})
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var events []*browserv1.ConnectEvent
	for {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return events, nil
		}
		if err != nil {
			return events, err
		}
		events = append(events, event)
	}
}

// showsNoKey asserts that text masks all synthetic secrets and preserves host.
func showsNoKey(t *testing.T, what, text, host string) {
	t.Helper()
	for _, key := range keys {
		if strings.Contains(text, key) {
			t.Errorf("%s leaked secret %s: %s", what, key, text)
		}
	}
	if !strings.Contains(text, host) {
		t.Errorf("%s omitted host %s: %s", what, host, text)
	}
}

// TestConnectAndStatusShowNoKey verifies that Connect, Status, and errors mask secrets while preserving the host.
func TestConnectAndStatusShowNoKey(t *testing.T) {
	client, b, cfg := served(t)
	listening := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(listening.Close)
	at := strings.TrimPrefix(listening.URL, "http://")
	events, err := connectTo(client, "ws://user-a:pass-secret-a@"+at+"/devtools/browser/"+token+"?token=key-secret-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !events[0].GetConnected().GetConnected() {
		t.Fatalf("unexpected connect events: %v", events)
	}
	showsNoKey(t, "connected URL", events[0].GetConnected().GetUrl(), at)
	showsNoKey(t, "connected note", events[0].GetConnected().GetNote(), at)
	status, err := client.Status(context.Background(), &browserv1.StatusRequest{})
	if err != nil || !status.GetConnected() {
		t.Fatalf("Status() = (%v, %v), want connected", status, err)
	}
	showsNoKey(t, "live attachment status", status.GetUrl(), at)
	b.Attach(context.Background(), cfg, "", "")
	if status, err = client.Status(context.Background(), &browserv1.StatusRequest{}); err != nil || !status.GetConnected() {
		t.Fatalf("Status() = (%v, %v), want connected", status, err)
	}
	showsNoKey(t, "saved address status", status.GetUrl(), at)
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	for _, c := range []struct {
		address, host string
		code          connect.Code
	}{
		{"ftp://user-a:pass-secret-a@cloud.example/" + token + "?apiKey=key-secret-a", "cloud.example", connect.CodeInvalidArgument},
		{"ws://user-a:pass-secret-a@" + gone + "/devtools/browser/" + token + "?token=key-secret-a", gone, connect.CodeUnavailable},
	} {
		_, err := connectTo(client, c.address)
		failure, ok := errors.AsType[*connect.Error](err)
		if !ok || failure.Code() != c.code {
			t.Errorf("%s: got error %v, want code %v", c.host, err, c.code)
			continue
		}
		showsNoKey(t, "error message", failure.Error(), c.host)
	}
}

// TestCodesStreamSendsHeadersBeforeOfferingPrompts verifies Codes sends headers before registering the stream asker and delivers codes cleanly.
func TestCodesStreamSendsHeadersBeforeOfferingPrompts(t *testing.T) {
	client, _, _, host := servedWithHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := client.Codes(ctx, &browserv1.CodesRequest{Session: "sess-a"})
	if err != nil {
		t.Fatalf("Codes() failed: %v", err)
	}
	defer stream.Close()

	type askResult struct {
		code string
		err  error
	}
	asked := make(chan askResult, 1)
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			if host.Codes().Offered("default", "sess-a") {
				code, err := host.Codes().Ask(ctx, "default", "sess-a", "example.com", "SMS")
				asked <- askResult{code: code, err: err}
				return
			}
			if time.Now().After(deadline) {
				asked <- askResult{err: errors.New("timed out waiting for Codes offer")}
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	prompt, err := stream.Receive()
	if err != nil {
		t.Fatalf("stream.Receive() failed: %v", err)
	}
	if prompt.GetSite() != "example.com" || prompt.GetEnded() {
		t.Fatalf("unexpected prompt: %+v", prompt)
	}
	reply, err := client.Code(ctx, &browserv1.CodeRequest{Id: prompt.GetId(), Code: "654321"})
	if err != nil || !reply.GetAccepted() {
		t.Fatalf("Code() = (%+v, %v), want accepted", reply, err)
	}
	got := <-asked
	if got.err != nil || got.code != "654321" {
		t.Fatalf("Ask() = (%q, %v), want (\"654321\", nil)", got.code, got.err)
	}
	ended, err := stream.Receive()
	if err != nil || !ended.GetEnded() || ended.GetId() != prompt.GetId() {
		t.Fatalf("withdrawal event = (%+v, %v), want Ended=true for %q", ended, err, prompt.GetId())
	}
}

func servedWithServer(t *testing.T) (*server.Server, *browser.Browser) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	host := browser.New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	b := browsertools.Register(&tools.Registry{}, &sessions.Registry{}, &profile.Registry{}, cfg, host, nil, nil, nil, nil)
	srv := server.New(cfg)
	serverserver.Register(srv)
	Register(&srv.Registry, cfg, b, host, srv.Windows)
	t.Cleanup(func() {
		srv.Close()
		cfg.Close()
	})
	return srv, host
}

// TestCodesCapabilityGatingAndDowngrade verifies BrowserService advertises browser_code, enforces declared capabilities on Codes, and withdraws streams after a downgrade.
func TestCodesCapabilityGatingAndDowngrade(t *testing.T) {
	srv, host := servedWithServer(t)

	// Offers advertises canonical server.RequestBrowserCode.
	probeConn := client.InProcess(srv.Services, client.NewIdentity("default"))
	caps, err := serverv1connect.NewServerServiceClient(probeConn).Capabilities(t.Context(), &serverv1.CapabilitiesRequest{})
	if err != nil {
		t.Fatalf("Capabilities() failed: %v", err)
	}
	if !slices.Contains(caps.GetRequests(), server.RequestBrowserCode) {
		t.Fatalf("Capabilities.Requests = %v, want %q", caps.GetRequests(), server.RequestBrowserCode)
	}

	expectRefused := func(t *testing.T, declare *serverv1.DeclareRequest) {
		t.Helper()
		conn := client.InProcess(srv.Services, client.NewIdentity("default"))
		if _, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), declare); err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		stream, err := browserv1connect.NewBrowserServiceClient(conn).Codes(t.Context(), &browserv1.CodesRequest{Session: "sess-refused"})
		if err == nil {
			defer stream.Close()
			_, err = stream.Receive()
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("Codes() err = %v, want CodeFailedPrecondition", err)
		}
	}

	t.Run("server_requests false refuses Codes", func(t *testing.T) {
		expectRefused(t, &serverv1.DeclareRequest{ServerRequests: proto.Bool(false)})
	})

	t.Run("handled_requests omitting browser_code refuses Codes", func(t *testing.T) {
		expectRefused(t, &serverv1.DeclareRequest{HandledRequests: []string{server.RequestApproval}})
	})

	t.Run("server_requests true allows Codes", func(t *testing.T) {
		conn := client.InProcess(srv.Services, client.NewIdentity("default"))
		resp, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), &serverv1.DeclareRequest{ServerRequests: proto.Bool(true)})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Contains(resp.GetNegotiatedRequests(), server.RequestBrowserCode) {
			t.Fatalf("NegotiatedRequests = %v, want %q", resp.GetNegotiatedRequests(), server.RequestBrowserCode)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		browserClient := browserv1connect.NewBrowserServiceClient(conn)
		stream, err := browserClient.Codes(ctx, &browserv1.CodesRequest{Session: "sess-all"})
		if err != nil {
			t.Fatalf("Codes() failed: %v", err)
		}
		defer stream.Close()

		asked := make(chan string, 1)
		go func() {
			deadline := time.Now().Add(2 * time.Second)
			for !host.Codes().Offered("default", "sess-all") {
				if time.Now().After(deadline) {
					asked <- ""
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			code, _ := host.Codes().Ask(ctx, "default", "sess-all", "example.com", "SMS")
			asked <- code
		}()

		prompt, err := stream.Receive()
		if err != nil || prompt.GetSite() != "example.com" {
			t.Fatalf("prompt = (%+v, %v), want example.com", prompt, err)
		}
		reply, err := browserClient.Code(ctx, &browserv1.CodeRequest{Id: prompt.GetId(), Code: "112233"})
		if err != nil || !reply.GetAccepted() {
			t.Fatalf("Code() = (%+v, %v), want accepted", reply, err)
		}
		if got := <-asked; got != "112233" {
			t.Fatalf("Ask() = %q, want 112233", got)
		}
	})

	t.Run("explicit browser_code allowed and mid-stream downgrade withdraws stream", func(t *testing.T) {
		conn := client.InProcess(srv.Services, client.NewIdentity("default"))
		srvClient := serverv1connect.NewServerServiceClient(conn)
		browserClient := browserv1connect.NewBrowserServiceClient(conn)

		resp, err := srvClient.Declare(t.Context(), &serverv1.DeclareRequest{
			HandledRequests: []string{server.RequestBrowserCode},
		})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Equal(resp.GetNegotiatedRequests(), []string{server.RequestBrowserCode}) {
			t.Fatalf("NegotiatedRequests = %v, want [browser_code]", resp.GetNegotiatedRequests())
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		stream, err := browserClient.Codes(ctx, &browserv1.CodesRequest{Session: "sess-down"})
		if err != nil {
			t.Fatalf("Codes() failed: %v", err)
		}
		defer stream.Close()

		deadline := time.Now().Add(2 * time.Second)
		for !host.Codes().Offered("default", "sess-down") {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for Codes offer")
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Downgrade declaration to omit browser_code while the stream is open.
		resp, err = srvClient.Declare(t.Context(), &serverv1.DeclareRequest{
			HandledRequests: []string{server.RequestApproval},
		})
		if err != nil {
			t.Fatalf("downgrade Declare() failed: %v", err)
		}
		if slices.Contains(resp.GetNegotiatedRequests(), server.RequestBrowserCode) {
			t.Fatalf("NegotiatedRequests after downgrade = %v, should omit browser_code", resp.GetNegotiatedRequests())
		}

		// The downgraded stream closes and withdraws its offer.
		if _, err := stream.Receive(); !errors.Is(err, io.EOF) {
			t.Fatalf("stream.Receive() after downgrade = %v, want io.EOF", err)
		}
		if _, err := host.Codes().Ask(ctx, "default", "sess-down", "example.com", "SMS"); !errors.Is(err, browser.ErrNoAsker) {
			t.Fatalf("Ask() after downgrade err = %v, want ErrNoAsker", err)
		}
	})
}

// TestADowngradedWindowHandsItsShownCodeRequestOn verifies that a window which drops browser_code while it shows a one-time code request
// hands that request to the other window that offers the session, which collects the code for the waiting vault call.
func TestADowngradedWindowHandsItsShownCodeRequestOn(t *testing.T) {
	srv, host := servedWithServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type window struct {
		server  serverv1connect.ServerServiceClient
		browser browserv1connect.BrowserServiceClient
		prompts chan *browserv1.CodeAsk
	}
	open := func() *window {
		conn := client.InProcess(srv.Services, client.NewIdentity("default"))
		w := &window{server: serverv1connect.NewServerServiceClient(conn), browser: browserv1connect.NewBrowserServiceClient(conn),
			prompts: make(chan *browserv1.CodeAsk, 4)}
		if _, err := w.server.Declare(ctx, &serverv1.DeclareRequest{HandledRequests: []string{server.RequestBrowserCode}}); err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		stream, err := w.browser.Codes(ctx, &browserv1.CodesRequest{Session: "sess-shared"})
		if err != nil {
			t.Fatalf("Codes() failed: %v", err)
		}
		t.Cleanup(func() { stream.Close() })
		go func() {
			for {
				prompt, err := stream.Receive()
				if err != nil {
					return
				}
				if !prompt.GetEnded() {
					w.prompts <- prompt
				}
			}
		}()
		return w
	}
	older := open()
	// The offer is made when the server takes up the stream; the test's own deadline bounds the wait, never a shorter one of its own.
	for !host.Codes().Offered("default", "sess-shared") {
		select {
		case <-ctx.Done():
			t.Fatal("the first window's Codes offer was never made")
		case <-time.After(5 * time.Millisecond):
		}
	}
	newer := open()
	ask := func() chan string {
		asked := make(chan string, 1)
		go func() {
			code, err := host.Codes().Ask(ctx, "default", "sess-shared", "example.com", "SMS")
			if err != nil {
				code = "error: " + err.Error()
			}
			asked <- code
		}()
		return asked
	}
	// The newest offer is asked first, so a request the newer window shows proves that both windows' offers are in place before one
	// of them is withdrawn. A request that reaches the older window first came before the newer window's offer: it is answered there
	// and asked again.
	var asked chan string
	for shown := false; !shown; {
		asked = ask()
		select {
		case <-newer.prompts:
			shown = true
		case early := <-older.prompts:
			if reply, err := older.browser.Code(ctx, &browserv1.CodeRequest{Id: early.GetId(), Code: "000000"}); err != nil || !reply.GetAccepted() {
				t.Fatalf("Code() for the request that came before the newer window's offer = (%+v, %v), want accepted", reply, err)
			}
			<-asked
		case <-ctx.Done():
			t.Fatal("the newer window was never shown the code request")
		}
	}
	// The newer window drops browser_code while it shows the request, and the request moves to the older one.
	showing, other := newer, older
	if _, err := showing.server.Declare(ctx, &serverv1.DeclareRequest{HandledRequests: []string{server.RequestApproval}}); err != nil {
		t.Fatalf("downgrade Declare() failed: %v", err)
	}
	var moved *browserv1.CodeAsk
	select {
	case moved = <-other.prompts:
	case code := <-asked:
		t.Fatalf("Ask() ended with %q when the window showing it downgraded, want the request moved to the other window", code)
	case <-ctx.Done():
		t.Fatal("the remaining window was never shown the code request")
	}
	reply, err := other.browser.Code(ctx, &browserv1.CodeRequest{Id: moved.GetId(), Code: "445566"})
	if err != nil || !reply.GetAccepted() {
		t.Fatalf("Code() = (%+v, %v), want accepted", reply, err)
	}
	if got := <-asked; got != "445566" {
		t.Fatalf("Ask() = %q, want 445566", got)
	}
}
