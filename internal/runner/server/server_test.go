package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	runnerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1"
)

// probe runs the test callback inside a request context authenticated by a ticket.
type probe struct {
	mu  sync.Mutex
	run func(ctx context.Context) error
}

func (*probe) Mount(*connect.Server) {}

func (p *probe) Routes(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
	mux.HandleFunc("GET /v1/probe", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		run := p.run
		p.mu.Unlock()
		if run != nil {
			_ = run(r.Context())
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (p *probe) withTicket(t *testing.T, dir string, srv *server.Server, addr string, ask server.TicketAsk, fn func(context.Context) error) {
	t.Helper()
	ask.Instance = srv.Instance()
	var issued server.TicketAnswer
	if err := server.Query(t.Context(), dir, server.VerbTicket, ask, &issued); err != nil {
		t.Fatalf("mint ticket (%+v): %v", ask, err)
	}
	var (
		ran bool
		got error
	)
	p.mu.Lock()
	p.run = func(ctx context.Context) error {
		ran = true
		got = fn(ctx)
		return got
	}
	p.mu.Unlock()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/v1/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(server.TicketHeader, issued.Ticket)
	if ask.Profile != "" {
		request.Header.Set(server.ProfileHeader, ask.Profile)
	}
	response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent || !ran {
		t.Fatalf("probe status = %d (ran=%t), want 204", response.StatusCode, ran)
	}
	if got != nil {
		t.Fatal(got)
	}
}

type testStarter struct {
	name   string
	claims bool
	plan   func(ctx context.Context) error
}

func (*testStarter) Sources() []runner.Source { return nil }

func (s *testStarter) Service() runner.Service {
	return runner.Service{Name: s.name, Title: "Service " + s.name, Claims: s.claims}
}

func (s *testStarter) Start(ctx context.Context, _ *runner.Runner) error {
	if s.plan != nil {
		return s.plan(ctx)
	}
	<-ctx.Done()
	return nil
}

type unreadyStarter struct {
	*testStarter
	why string
}

func (u *unreadyStarter) Unready() string { return u.why }

func waitUntil(t *testing.T, timeout time.Duration, check func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func setupHarness(t *testing.T, registrants ...runner.Registrant) (*config.Config, *runner.Runner, *server.Server, *probe, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })

	srv := server.New(cfg)
	check := &probe{}
	srv.Register(check)

	rn := runner.New(cfg, nil, &sessions.Registry{}, nil)
	for _, r := range registrants {
		rn.Register(r)
	}

	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "helper", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("helper"); err != nil {
		t.Fatal(err)
	}

	rn.Start(t.Context())
	t.Cleanup(func() { rn.Close() })
	waitUntil(t, 5*time.Second, func() bool { return rn.Claimed("helper") }, "helper profile claim")

	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)

	return cfg, rn, srv, check, hosted.Address()
}

func problemNames(problems []server.Problem) []string {
	out := make([]string, 0, len(problems))
	for _, p := range problems {
		out = append(out, p.Name)
	}
	slices.Sort(out)
	return out
}

func TestUnwellAndControlRespectScopedGrants(t *testing.T) {
	helperSvc := &unreadyStarter{
		testStarter: &testStarter{name: "helper-unwell", claims: true},
		why:         "Helper warming.",
	}
	hostSvc := &unreadyStarter{
		testStarter: &testStarter{name: "host-unwell", claims: false},
		why:         "Host warming.",
	}
	cfg, rn, srv, check, addr := setupHarness(t, helperSvc, hostSvc)

	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, met, err := rn.Await(waitCtx, nil, runner.UntilUp, false, 0); err != nil || !met {
		t.Fatalf("services did not start: met=%t err=%v", met, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		unwell := 0
		for _, st := range rn.Here() {
			if st.Unwell() != "" {
				unwell++
			}
		}
		return unwell == 2
	}, "both services unhealthy")

	svc := &service{config: cfg, runner: rn}

	// Plain context sees both unhealthy services.
	if got := problemNames(svc.Unwell(context.Background())); !slices.Equal(got, []string{"helper-unwell", "host-unwell"}) {
		t.Fatalf("plain Unwell = %v, want [helper-unwell host-unwell]", got)
	}

	// Host-scoped grant also sees both unhealthy services.
	hostAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeHost}
	check.withTicket(t, cfg.Dir(), srv, addr, hostAsk, func(ctx context.Context) error {
		if got := problemNames(svc.Unwell(ctx)); !slices.Equal(got, []string{"helper-unwell", "host-unwell"}) {
			t.Errorf("host-scoped Unwell = %v, want [helper-unwell host-unwell]", got)
		}
		return nil
	})

	// Helper-scoped grant sees only helper-unwell and cannot run Control.
	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, cfg.Dir(), srv, addr, helperAsk, func(ctx context.Context) error {
		if got := problemNames(svc.Unwell(ctx)); !slices.Equal(got, []string{"helper-unwell"}) {
			t.Errorf("helper-scoped Unwell = %v, want [helper-unwell]", got)
		}
		_, err := svc.Control(ctx, &runnerv1.ControlRequest{Name: "helper-unwell", Verb: runner.VerbDown})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("scoped Control code = %v (err=%v), want CodePermissionDenied", connect.CodeOf(err), err)
		}
		if ce, ok := errors.AsType[*connect.Error](err); !ok || ce.Message() != runner.HostOnly {
			t.Errorf("scoped Control message = %v, want %q", err, runner.HostOnly)
		}
		return nil
	})

	// Other-scoped grant sees neither helper-unwell (another profile's service) nor host-unwell.
	otherAsk := server.TicketAsk{Profile: "other", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, cfg.Dir(), srv, addr, otherAsk, func(ctx context.Context) error {
		if got := problemNames(svc.Unwell(ctx)); len(got) != 0 {
			t.Errorf("other-scoped Unwell = %v, want empty", got)
		}
		return nil
	})
}

