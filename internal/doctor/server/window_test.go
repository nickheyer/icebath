package server

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	doctorconfig "github.com/nickheyer/icebath/v2/internal/doctor/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// verbProbe executes Verbs.Run inside a Connect handler so ctx carries the window ID header.
type verbProbe struct {
	serverv1connect.UnimplementedServerServiceHandler
	cfg   *config.Config
	verbs *Verbs

	mu   sync.Mutex
	line string
	out  string
	err  error
}

func (p *verbProbe) Mount(services *connect.Server) {
	serverv1connect.RegisterServerServiceHandler(services, p)
}

func (p *verbProbe) Ping(ctx context.Context, _ *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	p.mu.Lock()
	line := p.line
	p.mu.Unlock()
	out, err := p.verbs.Run(ctx, p.cfg, line)
	p.mu.Lock()
	p.out, p.err = out, err
	p.mu.Unlock()
	return &serverv1.PingResponse{}, nil
}

func (p *verbProbe) run(t *testing.T, conn *connect.Client, line string) (string, error) {
	t.Helper()
	p.mu.Lock()
	p.line = line
	p.mu.Unlock()
	if _, err := serverv1connect.NewServerServiceClient(conn).Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatalf("probe Ping failed: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out, p.err
}

func setupDoctorServer(t *testing.T, checks ...doctor.Check) (*server.Server, *config.Config, *doctor.Doctor, *verbProbe) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	dr := doctor.New(cfg)
	if len(checks) > 0 {
		dr.Register(doctor.Checks(checks))
	}
	srv := server.New(cfg)
	verbs := Register(srv, cfg, dr)
	probe := &verbProbe{cfg: cfg, verbs: verbs}
	srv.Register(probe)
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
	return srv, cfg, dr, probe
}

// waitDoctorWindow waits until the in-process Asks stream finishes registering on the server.
// Unlike HTTP, connectinprocess does not block Asks() on server SendHeaders().
func waitDoctorWindow(t *testing.T, w *windows, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !w.asks.Listening(id) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for doctor Asks stream registration for window %s", id)
		}
		time.Sleep(time.Millisecond)
	}
}

