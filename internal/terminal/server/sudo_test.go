package server_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalserver "github.com/lotekrelay/icebath/v2/internal/terminal/server"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

func connForWindow(srv *server.Server, windowID string) *connect.Client {
	interceptor := connect.ClientInterceptor(func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			if info, ok := connect.CallInfoForClientContext(ctx); ok {
				info.RequestHeader().Set(server.WindowHeader, windowID)
			}
			return next(ctx, spec)
		}
	})
	return connect.NewClient(connectinprocess.New(srv.Services()), interceptor)
}

func sudoClientForWindow(srv *server.Server, windowID string) terminalv1connect.SudoServiceClient {
	return terminalv1connect.NewSudoServiceClient(connForWindow(srv, windowID))
}

// TestSudoAnswerRequiresHoldingWindow verifies Answer from a window that does not hold the prompt's session returns
// Gone while keeping the prompt pending, and Answer from the holding window delivers the password.
func TestSudoAnswerRequiresHoldingWindow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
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

	const (
		holderWin = "0000000000000001"
		otherWin  = "0000000000000002"
	)
	tm := terminal.New(cfg, hooks.New(cfg))
	t.Cleanup(func() { _ = tm.Close() })
	tm.Holding(func(session string) string {
		if session == "sess-1" {
			return holderWin
		}
		return ""
	})

	srv := server.New(cfg)
	t.Cleanup(func() { srv.Close() })
	terminalserver.Register(srv, cfg, tm)

	events, stop := tm.SudoAsks("default", nil, func(ask terminal.SudoAsk) bool {
		return tm.SudoFor(holderWin, ask)
	})
	defer stop()

	done := make(chan string, 1)
	go func() {
		done <- tm.AskSudo(context.Background(), cfg, "sess-1", "apt-get install curl", nil)
	}()
	asked := <-events

	// Another window not holding sess-1 (and not attached) gets Gone and leaves the prompt waiting.
	otherClient := sudoClientForWindow(srv, otherWin)
	resp, err := otherClient.Answer(t.Context(), &terminalv1.AnswerSudoRequest{
		Profile:  "default",
		Id:       asked.Ask.ID,
		Password: "wrong-window-password",
	})
	if err != nil {
		t.Fatalf("other window Answer failed: %v", err)
	}
	if !resp.GetGone() {
		t.Fatal("non-holding window Answer returned Gone=false, want Gone=true")
	}
	select {
	case pw := <-done:
		t.Fatalf("prompt resolved unexpectedly (%q) from non-holding window", pw)
	case <-time.After(30 * time.Millisecond):
	}

	// The window holding sess-1 succeeds and delivers the password.
	holderClient := sudoClientForWindow(srv, holderWin)
	resp, err = holderClient.Answer(t.Context(), &terminalv1.AnswerSudoRequest{
		Profile:  "default",
		Id:       asked.Ask.ID,
		Password: "holder-password",
	})
	if err != nil {
		t.Fatalf("holding window Answer failed: %v", err)
	}
	if resp.GetGone() {
		t.Fatal("holding window Answer returned Gone=true, want Gone=false")
	}
	select {
	case pw := <-done:
		if pw != "holder-password" {
			t.Fatalf("AskSudo() = %q, want holder-password", pw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AskSudo did not return after holding window answered")
	}
}

func setupSudoCapabilityServer(t *testing.T) (*server.Server, *config.Config, *terminal.Terminal) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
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

	tm := terminal.New(cfg, hooks.New(cfg))
	t.Cleanup(func() { _ = tm.Close() })
	srv := server.New(cfg)
	t.Cleanup(func() { srv.Close() })
	serverserver.Register(srv)
	terminalserver.Register(srv, cfg, tm)
	return srv, cfg, tm
}

