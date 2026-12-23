package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	browsertools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
)

// hostable starts an in-process BrowserService for a fresh default profile whose hosted tenant setting is known, and returns its client
// and the settings.
func hostable(t *testing.T) (browserv1connect.BrowserServiceClient, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	terminalconfig.Register(cfg, nil)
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
	return browserv1connect.NewBrowserServiceClient(connect.NewClient(connectinprocess.New(services))), cfg
}

// TestClosingYourBrowserAgainAnswersOnce verifies that a CloseProfile request sent again with the same request ID gets the first answer
// without closing anything again, even once the profile became one that refuses it, and that another request ID and none run again.
func TestClosingYourBrowserAgainAnswersOnce(t *testing.T) {
	client, cfg := hostable(t)
	ctx := t.Context()
	closing := func(id string) (*browserv1.CloseProfileResponse, error) {
		return client.CloseProfile(ctx, &browserv1.CloseProfileRequest{Browser: "chrome", RequestId: id})
	}
	first, err := closing("request-a")
	if err != nil || first.GetMessage() == "" {
		t.Fatalf("the first CloseProfile = (%v, %v), want an answer saying what happened", first, err)
	}
	if err := cfg.Set(terminalconfig.HostedTenant, "tenant-a"); err != nil {
		t.Fatal(err)
	}
	again, err := closing("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("CloseProfile sent again with its request ID = (%v, %v), want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := closing(id); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("CloseProfile with request ID %q for a hosted profile = %v, want it run again and refused", id, err)
		}
	}
}

// TestACodeSentAgainReachesTheVaultOnce verifies that a one-time code sent again with the same request ID is accepted as the first one was
// and reaches the waiting browser vault once, and that the same code with another request ID, and with none, is answered as a new request.
func TestACodeSentAgainReachesTheVaultOnce(t *testing.T) {
	client, _, _, host := servedWithHost(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stream, err := client.Codes(ctx, &browserv1.CodesRequest{Session: "sess-once"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	asked := make(chan string, 2)
	go func() {
		for !host.Codes().Offered("default", "sess-once") {
			select {
			case <-ctx.Done():
				asked <- ""
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		code, _ := host.Codes().Ask(ctx, "default", "sess-once", "example.com", "SMS")
		asked <- code
	}()
	prompt, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	sending := func(id string) (*browserv1.CodeReply, error) {
		return client.Code(ctx, &browserv1.CodeRequest{Id: prompt.GetId(), Code: "246810", RequestId: id})
	}
	first, err := sending("request-a")
	if err != nil || !first.GetAccepted() {
		t.Fatalf("the first Code = (%v, %v), want it accepted", first, err)
	}
	if got := <-asked; got != "246810" {
		t.Fatalf("the vault got %q, want 246810", got)
	}
	again, err := sending("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("Code sent again with its request ID = (%v, %v), want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if reply, err := sending(id); err != nil || reply.GetAccepted() {
			t.Errorf("Code with request ID %q after the request ended = (%v, %v), want it run again and not accepted", id, reply, err)
		}
	}
}
