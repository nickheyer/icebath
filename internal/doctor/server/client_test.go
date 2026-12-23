package server

import (
	"context"
	"errors"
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
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorconfig "github.com/lotekrelay/icebath/v2/internal/doctor/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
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

// startFakeClient answers the doctor asks the server sends the window id with answer, through client.Answer, until the test ends or
// the returned stop is called. It returns once the server recorded the stream.
func startFakeClient(t *testing.T, verbs *Verbs, id *client.Identity, conn *connect.Client,
	answer func(ctx context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest) func() {
	t.Helper()
	stop := client.Answer(t.Context(), conn, id, []string{server.RequestDoctor}, client.Answers{Doctor: answer, AwaitDoctor: verbs.Await})
	t.Cleanup(stop)
	if !verbs.clients.asks.Listening(id.ID()) {
		t.Fatalf("the server did not record the doctor stream of window %s", id.ID())
	}
	return stop
}

// silent is a client that never answers: it waits until the server stops asking.
func silent(ctx context.Context, _ *doctorv1.Ask) *doctorv1.AnswerRequest {
	<-ctx.Done()
	return nil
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
		if errors.Is(err, io.EOF) {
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

func serverCheck() doctor.Check {
	return doctor.Check{
		Name:  "sys.server",
		Title: "Server check",
		Area:  doctor.AreaSystem,
		Order: 10,
		Run: func(context.Context, *config.Config) ([]doctor.Finding, error) {
			return []doctor.Finding{{Status: doctor.Good, Text: "Server ok", Key: "ok"}}, nil
		},
	}
}

func TestDoctorClientErrorAndTimeoutFindings(t *testing.T) {
	t.Run("client error yields STATUS_FAIL under client.checks", func(t *testing.T) {
		srv, _, _, probe := setupDoctorServer(t, serverCheck())
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		startFakeClient(t, probe.verbs, id, conn, func(context.Context, *doctorv1.Ask) *doctorv1.AnswerRequest {
			return &doctorv1.AnswerRequest{Error: "client failed to read its settings"}
		})

		results, _ := collectDoctorRun(t, conn, &doctorv1.RunRequest{})
		res := findResult(results, clientCheck)
		if res == nil || len(res.GetFindings()) != 1 {
			t.Fatalf("client.checks result = %+v, want 1 finding", res)
		}
		if !res.GetCheck().GetClient() || res.GetCheck().GetTitle() != "Client checks" {
			t.Fatalf("client.checks check = %+v, want the client check titled Client checks", res.GetCheck())
		}
		f := res.GetFindings()[0]
		if f.GetStatus() != doctorv1.Status_STATUS_FAIL || !strings.Contains(f.GetText(), "Client failed to read its settings") {
			t.Fatalf("client.checks finding = %+v", f)
		}
		if own := findResult(results, "sys.server"); own == nil || own.GetCheck().GetClient() {
			t.Fatalf("sys.server result = %+v, want the server's own check", own)
		}
	})

	t.Run("silent client yields timeout finding", func(t *testing.T) {
		srv, cfg, _, probe := setupDoctorServer(t, serverCheck())
		if err := cfg.Set(doctorconfig.Timeout, time.Second); err != nil {
			t.Fatal(err)
		}
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		startFakeClient(t, probe.verbs, id, conn, silent)

		results, _ := collectDoctorRun(t, conn, &doctorv1.RunRequest{})
		res := findResult(results, clientCheck)
		if res == nil || len(res.GetFindings()) != 1 {
			t.Fatalf("timeout client.checks result = %+v, want 1 finding", res)
		}
		f := res.GetFindings()[0]
		if f.GetStatus() != doctorv1.Status_STATUS_FAIL || !strings.Contains(f.GetText(), "did not report its checks") {
			t.Fatalf("timeout finding = %+v, want STATUS_FAIL with 'did not report its checks'", f)
		}
	})

	t.Run("the ask carries the profile time limits", func(t *testing.T) {
		srv, cfg, _, probe := setupDoctorServer(t, serverCheck())
		for key, limit := range map[string]time.Duration{doctorconfig.Timeout: 7 * time.Second,
			doctorconfig.LiveTimeout: 11 * time.Second, doctorconfig.RepairTimeout: 13 * time.Second} {
			if err := cfg.Set(key, limit); err != nil {
				t.Fatal(err)
			}
		}
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		asked := make(chan *doctorv1.Ask, 1)
		startFakeClient(t, probe.verbs, id, conn, func(_ context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest {
			select {
			case asked <- ask:
			default:
			}
			return &doctorv1.AnswerRequest{Plan: &doctorv1.ChecksResponse{}}
		})
		if _, err := doctorv1connect.NewDoctorServiceClient(conn).Checks(t.Context(), &doctorv1.ChecksRequest{}); err != nil {
			t.Fatalf("DoctorService.Checks: %v", err)
		}
		ask := <-asked
		if !ask.GetPlanOnly() || ask.GetRun().GetProfile() != "default" || ask.GetTimeout().AsDuration() != 7*time.Second ||
			ask.GetLiveTimeout().AsDuration() != 11*time.Second || ask.GetRepairTimeout().AsDuration() != 13*time.Second {
			t.Fatalf("plan ask = %+v, want plan_only for profile default with the 7, 11 and 13 second limits", ask)
		}
	})
}

func TestDoctorClientFilterRepairDismissAndNameCollision(t *testing.T) {
	srv, cfg, _, probe := setupDoctorServer(t, serverCheck())

	// Without a joined client, /doctor app.keys is refused as unknown.
	unjoined := client.InProcess(srv.Services, client.NewIdentity("default"))
	if _, err := probe.run(t, unjoined, "app.keys"); err == nil {
		t.Fatal("expected /doctor app.keys without joined client to fail as unknown")
	}

	// Join a fake client offering app.keys (plus a colliding sys.server name in its own window below).
	id := client.NewIdentity("default")
	conn := client.InProcess(srv.Services, id)
	var mu sync.Mutex
	var repairAsk *doctorv1.RunRequest
	repaired := false
	keysCheck := &doctorv1.Check{Name: "app.keys", Title: "Shortcuts", Area: string(doctor.AreaSystem), Order: 20, Client: true}
	startFakeClient(t, probe.verbs, id, conn, func(_ context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest {
		run := ask.GetRun()
		if ask.GetPlanOnly() {
			return &doctorv1.AnswerRequest{Plan: &doctorv1.ChecksResponse{Checks: []*doctorv1.Check{keysCheck}}}
		}
		if run.GetRepair() {
			mu.Lock()
			repairAsk = run
			repaired = true
			mu.Unlock()
			return &doctorv1.AnswerRequest{Results: []*doctorv1.Result{{
				Check:   keysCheck,
				Repairs: []*doctorv1.Repair{{Ref: run.GetFinding(), Said: "Reset leader shortcut"}},
			}}}
		}
		mu.Lock()
		isRepaired := repaired
		mu.Unlock()
		if isRepaired {
			return &doctorv1.AnswerRequest{Results: []*doctorv1.Result{{
				Check:    keysCheck,
				Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_GOOD, Text: "Leader key ok", Ref: "app.keys/leader"}},
			}}}
		}
		return &doctorv1.AnswerRequest{Results: []*doctorv1.Result{{
			Check: keysCheck,
			Findings: []*doctorv1.Finding{{
				Status:     doctorv1.Status_STATUS_WARN,
				Text:       "Leader key conflicts",
				Ref:        "app.keys/leader",
				Repairable: true,
			}},
		}}}
	})

	// /doctor app.keys is accepted when the client provides it.
	out, err := probe.run(t, conn, "app.keys")
	if err != nil {
		t.Fatalf("/doctor app.keys with joined client failed: %v", err)
	}
	if !strings.Contains(out, "Leader key conflicts") {
		t.Fatalf("/doctor app.keys output missing finding:\n%s", out)
	}

	// /doctor list and DoctorService.Checks list the client check, marked client.
	listed, err := probe.run(t, conn, "list app.keys")
	if err != nil || !strings.Contains(listed, "`app.keys`") {
		t.Fatalf("/doctor list app.keys = %q, %v, want the client check listed", listed, err)
	}
	plan, err := doctorv1connect.NewDoctorServiceClient(conn).Checks(t.Context(), &doctorv1.ChecksRequest{Only: []string{"app.keys"}})
	if err != nil || len(plan.GetChecks()) != 1 || !plan.GetChecks()[0].GetClient() || plan.GetChecks()[0].GetOrder() != 20 {
		t.Fatalf("DoctorService.Checks(app.keys) = %+v, %v, want the client check at order 20", plan, err)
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

	// /doctor restore and DoctorService.Dismiss both reach the client check, so /doctor fix app.keys/leader repairs it afterwards.
	if _, err := probe.run(t, conn, "restore app.keys/leader"); err != nil {
		t.Fatalf("/doctor restore app.keys/leader failed: %v", err)
	}
	dismisser := doctorv1connect.NewDoctorServiceClient(conn)
	if _, err := dismisser.Dismiss(t.Context(), &doctorv1.DismissRequest{Ref: "app.keys/leader"}); err != nil {
		t.Fatalf("DoctorService.Dismiss app.keys/leader failed: %v", err)
	}
	if !slices.Contains(cfg.GetStringSlice(doctorconfig.Dismissed), "app.keys/leader") {
		t.Fatalf("dismissed config = %q after DoctorService.Dismiss, want app.keys/leader", cfg.GetStringSlice(doctorconfig.Dismissed))
	}
	if _, err := dismisser.Dismiss(t.Context(), &doctorv1.DismissRequest{Ref: "app.keys/leader", Restore: true}); err != nil {
		t.Fatalf("DoctorService.Dismiss restore app.keys/leader failed: %v", err)
	}
	if slices.Contains(cfg.GetStringSlice(doctorconfig.Dismissed), "app.keys/leader") {
		t.Fatalf("dismissed config = %q after restore, want app.keys/leader gone", cfg.GetStringSlice(doctorconfig.Dismissed))
	}
	if _, err := dismisser.Dismiss(t.Context(), &doctorv1.DismissRequest{Ref: "nothing.here/at-all"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("DoctorService.Dismiss of an unknown check = %v, want CodeInvalidArgument", err)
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

	// A client check named like a server check is refused and reported under client.checks.
	collideID := client.NewIdentity("default")
	collideConn := client.InProcess(srv.Services, collideID)
	startFakeClient(t, probe.verbs, collideID, collideConn, func(_ context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest {
		if ask.GetPlanOnly() {
			return &doctorv1.AnswerRequest{Plan: &doctorv1.ChecksResponse{Checks: []*doctorv1.Check{
				{Name: "sys.server", Title: "Spoof", Area: string(doctor.AreaSystem), Order: 10, Client: true},
				{Name: "Not A Name", Title: "Broken", Area: string(doctor.AreaSystem), Client: true},
				{Name: clientCheck, Title: "Shadow", Area: string(doctor.AreaSystem), Client: true},
			}}}
		}
		return &doctorv1.AnswerRequest{}
	})
	results, _ = collectDoctorRun(t, collideConn, &doctorv1.RunRequest{})
	clientRes := findResult(results, clientCheck)
	if clientRes == nil || len(clientRes.GetFindings()) != 1 || clientRes.GetFindings()[0].GetStatus() != doctorv1.Status_STATUS_FAIL {
		t.Fatalf("expected one refusal under client.checks, got %+v", clientRes)
	}
	refusal := clientRes.GetFindings()[0].GetText()
	for _, name := range []string{"sys.server", "Not A Name", clientCheck, "3 checks"} {
		if !strings.Contains(refusal, name) {
			t.Fatalf("refusal %q does not name %s", refusal, name)
		}
	}
	if own := findResult(results, "sys.server"); own == nil || own.GetCheck().GetTitle() != "Server check" {
		t.Fatalf("sys.server result = %+v, want the server's own check untouched", own)
	}
}

func TestCancelingRepairRunCancelsClientRepairBeforeApplying(t *testing.T) {
	srv, _, _, probe := setupDoctorServer(t)

	// A small client doctor: one check with a blocking repair that checks ctx cancellation before applying, planned with doctor.Pick.
	repairStarted := make(chan struct{})
	repairCanceled := make(chan struct{})
	var applied atomic.Bool
	own := []doctor.Check{{
		Name:   "app.keys",
		Title:  "Shortcuts",
		Area:   doctor.AreaSystem,
		Order:  20,
		Client: true,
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
	}}
	answer := func(ctx context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest {
		run := ask.GetRun()
		plan, err := doctor.Pick(own, doctor.Ask{Only: run.GetOnly(), Live: run.GetLive(), Offline: run.GetOffline(),
			Repair: run.GetRepair(), Finding: run.GetFinding(), Client: true})
		if err != nil {
			return &doctorv1.AnswerRequest{Error: err.Error()}
		}
		said := lang.Of(ctx)
		out := &doctorv1.AnswerRequest{Plan: doctor.Planned(said, plan)}
		if ask.GetPlanOnly() {
			return out
		}
		for _, check := range plan {
			findings, err := check.Run(ctx, nil)
			if err != nil {
				return &doctorv1.AnswerRequest{Error: err.Error()}
			}
			result := doctor.Result{Check: check, Findings: findings}
			for _, finding := range findings {
				if ref := check.Ref(finding); run.GetRepair() && finding.Repair != nil && (run.GetFinding() == "" || run.GetFinding() == ref) {
					told, err := finding.Repair(ctx)
					result.Repairs = append(result.Repairs, doctor.Repaired{Finding: ref, Said: told, Err: err})
				}
			}
			out.Results = append(out.Results, doctor.Resulted(said, result))
		}
		return out
	}

	id := client.NewIdentity("default")
	conn := client.InProcess(srv.Services, id)
	startFakeClient(t, probe.verbs, id, conn, answer)

	// The client plans only its own checks, and a filter naming a server check leaves its plan empty instead of failing.
	if plan, err := doctor.Pick(own, doctor.Ask{Only: []string{"sys.server"}, Client: true}); err != nil || len(plan) != 0 {
		t.Fatalf("client plan for a server check = %v, %v, want empty", plan, err)
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()
	stream, err := doctorv1connect.NewDoctorServiceClient(conn).Run(runCtx, &doctorv1.RunRequest{
		Repair:  true,
		Finding: "app.keys/leader",
	})
	if err != nil {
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
		t.Fatal("timed out waiting for client repair to start")
	}

	cancelRun()

	select {
	case <-repairCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("canceling repair Run did not cancel client repair context")
	}
	<-runDone
	if applied.Load() {
		t.Fatal("client repair applied despite cancellation")
	}
}

func setupDoctorCapabilityServer(t *testing.T, checks ...doctor.Check) (*server.Server, *Verbs) {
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
	serverserver.Register(srv)
	verbs := Register(srv, cfg, dr)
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
	return srv, verbs
}

func TestDoctorClientAwait(t *testing.T) {
	srv, verbs := setupDoctorCapabilityServer(t)

	// Empty window returns ErrNoClient.
	if err := verbs.Await(t.Context(), ""); !errors.Is(err, server.ErrNoClient) {
		t.Fatalf("Await(\"\") = %v, want ErrNoClient", err)
	}
	var nilVerbs *Verbs
	if err := nilVerbs.Await(t.Context(), "0000000000000001"); !errors.Is(err, server.ErrNoClient) {
		t.Fatalf("nil Verbs Await = %v, want ErrNoClient", err)
	}

	// Canceled context unblocks Await with the context error.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := verbs.Await(canceledCtx, "0000000000000001"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Await(canceled) = %v, want context.Canceled", err)
	}

	// Await blocks until the client opens Asks, then returns immediately on later calls.
	id := client.NewIdentity("default")
	conn := client.InProcess(srv.Services, id)
	waited := make(chan error, 1)
	go func() {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()
		waited <- verbs.Await(ctx, id.ID())
	}()

	streamCtx, stopStream := context.WithCancel(t.Context())
	defer stopStream()
	stream, err := doctorv1connect.NewDoctorClientServiceClient(conn).Asks(streamCtx, &doctorv1.AsksRequest{})
	if err != nil {
		t.Fatalf("Asks() failed: %v", err)
	}
	defer stream.Close()

	if err := <-waited; err != nil {
		t.Fatalf("Await returned error after Asks opened: %v", err)
	}
	if err := verbs.Await(t.Context(), id.ID()); err != nil {
		t.Fatalf("Await on already-open stream = %v, want nil", err)
	}
}

func TestDoctorClientCapabilityGatingAndDowngrade(t *testing.T) {
	srv, verbs := setupDoctorCapabilityServer(t, serverCheck())

	// Offers advertises canonical server.RequestDoctor.
	probeConn := client.InProcess(srv.Services, client.NewIdentity("default"))
	caps, err := serverv1connect.NewServerServiceClient(probeConn).Capabilities(t.Context(), &serverv1.CapabilitiesRequest{})
	if err != nil {
		t.Fatalf("Capabilities() failed: %v", err)
	}
	if !slices.Contains(caps.GetRequests(), server.RequestDoctor) {
		t.Fatalf("Capabilities.Requests = %v, want %q", caps.GetRequests(), server.RequestDoctor)
	}

	expectRefused := func(t *testing.T, declare *serverv1.DeclareRequest, said string) {
		t.Helper()
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		if _, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), declare); err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		stream, err := doctorv1connect.NewDoctorClientServiceClient(conn).Asks(t.Context(), &doctorv1.AsksRequest{})
		if err == nil {
			defer stream.Close()
			_, err = stream.Receive()
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), said) {
			t.Fatalf("Asks() err = %v, want CodeFailedPrecondition saying %q", err, said)
		}
	}

	t.Run("a caller without a window ID is refused", func(t *testing.T) {
		stream, err := doctorv1connect.NewDoctorClientServiceClient(client.InProcess(srv.Services, nil)).Asks(t.Context(),
			&doctorv1.AsksRequest{})
		if err == nil {
			defer stream.Close()
			_, err = stream.Receive()
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition ||
			!strings.Contains(err.Error(), "Only a client that identifies itself can run its own checks.") {
			t.Fatalf("Asks() without a window = %v, want CodeFailedPrecondition", err)
		}
	})

	t.Run("server_requests false refuses Asks", func(t *testing.T) {
		expectRefused(t, &serverv1.DeclareRequest{ServerRequests: proto.Bool(false)},
			"This client did not declare support for doctor requests.")
	})

	t.Run("handled_requests omitting doctor refuses Asks", func(t *testing.T) {
		expectRefused(t, &serverv1.DeclareRequest{HandledRequests: []string{server.RequestApproval}},
			"This client did not declare support for doctor requests.")
	})

	t.Run("server_requests true allows Asks", func(t *testing.T) {
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		resp, err := serverv1connect.NewServerServiceClient(conn).Declare(t.Context(), &serverv1.DeclareRequest{ServerRequests: proto.Bool(true)})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Contains(resp.GetNegotiatedRequests(), server.RequestDoctor) {
			t.Fatalf("NegotiatedRequests = %v, want %q", resp.GetNegotiatedRequests(), server.RequestDoctor)
		}
		startFakeClient(t, verbs, id, conn, func(context.Context, *doctorv1.Ask) *doctorv1.AnswerRequest {
			return &doctorv1.AnswerRequest{Plan: &doctorv1.ChecksResponse{}}
		})
	})

	t.Run("explicit doctor allowed and mid-stream downgrade stops delivery", func(t *testing.T) {
		id := client.NewIdentity("default")
		conn := client.InProcess(srv.Services, id)
		srvClient := serverv1connect.NewServerServiceClient(conn)
		resp, err := srvClient.Declare(t.Context(), &serverv1.DeclareRequest{
			HandledRequests: []string{server.RequestDoctor},
			ClientFeatures:  []string{"markdown.stream"},
		})
		if err != nil {
			t.Fatalf("Declare() failed: %v", err)
		}
		if !slices.Equal(resp.GetNegotiatedRequests(), []string{server.RequestDoctor}) {
			t.Fatalf("NegotiatedRequests = %v, want [doctor]", resp.GetNegotiatedRequests())
		}
		if !srv.Windows.HasFeature(id.ID(), "markdown.stream") {
			t.Fatal("HasFeature(markdown.stream) = false, want true")
		}

		var askCalls atomic.Int32
		keysCheck := &doctorv1.Check{Name: "app.keys", Title: "Shortcuts", Area: string(doctor.AreaSystem), Order: 20, Client: true}
		startFakeClient(t, verbs, id, conn, func(_ context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest {
			askCalls.Add(1)
			if ask.GetPlanOnly() {
				return &doctorv1.AnswerRequest{Plan: &doctorv1.ChecksResponse{Checks: []*doctorv1.Check{keysCheck}}}
			}
			return &doctorv1.AnswerRequest{Results: []*doctorv1.Result{{
				Check:    keysCheck,
				Findings: []*doctorv1.Finding{{Status: doctorv1.Status_STATUS_GOOD, Text: "Keys ok", Ref: "app.keys/ok"}},
			}}}
		})

		results, _ := collectDoctorRun(t, conn, &doctorv1.RunRequest{})
		if findResult(results, "app.keys") == nil {
			t.Fatal("expected app.keys result while client handles doctor")
		}
		callsBefore := askCalls.Load()

		// Downgrade declaration to drop doctor while the Asks stream stays open.
		resp, err = srvClient.Declare(t.Context(), &serverv1.DeclareRequest{HandledRequests: []string{server.RequestApproval}})
		if err != nil {
			t.Fatalf("downgrade Declare() failed: %v", err)
		}
		if slices.Contains(resp.GetNegotiatedRequests(), server.RequestDoctor) {
			t.Fatalf("NegotiatedRequests after downgrade = %v, should omit doctor", resp.GetNegotiatedRequests())
		}

		results, _ = collectDoctorRun(t, conn, &doctorv1.RunRequest{})
		if findResult(results, "app.keys") != nil {
			t.Fatal("downgraded client still contributed app.keys result")
		}
		if askCalls.Load() != callsBefore {
			t.Fatalf("askCalls after downgrade = %d, want %d", askCalls.Load(), callsBefore)
		}
	})
}