func TestScopedServicesListsStoppedClaimsAndUnwellReportsCrashed(t *testing.T) {
	sched := &testStarter{name: "sched", claims: true}
	crasher := &unreadyStarter{
		testStarter: &testStarter{
			name:   "crasher",
			claims: true,
			plan:   func(context.Context) error { return errors.New("crasher failed") },
		},
		why: "Starting.",
	}
	cfg, rn, srv, check, addr := setupHarness(t, sched, crasher)

	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, met, err := rn.Await(waitCtx, []string{"sched"}, runner.UntilUp, false, 0); err != nil || !met {
		t.Fatalf("sched did not start: met=%t err=%v", met, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		for _, st := range rn.Here() {
			if st.Name == "crasher" && st.Last.Died() && !st.Up && st.Unwell() != "" {
				return true
			}
		}
		return false
	}, "crasher crash recorded")

	if _, err := rn.Control("sched", runner.VerbDown, 0); err != nil {
		t.Fatalf("stop sched: %v", err)
	}
	downCtx, downCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer downCancel()
	if _, met, err := rn.Await(downCtx, []string{"sched"}, runner.UntilDown, false, 0); err != nil || !met {
		t.Fatalf("sched did not stop: met=%t err=%v", met, err)
	}

	svc := &service{config: cfg, runner: rn}
	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, cfg.Dir(), srv, addr, helperAsk, func(ctx context.Context) error {
		resp, err := svc.Services(ctx, &runnerv1.ServicesRequest{})
		if err != nil {
			return fmt.Errorf("scoped Services: %w", err)
		}
		var foundSched *runnerv1.Service
		for _, item := range resp.GetServices() {
			if item.GetName() == "sched" {
				foundSched = item
				break
			}
		}
		if foundSched == nil {
			t.Errorf("scoped Services omitted stopped claims service sched: %v", resp.GetServices())
		} else {
			if foundSched.GetUp() {
				t.Errorf("sched Up = true, want false")
			}
			if !slices.Equal(foundSched.GetProfiles(), []string{"helper"}) {
				t.Errorf("sched Profiles = %v, want [helper]", foundSched.GetProfiles())
			}
		}

		problems := svc.Unwell(ctx)
		foundCrasher := false
		for _, p := range problems {
			if p.Name == "crasher" && p.Why != "" {
				foundCrasher = true
				break
			}
		}
		if !foundCrasher {
			t.Errorf("scoped Unwell = %+v, want crasher problem", problems)
		}
		return nil
	})
}
