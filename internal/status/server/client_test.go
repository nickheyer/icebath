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

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	statusconfig "github.com/lotekrelay/icebath/v2/internal/status/config"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

type staticStatusReg []status.Section

func (s staticStatusReg) Sections(context.Context, status.Ask) []status.Section {
	return s
}

func setupStatusServer(t *testing.T, own []status.Section) (*server.Server, *config.Config, *status.Status, *clients) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	su := status.New(cfg)
	if len(own) > 0 {
		su.Register(staticStatusReg(own))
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

// startFakeClient answers the status asks the server sends the window id with answer, through client.Answer, until the test ends.
// It returns once the server recorded the stream.
func startFakeClient(t *testing.T, asked *clients, id *client.Identity, conn *connect.Client,
	answer func(ctx context.Context, ask *statusv1.Ask) *statusv1.AnswerRequest) {
	t.Helper()
	stop := client.Answer(t.Context(), conn, id, []string{server.RequestStatus}, client.Answers{Status: answer, AwaitStatus: asked.asks.Await})
	t.Cleanup(stop)
	if !asked.asks.Listening(id.ID()) {
		t.Fatalf("the server did not record the status stream of window %s", id.ID())
	}
}

func findSection(sections []*statusv1.Section, name string) *statusv1.Section {
	for _, s := range sections {
		if s.GetName() == name {
			return s
		}
	}
	return nil
}

func fullReport(t *testing.T, conn *connect.Client) *statusv1.ReportResponse {
	t.Helper()
	resp, err := statusv1connect.NewStatusServiceClient(conn).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL})
	if err != nil {
		t.Fatalf("Report failed: %v", err)
	}
	return resp
}

func TestStatusClientBrokenErrorLateAndStandardRefusal(t *testing.T) {
	t.Run("client broken count appears in Report.Left", func(t *testing.T) {
		srv, _, _, asked := setupStatusServer(t, nil)
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		startFakeClient(t, asked, id, conn, func(context.Context, *statusv1.Ask) *statusv1.AnswerRequest {
			return &statusv1.AnswerRequest{
				Broken: 1,
				Sections: []*statusv1.Section{{
					Name:  "app",
					Title: "This app",
					Order: 135,
					Rows:  []*statusv1.Row{{Label: "Keys", Value: "OK"}},
				}},
			}
		})

		resp := fullReport(t, conn)
		if resp.GetBroken() != 1 || resp.GetLeft() == "" {
			t.Fatalf("Report broken=%d left=%q, want broken=1 and non-empty left", resp.GetBroken(), resp.GetLeft())
		}
		sec := findSection(resp.GetSections(), "app")
		if sec == nil || !sec.GetClient() || sec.GetOrder() != 135 || sec.GetTitle() != "This app" {
			t.Fatalf("client 'app' section = %+v in %+v, want it marked client at order 135", sec, resp.GetSections())
		}
	})

	t.Run("client error adds one broken", func(t *testing.T) {
		srv, _, _, asked := setupStatusServer(t, nil)
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		startFakeClient(t, asked, id, conn, func(context.Context, *statusv1.Ask) *statusv1.AnswerRequest {
			return &statusv1.AnswerRequest{Error: "client status failed"}
		})

		resp := fullReport(t, conn)
		if resp.GetBroken() != 1 || resp.GetLeft() == "" {
			t.Fatalf("Report broken=%d left=%q, want broken=1", resp.GetBroken(), resp.GetLeft())
		}
	})

	t.Run("silent client past deadline adds one late", func(t *testing.T) {
		srv, cfg, _, asked := setupStatusServer(t, nil)
		if err := cfg.Set(statusconfig.Timeout, time.Second); err != nil {
			t.Fatal(err)
		}
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		startFakeClient(t, asked, id, conn, func(ctx context.Context, _ *statusv1.Ask) *statusv1.AnswerRequest {
			<-ctx.Done()
			return nil
		})

		resp := fullReport(t, conn)
		if resp.GetLate() != 1 || resp.GetLeft() == "" {
			t.Fatalf("Report late=%d left=%q, want late=1", resp.GetLate(), resp.GetLeft())
		}
	})

	t.Run("standard section name from client is refused and counted broken", func(t *testing.T) {
		srv, _, _, asked := setupStatusServer(t, nil)
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		startFakeClient(t, asked, id, conn, func(context.Context, *statusv1.Ask) *statusv1.AnswerRequest {
			return &statusv1.AnswerRequest{
				Sections: []*statusv1.Section{{
					Name:  "models",
					Title: "Models",
					Order: 20,
					Rows:  []*statusv1.Row{{Label: "Spoof", Value: "injected"}},
				}, {
					Title: "Unnamed",
					Rows:  []*statusv1.Row{{Label: "Spoof", Value: "injected"}},
				}},
			}
		})

		resp := fullReport(t, conn)
		if resp.GetBroken() != 2 {
			t.Fatalf("Report broken=%d, want 2 for a standard section name and an unnamed section from the client", resp.GetBroken())
		}
		for _, sec := range resp.GetSections() {
			for _, row := range sec.GetRows() {
				if strings.Contains(row.GetValue(), "injected") {
					t.Fatalf("spoofed row leaked into section %q: %+v", sec.GetName(), row)
				}
			}
		}
	})
}

