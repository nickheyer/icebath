package server_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalserver "github.com/nickheyer/icebath/v2/internal/terminal/server"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

func sudoClientForWindow(srv *server.Server, windowID string) terminalv1connect.SudoServiceClient {
	interceptor := connect.ClientInterceptor(func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			if info, ok := connect.CallInfoForClientContext(ctx); ok {
				info.RequestHeader().Set(server.WindowHeader, windowID)
			}
			return next(ctx, spec)
		}
	})
	conn := connect.NewClient(connectinprocess.New(srv.Services()), interceptor)
	return terminalv1connect.NewSudoServiceClient(conn)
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
