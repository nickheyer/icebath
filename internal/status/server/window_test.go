package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverserver "github.com/nickheyer/icebath/v2/internal/server/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	statusconfig "github.com/nickheyer/icebath/v2/internal/status/config"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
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

// waitStatusWindow waits without polling until the in-process Asks stream finishes registering on the server.
// Unlike HTTP, connectinprocess does not block Asks() on server SendHeaders().
func waitStatusWindow(t *testing.T, w *windows, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := w.asks.Await(ctx, id); err != nil {
		t.Fatalf("Await(%s) failed: %v", id, err)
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

func TestStatusWindowAwait(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	su := status.New(cfg)
	srv := server.New(cfg)
	await := Register(srv, cfg, su)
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

	if err := await(t.Context(), ""); !errors.Is(err, server.ErrNoWindow) {
		t.Fatalf("await(\"\") = %v, want ErrNoWindow", err)
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := await(canceledCtx, "0000000000000001"); !errors.Is(err, context.Canceled) {
		t.Fatalf("await(canceled) = %v, want context.Canceled", err)
	}

	win := client.NewWindow("default")
	conn := client.InProcess(srv.Services, win)
	waited := make(chan error, 1)
	go func() {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()
		waited <- await(ctx, win.ID())
	}()

	streamCtx, stopStream := context.WithCancel(t.Context())
	stream, err := statusv1connect.NewStatusWindowServiceClient(conn).Asks(streamCtx, &statusv1.AsksRequest{})
	if err != nil {
		stopStream()
		t.Fatalf("Asks() failed: %v", err)
	}
	defer func() {
		stopStream()
		stream.Close()
	}()

	if err := <-waited; err != nil {
		t.Fatalf("await returned error after Asks opened: %v", err)
	}
	if err := await(t.Context(), win.ID()); err != nil {
		t.Fatalf("await on already-open stream = %v, want nil", err)
	}
}

// working is a registrant with fixed running work for ServerService.Busy to total.
type working server.Work

func (working) Mount(*connect.Server) {}

func (w working) Busy(context.Context) server.Work { return server.Work(w) }

func TestStatusWindowCapabilityGatingDowngradeAndServerBusy(t *testing.T) {
	srv, _, _, asked := setupStatusServer(t, nil)
	serverserver.Register(srv)
	srv.Register(working{Working: 2, Waiting: 1})
	srv.Register(working{Subagents: 3, Held: "A profile is being renamed."})

	// Offers advertises canonical server.RequestStatus, and ServerService.Busy totals the work the registrants report.
	probeConn := client.InProcess(srv.Services, client.NewWindow("default"))
	probeServer := serverv1connect.NewServerServiceClient(probeConn)
	caps, err := probeServer.Capabilities(t.Context(), &serverv1.CapabilitiesRequest{})
	if err != nil {
		t.Fatalf("Capabilities() failed: %v", err)
	}
	if !slices.Contains(caps.GetRequests(), server.RequestStatus) {
		t.Fatalf("Capabilities.Requests = %v, want %q", caps.GetRequests(), server.RequestStatus)
	}
	busy, err := probeServer.Busy(t.Context(), &serverv1.BusyRequest{})
	if err != nil {
		t.Fatalf("Busy() failed: %v", err)
	}
	wantSummary := "2 sessions are working, 1 session is waiting for you and 3 subagents are running on this server. " +
		"Stop them or wait for completion, then continue."
	if busy.GetWorkingSessions() != 2 || busy.GetWaitingSessions() != 1 || busy.GetRunningSubagents() != 3 ||
		busy.GetProfileBusy() != "A profile is being renamed." || busy.GetSummary() != wantSummary {
		t.Fatalf("Busy() = %+v, want the registrants' work totalled and summary %q", busy, wantSummary)
	}

	// A server with idle registrants answers an idle response.
	t.Run("idle server answers an empty Busy response", func(t *testing.T) {
		idleSrv, _, _, _ := setupStatusServer(t, nil)
		serverserver.Register(idleSrv)
		idleConn := client.InProcess(idleSrv.Services, client.NewWindow("default"))
		resp, err := serverv1connect.NewServerServiceClient(idleConn).Busy(t.Context(), &serverv1.BusyRequest{})
		if err != nil {
			t.Fatalf("default Busy() failed: %v", err)
		}
		if resp.GetWorkingSessions() != 0 || resp.GetWaitingSessions() != 0 || resp.GetRunningSubagents() != 0 ||
			resp.GetProfileBusy() != "" || resp.GetSummary() != "" {
			t.Fatalf("default Busy() = %+v, want empty response", resp)
		}
	})

	expectRefused := func(t *testing.T, declare *serverv1.DeclareRequest) {
		t.Helper()
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		if _, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), declare); err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		stream, err := statusv1connect.NewStatusWindowServiceClient(conn).Asks(t.Context(), &statusv1.AsksRequest{})
		if err == nil {
			defer stream.Close()
			_, err = stream.Receive()
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("Asks() err = %v, want CodeFailedPrecondition", err)
		}
	}

	t.Run("server_requests false refuses Asks", func(t *testing.T) {
		expectRefused(t, &serverv1.DeclareRequest{ServerRequests: proto.Bool(false)})
	})

	t.Run("handled_requests omitting status refuses Asks", func(t *testing.T) {
		expectRefused(t, &serverv1.DeclareRequest{HandledRequests: []string{server.RequestApproval}})
	})

	t.Run("server_requests true allows Asks", func(t *testing.T) {
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		resp, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), &serverv1.DeclareRequest{ServerRequests: proto.Bool(true)})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Contains(resp.GetNegotiatedRequests(), server.RequestStatus) {
			t.Fatalf("NegotiatedRequests = %v, want %q", resp.GetNegotiatedRequests(), server.RequestStatus)
		}
		startFakeStatusWindow(t, asked, win, conn, func(ask *statusv1.Ask) *statusv1.AnswerRequest {
			return &statusv1.AnswerRequest{Id: ask.GetId()}
		})
	})

	t.Run("explicit status allowed and mid-stream downgrade stops delivery", func(t *testing.T) {
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		srvClient := serverv1connect.NewServerServiceClient(conn)
		resp, err := srvClient.Declare(t.Context(), &serverv1.DeclareRequest{
			HandledRequests: []string{server.RequestStatus},
		})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Equal(resp.GetNegotiatedRequests(), []string{server.RequestStatus}) {
			t.Fatalf("NegotiatedRequests = %v, want [status]", resp.GetNegotiatedRequests())
		}

		var askCalls atomic.Int32
		startFakeStatusWindow(t, asked, win, conn, func(ask *statusv1.Ask) *statusv1.AnswerRequest {
			askCalls.Add(1)
			return &statusv1.AnswerRequest{
				Id: ask.GetId(),
				Sections: []*statusv1.Section{{
					Name:   "app",
					Title:  "This app",
					Order:  135,
					Window: true,
					Rows:   []*statusv1.Row{{Label: "Mode", Value: "attached"}},
				}},
			}
		})

		report, err := statusv1connect.NewStatusServiceClient(conn).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
		if err != nil {
			t.Fatalf("Report() failed: %v", err)
		}
		if findSection(report.GetSections(), "app") == nil {
			t.Fatal("expected window app section while window handles status")
		}
		callsBefore := askCalls.Load()

		// Downgrade declaration to omit status while the Asks stream stays open.
		resp, err = srvClient.Declare(t.Context(), &serverv1.DeclareRequest{HandledRequests: []string{server.RequestApproval}})
		if err != nil {
			t.Fatalf("downgrade Declare() failed: %v", err)
		}
		if slices.Contains(resp.GetNegotiatedRequests(), server.RequestStatus) {
			t.Fatalf("NegotiatedRequests after downgrade = %v, should omit status", resp.GetNegotiatedRequests())
		}

		report, err = statusv1connect.NewStatusServiceClient(conn).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
		if err != nil {
			t.Fatalf("Report() after downgrade failed: %v", err)
		}
		if findSection(report.GetSections(), "app") != nil {
			t.Fatal("downgraded window still contributed app section")
		}
		if askCalls.Load() != callsBefore {
			t.Fatalf("askCalls after downgrade = %d, want %d", askCalls.Load(), callsBefore)
		}
	})
}