func TestClientSectionsNeverMergeIntoTheServersOwn(t *testing.T) {
	srv, _, _, asked := setupStatusServer(t, []status.Section{{
		Name:  "app",
		Title: "This app",
		Order: 135,
		Rows:  []status.Row{{Label: "Owner", Value: "server-own"}},
	}})

	// A caller with a client that contributes nothing sees only the section the server built.
	unjoined := client.InProcess(srv.Services, client.NewIdentity("default"))
	resp := fullReport(t, unjoined)
	own := findSection(resp.GetSections(), "app")
	if own == nil || own.GetClient() || len(own.GetRows()) != 1 || own.GetRows()[0].GetValue() != "server-own" {
		t.Fatalf("unjoined app section = %+v, want server-own", own)
	}

	// A client section with the same name stays apart from the section the server built, and is marked client.
	id := client.NewIdentity("default")
	joined := client.InProcess(srv.Services, id)
	startFakeClient(t, asked, id, joined, func(context.Context, *statusv1.Ask) *statusv1.AnswerRequest {
		return &statusv1.AnswerRequest{Sections: []*statusv1.Section{{
			Name:  "app",
			Title: "This app",
			Order: 135,
			Rows:  []*statusv1.Row{{Label: "Owner", Value: "remote-client"}},
		}}}
	})
	resp = fullReport(t, joined)
	var served, sent []string
	for _, sec := range resp.GetSections() {
		if sec.GetName() != "app" {
			continue
		}
		for _, row := range sec.GetRows() {
			if sec.GetClient() {
				sent = append(sent, row.GetValue())
			} else {
				served = append(served, row.GetValue())
			}
		}
	}
	if !slices.Equal(served, []string{"server-own"}) || !slices.Equal(sent, []string{"remote-client"}) {
		t.Fatalf("app rows: server %v, client %v, want [server-own] and [remote-client]", served, sent)
	}
}

func TestStatusAskCarriesTheReportAndItsTimeLeft(t *testing.T) {
	srv, cfg, _, asked := setupStatusServer(t, nil)
	if err := cfg.Set(statusconfig.Timeout, 9*time.Second); err != nil {
		t.Fatal(err)
	}
	id := client.NewIdentity("default")
	conn := client.InProcess(srv.Services, id)
	got := make(chan *statusv1.Ask, 1)
	startFakeClient(t, asked, id, conn, func(_ context.Context, ask *statusv1.Ask) *statusv1.AnswerRequest {
		select {
		case got <- ask:
		default:
		}
		return &statusv1.AnswerRequest{}
	})
	if _, err := statusv1connect.NewStatusServiceClient(conn).Report(t.Context(), &statusv1.ReportRequest{Depth: statusv1.Depth_DEPTH_FULL,
		Section: "app", Hidden: true}); err != nil {
		t.Fatalf("Report failed: %v", err)
	}
	ask := <-got
	report := ask.GetReport()
	if report.GetProfile() != "default" || report.GetDepth() != statusv1.Depth_DEPTH_FULL || report.GetSection() != "app" ||
		!report.GetHidden() {
		t.Fatalf("ask report = %+v, want profile default, full depth, section app, hidden", report)
	}
	if limit := ask.GetLimit().AsDuration(); limit <= 0 || limit > 9*time.Second {
		t.Fatalf("ask limit = %v, want the time left of a 9 second report", limit)
	}
}