func TestSudoCapabilityGatingAndMidStreamDowngrade(t *testing.T) {
	srv, cfg, tm := setupSudoCapabilityServer(t)

	// Offers advertises canonical server.RequestSudo.
	probeConn := connForWindow(srv, "0000000000000010")
	caps, err := serverv1connect.NewServerServiceClient(probeConn).Capabilities(t.Context(), &serverv1.CapabilitiesRequest{})
	if err != nil {
		t.Fatalf("Capabilities() failed: %v", err)
	}
	if !slices.Contains(caps.GetRequests(), server.RequestSudo) {
		t.Fatalf("Capabilities.Requests = %v, want %q", caps.GetRequests(), server.RequestSudo)
	}

	expectRefused := func(t *testing.T, winID string, declare *serverv1.DeclareRequest) {
		t.Helper()
		conn := connForWindow(srv, winID)
		if _, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), declare); err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		stream, err := terminalv1connect.NewSudoServiceClient(conn).Asks(t.Context(), &terminalv1.SudoAsksRequest{Profile: "default"})
		if err == nil {
			defer stream.Close()
			_, err = stream.Receive()
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("Asks() err = %v, want CodeFailedPrecondition", err)
		}
	}

	t.Run("server_requests false refuses Asks", func(t *testing.T) {
		expectRefused(t, "0000000000000011", &serverv1.DeclareRequest{ServerRequests: proto.Bool(false)})
	})

	t.Run("handled_requests omitting sudo refuses Asks", func(t *testing.T) {
		expectRefused(t, "0000000000000012", &serverv1.DeclareRequest{HandledRequests: []string{server.RequestApproval}})
	})

	t.Run("server_requests true allows Asks", func(t *testing.T) {
		conn := connForWindow(srv, "0000000000000013")
		resp, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), &serverv1.DeclareRequest{ServerRequests: proto.Bool(true)})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Contains(resp.GetNegotiatedRequests(), server.RequestSudo) {
			t.Fatalf("NegotiatedRequests = %v, want %q", resp.GetNegotiatedRequests(), server.RequestSudo)
		}
		streamCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream, err := terminalv1connect.NewSudoServiceClient(conn).Asks(streamCtx, &terminalv1.SudoAsksRequest{
			Profile: "default",
			Shown:   []string{"sync-probe"},
		})
		if err != nil {
			t.Fatalf("Asks() failed: %v", err)
		}
		defer stream.Close()
		ev, err := stream.Receive()
		if err != nil || ev.GetSettled() != "sync-probe" {
			t.Fatalf("sync event = (%+v, %v), want settled sync-probe", ev, err)
		}
	})

	t.Run("explicit sudo allowed and mid-stream downgrade stops delivery", func(t *testing.T) {
		const winID = "0000000000000014"
		conn := connForWindow(srv, winID)
		srvClient := serverv1connect.NewServerServiceClient(conn)
		sudoClient := terminalv1connect.NewSudoServiceClient(conn)

		resp, err := srvClient.Declare(t.Context(), &serverv1.DeclareRequest{
			HandledRequests: []string{server.RequestSudo},
		})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Equal(resp.GetNegotiatedRequests(), []string{server.RequestSudo}) {
			t.Fatalf("NegotiatedRequests = %v, want [sudo]", resp.GetNegotiatedRequests())
		}

		streamCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream, err := sudoClient.Asks(streamCtx, &terminalv1.SudoAsksRequest{
			Profile: "default",
			Shown:   []string{"sync-probe"},
		})
		if err != nil {
			t.Fatalf("Asks() failed: %v", err)
		}
		defer stream.Close()
		ev, err := stream.Receive()
		if err != nil || ev.GetSettled() != "sync-probe" {
			t.Fatalf("sync event = (%+v, %v), want settled sync-probe", ev, err)
		}

		// While sudo is handled, prompts reach the window and Answer resolves them.
		done := make(chan string, 1)
		go func() {
			done <- tm.AskSudo(t.Context(), cfg, "sess-allow", "apt-get update", nil)
		}()
		asked, err := stream.Receive()
		if err != nil || asked.GetAsk() == nil {
			t.Fatalf("prompt event = (%+v, %v), want Ask", asked, err)
		}
		ans, err := sudoClient.Answer(t.Context(), &terminalv1.AnswerSudoRequest{
			Profile:  "default",
			Id:       asked.GetAsk().GetId(),
			Password: "ok-password",
		})
		if err != nil || ans.GetGone() {
			t.Fatalf("Answer() = (%+v, %v), want Gone=false", ans, err)
		}
		if pw := <-done; pw != "ok-password" {
			t.Fatalf("AskSudo() = %q, want ok-password", pw)
		}
		settled, err := stream.Receive()
		if err != nil || settled.GetSettled() != asked.GetAsk().GetId() {
			t.Fatalf("settled event = (%+v, %v), want settled %q", settled, err, asked.GetAsk().GetId())
		}

		// Downgrade declaration to omit sudo while the stream stays open.
		resp, err = srvClient.Declare(t.Context(), &serverv1.DeclareRequest{
			HandledRequests: []string{server.RequestApproval},
		})
		if err != nil {
			t.Fatalf("downgrade Declare() failed: %v", err)
		}
		if slices.Contains(resp.GetNegotiatedRequests(), server.RequestSudo) {
			t.Fatalf("NegotiatedRequests after downgrade = %v, should omit sudo", resp.GetNegotiatedRequests())
		}

		// Because no remaining listener handles sudo, AskSudo returns unheard immediately.
		unheard := make(chan string, 1)
		go func() {
			unheard <- tm.AskSudo(t.Context(), cfg, "sess-downgraded", "apt-get upgrade", nil)
		}()
		select {
		case pw := <-unheard:
			if pw != "" {
				t.Fatalf("AskSudo() after downgrade = %q, want empty", pw)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("AskSudo blocked after sole listener downgraded sudo capability")
		}
	})
}
