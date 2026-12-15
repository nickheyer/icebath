package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	statusconfig "github.com/nickheyer/icebath/v2/internal/status/config"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

type staticStatusReg []status.Section

func (s staticStatusReg) Sections(context.Context, status.Ask) []status.Section {
	return s
}

func setupStatusServer(t *testing.T, ownWindow []status.Section) (*server.Server, *config.Config, *status.Status, *windows) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	su := status.New(cfg)
	if len(ownWindow) > 0 {
		su.Register(status.Window(staticStatusReg(ownWindow)))
	}
	srv := server.New(cfg)
	asked := register(srv, cfg, su)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Close()
		cfg.Close()
	})
	return srv, cfg, su, asked
}

// waitStatusWindow waits until the in-process Asks stream finishes registering on the server.
// Unlike HTTP, connectinprocess does not block Asks() on server SendHeaders().
func waitStatusWindow(t *testing.T, w *windows, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !w.asks.Listening(id) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for status Asks stream registration for window %s", id)
		}
		time.Sleep(time.Millisecond)
	}
}

func startFakeStatusWindow(t *testing.T, w *windows, win *client.Window, conn *connect.Client, handle func(ask *statusv1.Ask) *statusv1.AnswerRequest) {
	t.Helper()
	winClient := statusv1connect.NewStatusWindowServiceClient(conn)
	ctx, cancel := context.WithCancel(t.Context())
	stream, err := winClient.Asks(ctx, &statusv1.AsksRequest{})
	if err != nil {
		cancel()
		t.Fatalf("open status Asks stream: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer stream.Close()
		for {
			ask, err := stream.Receive()
			if err != nil {
				return
			}
			if ask.GetEnded() {
				continue
			}
			if answer := handle(ask); answer != nil {
				_, _ = winClient.Answer(ctx, answer)
			}
		}
	}()
	waitStatusWindow(t, w, win.ID())
	t.Cleanup(func() {
		cancel()
		stream.Close()
		<-done
	})
}

func findSection(sections []*statusv1.Section, name string) *statusv1.Section {
	for _, s := range sections {
		if s.GetName() == name {
			return s
		}
	}
	return nil
}

func TestStatusWindowBrokenErrorLateAndStandardRefusal(t *testing.T) {
	t.Run("window broken count appears in Report.Left", func(t *testing.T) {
		srv, _, _, asked := setupStatusServer(t, nil)
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		startFakeStatusWindow(t, asked, win, conn, func(ask *statusv1.Ask) *statusv1.AnswerRequest {
			return &statusv1.AnswerRequest{
				Id:     ask.GetId(),
				Broken: 1,
				Sections: []*statusv1.Section{{
					Name:   "app",
					Title:  "This app",
					Order:  135,
					Window: true,
					Rows:   []*statusv1.Row{{Label: "Keys", Value: "OK"}},
				}},
			}
		})

		resp, err := statusv1connect.NewStatusServiceClient(conn).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
		if err != nil {
			t.Fatalf("Report failed: %v", err)
		}
		if resp.GetBroken() != 1 || resp.GetLeft() == "" {
			t.Fatalf("Report broken=%d left=%q, want broken=1 and non-empty left", resp.GetBroken(), resp.GetLeft())
		}
		if sec := findSection(resp.GetSections(), "app"); sec == nil {
			t.Fatalf("missing window 'app' section in %+v", resp.GetSections())
		}
	})

	t.Run("window error adds one broken", func(t *testing.T) {
		srv, _, _, asked := setupStatusServer(t, nil)
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		startFakeStatusWindow(t, asked, win, conn, func(ask *statusv1.Ask) *statusv1.AnswerRequest {
			return &statusv1.AnswerRequest{Id: ask.GetId(), Error: "window status failed"}
		})

		resp, err := statusv1connect.NewStatusServiceClient(conn).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
		if err != nil {
			t.Fatalf("Report failed: %v", err)
		}
		if resp.GetBroken() != 1 || resp.GetLeft() == "" {
			t.Fatalf("Report broken=%d left=%q, want broken=1", resp.GetBroken(), resp.GetLeft())
		}
	})

	t.Run("silent window past deadline adds one late", func(t *testing.T) {
		srv, cfg, _, asked := setupStatusServer(t, nil)
		if err := cfg.Set(statusconfig.Timeout, time.Second); err != nil {
			t.Fatal(err)
		}
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		startFakeStatusWindow(t, asked, win, conn, func(*statusv1.Ask) *statusv1.AnswerRequest {
			return nil
		})

		resp, err := statusv1connect.NewStatusServiceClient(conn).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
		if err != nil {
			t.Fatalf("Report failed: %v", err)
		}
		if resp.GetLate() != 1 || resp.GetLeft() == "" {
			t.Fatalf("Report late=%d left=%q, want late=1", resp.GetLate(), resp.GetLeft())
		}
	})

	t.Run("standard section name from window is refused and counted broken", func(t *testing.T) {
		srv, _, _, asked := setupStatusServer(t, nil)
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		startFakeStatusWindow(t, asked, win, conn, func(ask *statusv1.Ask) *statusv1.AnswerRequest {
			return &statusv1.AnswerRequest{
				Id: ask.GetId(),
				Sections: []*statusv1.Section{{
					Name:   "models",
					Title:  "Models",
					Order:  20,
					Window: true,
					Rows:   []*statusv1.Row{{Label: "Spoof", Value: "injected"}},
				}},
			}
		})

		resp, err := statusv1connect.NewStatusServiceClient(conn).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
		if err != nil {
			t.Fatalf("Report failed: %v", err)
		}
		if resp.GetBroken() != 1 {
			t.Fatalf("Report broken=%d, want 1 for standard section name from window", resp.GetBroken())
		}
		if sec := findSection(resp.GetSections(), "models"); sec != nil {
			for _, row := range sec.GetRows() {
				if strings.Contains(row.GetValue(), "injected") {
					t.Fatalf("spoofed 'models' row leaked into report: %+v", row)
				}
			}
		}
	})
}

func TestOwnWindowSectionsOmittedWhenJoinedAndKeptWhenNot(t *testing.T) {
	srv, _, _, asked := setupStatusServer(t, []status.Section{{
		Name:  "app",
		Title: "This app",
		Order: 135,
		Rows:  []status.Row{{Label: "Owner", Value: "server-own"}},
	}})

	// Unjoined caller receives this process's own window sections.
	unjoined := client.InProcess(srv.Services, client.NewWindow("default"))
	resp, err := statusv1connect.NewStatusServiceClient(unjoined).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
	if err != nil {
		t.Fatalf("unjoined Report failed: %v", err)
	}
	ownSec := findSection(resp.GetSections(), "app")
	if ownSec == nil || len(ownSec.GetRows()) != 1 || ownSec.GetRows()[0].GetValue() != "server-own" {
		t.Fatalf("unjoined app section = %+v, want server-own", ownSec)
	}

	// Joined caller receives its own sections and omits this process's window sections.
	joinedWin := client.NewWindow("default")
	joined := client.InProcess(srv.Services, joinedWin)
	startFakeStatusWindow(t, asked, joinedWin, joined, func(ask *statusv1.Ask) *statusv1.AnswerRequest {
		return &statusv1.AnswerRequest{
			Id: ask.GetId(),
			Sections: []*statusv1.Section{{
				Name:   "app",
				Title:  "This app",
				Order:  135,
				Window: true,
				Rows:   []*statusv1.Row{{Label: "Owner", Value: "remote-window"}},
			}},
		}
	})
	resp, err = statusv1connect.NewStatusServiceClient(joined).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
	if err != nil {
		t.Fatalf("joined Report failed: %v", err)
	}
	remoteSec := findSection(resp.GetSections(), "app")
	if remoteSec == nil || len(remoteSec.GetRows()) != 1 || remoteSec.GetRows()[0].GetValue() != "remote-window" {
		t.Fatalf("joined app section = %+v, want remote-window only", remoteSec)
	}
}