func TestStatusClientAwait(t *testing.T) {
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

	if err := await(t.Context(), ""); !errors.Is(err, server.ErrNoClient) {
		t.Fatalf("await(\"\") = %v, want ErrNoClient", err)
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := await(canceledCtx, "0000000000000001"); !errors.Is(err, context.Canceled) {
		t.Fatalf("await(canceled) = %v, want context.Canceled", err)
	}

	id := client.NewIdentity("default")
	conn := client.InProcess(srv.Services, id)
	waited := make(chan error, 1)
	go func() {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()
		waited <- await(ctx, id.ID())
	}()

	streamCtx, stopStream := context.WithCancel(t.Context())
	defer stopStream()
	stream, err := statusv1connect.NewStatusClientServiceClient(conn).Asks(streamCtx, &statusv1.AsksRequest{})
	if err != nil {
		t.Fatalf("Asks() failed: %v", err)
	}
	defer stream.Close()

	if err := <-waited; err != nil {
		t.Fatalf("await returned error after Asks opened: %v", err)
	}
	if err := await(t.Context(), id.ID()); err != nil {
		t.Fatalf("await on already-open stream = %v, want nil", err)
	}
}

// working is a registrant with fixed running work for ServerService.Busy to total.
type working server.Work

func (working) Mount(*connect.Server) {}

func (w working) Busy(context.Context) server.Work { return server.Work(w) }

func TestStatusClientCapabilityGatingDowngradeAndServerBusy(t *testing.T) {
	srv, _, _, asked := setupStatusServer(t, nil)
	serverserver.Register(srv)
	srv.Register(working{Working: 2, Waiting: 1})
	srv.Register(working{Subagents: 3, Held: "A profile is being renamed."})

	// Offers advertises canonical server.RequestStatus, and ServerService.Busy totals the work the registrants report.
	probeConn := client.InProcess(srv.Services, client.NewIdentity("default"))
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
		idleConn := client.InProcess(idleSrv.Services, client.NewIdentity("default"))
		resp, err := serverv1connect.NewServerServiceClient(idleConn).Busy(t.Context(), &serverv1.BusyRequest{})
		if err != nil {
			t.Fatalf("default Busy() failed: %v", err)
		}
		if resp.GetWorkingSessions() != 0 || resp.GetWaitingSessions() != 0 || resp.GetRunningSubagents() != 0 ||
			resp.GetProfileBusy() != "" || resp.GetSummary() != "" {
			t.Fatalf("default Busy() = %+v, want empty response", resp)
		}
	})

	expectRefused := func(t *testing.T, conn *connect.Client, said string) {
		t.Helper()
		stream, err := statusv1connect.NewStatusClientServiceClient(conn).Asks(t.Context(), &statusv1.AsksRequest{})
		if err == nil {
			defer stream.Close()
			_, err = stream.Receive()
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), said) {
			t.Fatalf("Asks() err = %v, want CodeFailedPrecondition saying %q", err, said)
		}
	}
	declared := func(t *testing.T, declare *serverv1.DeclareRequest) *connect.Client {
		t.Helper()
		conn := client.InProcess(srv.Services, client.NewIdentity("default"))
		if _, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), declare); err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		return conn
	}

	t.Run("a caller without a window ID is refused", func(t *testing.T) {
		expectRefused(t, client.InProcess(srv.Services, nil), "Only a client that identifies itself can provide its own status sections.")
	})

	t.Run("server_requests false refuses Asks", func(t *testing.T) {
		expectRefused(t, declared(t, &serverv1.DeclareRequest{ServerRequests: proto.Bool(false)}),
			"This client did not declare support for status requests.")
	})

	t.Run("handled_requests omitting status refuses Asks", func(t *testing.T) {
		expectRefused(t, declared(t, &serverv1.DeclareRequest{HandledRequests: []string{server.RequestApproval}}),
			"This client did not declare support for status requests.")
	})

	t.Run("server_requests true allows Asks", func(t *testing.T) {
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		resp, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), &serverv1.DeclareRequest{ServerRequests: proto.Bool(true)})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Contains(resp.GetNegotiatedRequests(), server.RequestStatus) {
			t.Fatalf("NegotiatedRequests = %v, want %q", resp.GetNegotiatedRequests(), server.RequestStatus)
		}
		startFakeClient(t, asked, id, conn, func(context.Context, *statusv1.Ask) *statusv1.AnswerRequest {
			return &statusv1.AnswerRequest{}
		})
	})

	t.Run("explicit status allowed and mid-stream downgrade stops delivery", func(t *testing.T) {
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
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
		startFakeClient(t, asked, id, conn, func(context.Context, *statusv1.Ask) *statusv1.AnswerRequest {
			askCalls.Add(1)
			return &statusv1.AnswerRequest{
				Sections: []*statusv1.Section{{
					Name:  "app",
					Title: "This app",
					Order: 135,
					Rows:  []*statusv1.Row{{Label: "Mode", Value: "attached"}},
				}},
			}
		})

		if findSection(fullReport(t, conn).GetSections(), "app") == nil {
			t.Fatal("expected client app section while client handles status")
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

		if findSection(fullReport(t, conn).GetSections(), "app") != nil {
			t.Fatal("downgraded client still contributed app section")
		}
		if askCalls.Load() != callsBefore {
			t.Fatalf("askCalls after downgrade = %d, want %d", askCalls.Load(), callsBefore)
		}
	})
}