// startFakeDoctorWindow opens DoctorWindowService.Asks on conn and invokes handle for each non-ended ask.
func startFakeDoctorWindow(t *testing.T, w *windows, win *client.Window, conn *connect.Client, handle func(ask *doctorv1.Ask) *doctorv1.AnswerRequest) func() {
	t.Helper()
	winClient := doctorv1connect.NewDoctorWindowServiceClient(conn)
	ctx, cancel := context.WithCancel(t.Context())
	stream, err := winClient.Asks(ctx, &doctorv1.AsksRequest{})
	if err != nil {
		cancel()
		t.Fatalf("open doctor Asks stream: %v", err)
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
	waitDoctorWindow(t, w, win.ID())
	stop := func() {
		cancel()
		stream.Close()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func collectDoctorRun(t *testing.T, conn *connect.Client, req *doctorv1.RunRequest) ([]*doctorv1.Result, *doctorv1.Summary) {
	t.Helper()
	stream, err := doctorv1connect.NewDoctorServiceClient(conn).Run(t.Context(), req)
	if err != nil {
		t.Fatalf("DoctorService.Run: %v", err)
	}
	defer stream.Close()
	var results []*doctorv1.Result
	var summary *doctorv1.Summary
	for {
		msg, err := stream.Receive()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("DoctorService.Run receive: %v", err)
		}
		switch kind := msg.Kind.(type) {
		case *doctorv1.RunResponse_Result:
			results = append(results, kind.Result)
		case *doctorv1.RunResponse_Summary:
			summary = kind.Summary
		}
	}
	return results, summary
}

func findResult(results []*doctorv1.Result, name string) *doctorv1.Result {
	for _, r := range results {
		if r.GetCheck().GetName() == name {
			return r
		}
	}
	return nil
}

func TestDoctorWindowErrorAndTimeoutFindings(t *testing.T) {
	srvCheck := doctor.Check{
		Name:  "sys.server",
		Title: "Server check",
		Area:  doctor.AreaSystem,
		Order: 10,
		Run: func(context.Context, *config.Config) ([]doctor.Finding, error) {
			return []doctor.Finding{{Status: doctor.Good, Text: "Server ok", Key: "ok"}}, nil
		},
	}

	t.Run("window error yields STATUS_FAIL under window.checks", func(t *testing.T) {
		srv, _, _, probe := setupDoctorServer(t, srvCheck)
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		startFakeDoctorWindow(t, probe.verbs.windows, win, conn, func(ask *doctorv1.Ask) *doctorv1.AnswerRequest {
			return &doctorv1.AnswerRequest{Id: ask.GetId(), Error: "window failed to read terminal"}
		})

		results, _ := collectDoctorRun(t, conn, &doctorv1.RunRequest{})
		res := findResult(results, windowCheck)
		if res == nil || len(res.GetFindings()) != 1 {
			t.Fatalf("window.checks result = %+v, want 1 finding", res)
		}
		f := res.GetFindings()[0]
		if f.GetStatus() != doctorv1.Status_STATUS_FAIL || !strings.Contains(f.GetText(), "window failed to read terminal") {
			t.Fatalf("window.checks finding = %+v", f)
		}
	})

	t.Run("silent window yields timeout finding", func(t *testing.T) {
		srv, cfg, _, probe := setupDoctorServer(t, srvCheck)
		if err := cfg.Set(doctorconfig.Timeout, time.Second); err != nil {
			t.Fatal(err)
		}
		win := client.NewWindow("default")
		conn := client.InProcess(srv.Services, win)
		startFakeDoctorWindow(t, probe.verbs.windows, win, conn, func(*doctorv1.Ask) *doctorv1.AnswerRequest {
			return nil
		})

		results, _ := collectDoctorRun(t, conn, &doctorv1.RunRequest{})
		res := findResult(results, windowCheck)
		if res == nil || len(res.GetFindings()) != 1 {
			t.Fatalf("timeout window.checks result = %+v, want 1 finding", res)
		}
		f := res.GetFindings()[0]
		if f.GetStatus() != doctorv1.Status_STATUS_FAIL || !strings.Contains(f.GetText(), "did not report its checks") {
			t.Fatalf("timeout finding = %+v, want STATUS_FAIL with 'did not report its checks'", f)
		}
	})
}

func TestDoctorWindowFilterRepairDismissAndNameCollision(t *testing.T) {
	srvCheck := doctor.Check{
		Name:  "sys.server",
		Title: "Server check",
		Area:  doctor.AreaSystem,
		Order: 10,
		Run: func(context.Context, *config.Config) ([]doctor.Finding, error) {
			return []doctor.Finding{{Status: doctor.Good, Text: "Server ok", Key: "ok"}}, nil
		},
	}
	srv, cfg, _, probe := setupDoctorServer(t, srvCheck)

	// Without a joined window, /doctor app.keys is refused as unknown.
	unjoined := client.InProcess(srv.Services, client.NewWindow("default"))
	if _, err := probe.run(t, unjoined, "app.keys"); err == nil {
		t.Fatal("expected /doctor app.keys without joined window to fail as unknown")
	}

	// Join a fake window offering app.keys (plus a colliding sys.server name in its own subtest below).
	win := client.NewWindow("default")
	conn := client.InProcess(srv.Services, win)
	var mu sync.Mutex
	var repairAsk *doctorv1.RunRequest
	repaired := false
	keysCheck := &doctorv1.Check{Name: "app.keys", Title: "Shortcuts", Area: string(doctor.AreaSystem), Order: 20, Window: true}
	startFakeDoctorWindow(t, probe.verbs.windows, win, conn, func(ask *doctorv1.Ask) *doctorv1.AnswerRequest {
		run := ask.GetRun()
		if ask.GetPlanOnly() {
			return &doctorv1.AnswerRequest{
				Id:   ask.GetId(),
				Plan: &doctorv1.ChecksResponse{Checks: []*doctorv1.Check{keysCheck}},
			}
		}
		if run.GetRepair() {
			mu.Lock()
			repairAsk = run
			repaired = true
			mu.Unlock()
			return &doctorv1.AnswerRequest{
				Id: ask.GetId(),
				Results: []*doctorv1.Result{{
					Check:   keysCheck,
					Repairs: []*doctorv1.Repair{{Ref: run.GetFinding(), Said: "Reset leader shortcut"}},
				}},
			}
		}
		mu.Lock()
		isRepaired := repaired
		mu.Unlock()
		if isRepaired {
			return &doctorv1.AnswerRequest{
				Id: ask.GetId(),
				Results: []*doctorv1.Result{{
					Check:    keysCheck,
					Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_GOOD, Text: "Leader key ok", Ref: "app.keys/leader"}},
				}},
			}
		}
		return &doctorv1.AnswerRequest{
			Id: ask.GetId(),
			Results: []*doctorv1.Result{{
				Check: keysCheck,
				Findings: []*doctorv1.Finding{{
					Status:     doctorv1.Status_STATUS_WARN,
					Text:       "Leader key conflicts",
					Ref:        "app.keys/leader",
					Repairable: true,
				}},
			}},
		}
	})

	// /doctor app.keys is accepted when the window provides it.
	out, err := probe.run(t, conn, "app.keys")
	if err != nil {
		t.Fatalf("/doctor app.keys with joined window failed: %v", err)
	}
	if !strings.Contains(out, "Leader key conflicts") {
		t.Fatalf("/doctor app.keys output missing finding:\n%s", out)
	}

	// Dismissing app.keys/leader is stored on the server and marks the finding dismissed in the next run.
	if _, err := probe.run(t, conn, "dismiss app.keys/leader"); err != nil {
		t.Fatalf("/doctor dismiss app.keys/leader failed: %v", err)
	}
	if !slices.Contains(cfg.GetStringSlice(doctorconfig.Dismissed), "app.keys/leader") {
		t.Fatalf("dismissed config = %q, want app.keys/leader", cfg.GetStringSlice(doctorconfig.Dismissed))
	}
	results, summary := collectDoctorRun(t, conn, &doctorv1.RunRequest{Only: []string{"app.keys"}})
	res := findResult(results, "app.keys")
	if res == nil || len(res.GetFindings()) != 1 || !res.GetFindings()[0].GetDismissed() {
		t.Fatalf("expected dismissed finding for app.keys/leader, got %+v", res)
	}
	if summary.GetDismissed() != 1 {
		t.Fatalf("summary.Dismissed = %d, want 1", summary.GetDismissed())
	}

	// Restore so /doctor fix app.keys/leader repairs it.
	if _, err := probe.run(t, conn, "restore app.keys/leader"); err != nil {
		t.Fatalf("/doctor restore app.keys/leader failed: %v", err)
	}
	fixOut, err := probe.run(t, conn, "fix app.keys/leader")
	if err != nil {
		t.Fatalf("/doctor fix app.keys/leader failed: %v", err)
	}
	mu.Lock()
	gotRepair := repairAsk
	mu.Unlock()
	if gotRepair == nil || !gotRepair.GetRepair() || gotRepair.GetFinding() != "app.keys/leader" {
		t.Fatalf("repair ask = %+v, want Repair=true Finding=app.keys/leader", gotRepair)
	}
	if !strings.Contains(fixOut, "Reset leader shortcut") {
		t.Fatalf("/doctor fix output missing repair message:\n%s", fixOut)
	}

	// A window check named like a server check is refused and reported under window.checks.
	collideWin := client.NewWindow("default")
	collideConn := client.InProcess(srv.Services, collideWin)
	startFakeDoctorWindow(t, probe.verbs.windows, collideWin, collideConn, func(ask *doctorv1.Ask) *doctorv1.AnswerRequest {
		if ask.GetPlanOnly() {
			return &doctorv1.AnswerRequest{
				Id: ask.GetId(),
				Plan: &doctorv1.ChecksResponse{
					Checks: []*doctorv1.Check{{Name: "sys.server", Title: "Spoof", Area: string(doctor.AreaSystem), Order: 10, Window: true}},
				},
			}
		}
		return &doctorv1.AnswerRequest{Id: ask.GetId()}
	})
	results, _ = collectDoctorRun(t, collideConn, &doctorv1.RunRequest{})
	winRes := findResult(results, windowCheck)
	if winRes == nil || len(winRes.GetFindings()) != 1 || winRes.GetFindings()[0].GetStatus() != doctorv1.Status_STATUS_FAIL ||
		!strings.Contains(winRes.GetFindings()[0].GetText(), "sys.server") {
		t.Fatalf("expected collision refusal under window.checks naming sys.server, got %+v", winRes)
	}
}

