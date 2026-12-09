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

// token is a synthetic cloud browser key in a path segment: 40 characters that are no DevTools target id
const token = "k1e2y3s4e5c6r7e8t9p0a1t2h3t4o5k6e7n8x9y0"

// keys lists the synthetic keys the tests put into a browser address: a query key, a user info password and a path token
var keys = []string{"key-secret-a", "pass-secret-a", token}

// served returns a client of the browser service in this process, the browser tools behind it and the settings of a fresh default
// profile
func served(t *testing.T) (browserv1connect.BrowserServiceClient, *browsertools.Browser, *config.Config) {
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
	return browserv1connect.NewBrowserServiceClient(connect.NewClient(connectinprocess.New(services))), b, cfg
}

// connectTo asks the service to connect to the address and returns every event it sent, or the failure it ended with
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

// showsNoKey fails the test when the text shows one of the synthetic keys or leaves out the host
func showsNoKey(t *testing.T, what, text, host string) {
	t.Helper()
	for _, key := range keys {
		if strings.Contains(text, key) {
			t.Errorf("%s shows %s: %s", what, key, text)
		}
	}
	if !strings.Contains(text, host) {
		t.Errorf("%s does not give %s: %s", what, host, text)
	}
}

// Connect and Status give the browser address with the query key, the path token and the user info password masked: in the address and
// the note of a connection, in the status of a live attachment and of the address the settings keep, and in each refusal and failure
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
		t.Fatalf("the connection sent %v", events)
	}
	showsNoKey(t, "the connected address", events[0].GetConnected().GetUrl(), at)
	showsNoKey(t, "the connected note", events[0].GetConnected().GetNote(), at)
	status, err := client.Status(context.Background(), &browserv1.StatusRequest{})
	if err != nil || !status.GetConnected() {
		t.Fatalf("the status is %v: %v", status, err)
	}
	showsNoKey(t, "the status of the live attachment", status.GetUrl(), at)
	b.Attach(context.Background(), cfg, "", "")
	if status, err = client.Status(context.Background(), &browserv1.StatusRequest{}); err != nil || !status.GetConnected() {
		t.Fatalf("the status is %v: %v", status, err)
	}
	showsNoKey(t, "the status of the kept address", status.GetUrl(), at)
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
			t.Errorf("%s: the connection ended with %v, want the code %v", c.host, err, c.code)
			continue
		}
		showsNoKey(t, "the failure", failure.Error(), c.host)
	}
}
