package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/nickheyer/icebath/v2/internal/browser"
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	browsertools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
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
	(&service{config: cfg, browser: b, host: host}).Mount(services)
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