func TestCancelingRepairRunCancelsWindowRepairBeforeApplying(t *testing.T) {
	srv, cfg, _, probe := setupDoctorServer(t)

	// Set up a real window-side doctor with a blocking repair that checks ctx cancellation before applying.
	winDir := t.TempDir()
	winCfg := config.New(winDir)
	winDr := doctor.New(winCfg)
	repairStarted := make(chan struct{})
	repairCanceled := make(chan struct{})
	var applied atomic.Bool
	winDr.Register(doctor.Checks{{
		Name:   "app.keys",
		Title:  "Shortcuts",
		Area:   doctor.AreaSystem,
		Order:  20,
		Window: true,
		Run: func(context.Context, *config.Config) ([]doctor.Finding, error) {
			return []doctor.Finding{{
				Status: doctor.Warn,
				Text:   "Leader key conflicts",
				Key:    "leader",
				Repair: func(ctx context.Context) (string, error) {
					close(repairStarted)
					select {
					case <-ctx.Done():
						close(repairCanceled)
						return "", ctx.Err()
					case <-time.After(5 * time.Second):
						applied.Store(true)
						return "Applied", nil
					}
				},
			}}, nil
		},
	}})
	if err := winCfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(winCfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := winCfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { winCfg.Close() })

	win := client.NewWindow("default")
	conn := client.InProcess(srv.Services, win)
	winCtx, cancelWin := context.WithCancel(t.Context())
	ready := make(chan struct{})
	winDone := make(chan struct{})
	go func() {
		defer close(winDone)
		Window(winCtx, conn, winDr, func(string) (*config.Config, error) { return winCfg, nil }, func() { close(ready) })
	}()
	t.Cleanup(func() {
		cancelWin()
		<-winDone
	})
	<-ready
	waitDoctorWindow(t, probe.verbs.windows, win.ID())
	_ = cfg

	runCtx, cancelRun := context.WithCancel(t.Context())
	stream, err := doctorv1connect.NewDoctorServiceClient(conn).Run(runCtx, &doctorv1.RunRequest{
		Repair:  true,
		Finding: "app.keys/leader",
	})
	if err != nil {
		cancelRun()
		t.Fatalf("DoctorService.Run: %v", err)
	}
	defer stream.Close()

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		for {
			if _, err := stream.Receive(); err != nil {
				return
			}
		}
	}()

	select {
	case <-repairStarted:
	case <-time.After(5 * time.Second):
		cancelRun()
		t.Fatal("timed out waiting for window repair to start")
	}

	cancelRun()

	select {
	case <-repairCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("canceling repair Run did not cancel window repair context")
	}
	<-runDone
	if applied.Load() {
		t.Fatal("window repair applied despite cancellation")
	}
}
