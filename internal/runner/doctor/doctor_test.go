package doctor

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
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
}

func (*testStarter) Sources() []runner.Source { return nil }

func (s *testStarter) Service() runner.Service {
	return runner.Service{Name: s.name, Title: "Service " + s.name, Claims: s.claims}
}

func (*testStarter) Start(ctx context.Context, _ *runner.Runner) error {
	<-ctx.Done()
	return nil
}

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

func TestServicesCheckScopesFindingsAndRefusesScopedRepair(t *testing.T) {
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
	rn.Register(&testStarter{name: "helper-svc", claims: true})
	rn.Register(&testStarter{name: "host-svc", claims: false})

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

	// Start a peer runner claiming the other profile so Services includes another profile's service too.
	cfgOther := config.New(dir)
	t.Cleanup(func() { cfgOther.Close() })
	peer := runner.New(cfgOther, nil, &sessions.Registry{}, nil)
	peer.Register(&testStarter{name: "other-svc", claims: true})
	if err := cfgOther.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfgOther.Use("other"); err != nil {
		t.Fatal(err)
	}
	peer.Start(t.Context())
	t.Cleanup(func() { peer.Close() })
	waitUntil(t, 5*time.Second, func() bool { return peer.Claimed("other") }, "other profile claim")

	upCtx, upCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer upCancel()
	if _, met, err := rn.Await(upCtx, nil, runner.UntilUp, false, 0); err != nil || !met {
		t.Fatalf("local services did not start: met=%t err=%v", met, err)
	}
	if _, met, err := peer.Await(upCtx, nil, runner.UntilUp, false, 0); err != nil || !met {
		t.Fatalf("peer service did not start: met=%t err=%v", met, err)
	}

	// Hold every service so each produces a held finding with a Repair callback.
	for _, name := range []string{"helper-svc", "host-svc"} {
		if _, err := rn.Control(name, runner.VerbDown, 0); err != nil {
			t.Fatalf("stop %s: %v", name, err)
		}
	}
	if _, err := peer.Control("other-svc", runner.VerbDown, 0); err != nil {
		t.Fatalf("stop other-svc: %v", err)
	}
	downCtx, downCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer downCancel()
	if _, met, err := rn.Await(downCtx, nil, runner.UntilDown, false, 0); err != nil || !met {
		t.Fatalf("local services did not stop: met=%t err=%v", met, err)
	}
	if _, met, err := peer.Await(downCtx, nil, runner.UntilDown, false, 0); err != nil || !met {
		t.Fatalf("peer service did not stop: met=%t err=%v", met, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		for _, st := range rn.Services() {
			if st.Elsewhere && st.Name == "other-svc" && st.Held && slices.Equal(st.Profiles, []string{"other"}) {
				return true
			}
		}
		return false
	}, "peer published held other-svc")

	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)

	c := checks{runner: rn}

	// Scoped to helper: only held:helper-svc appears, and its Repair refuses with HostOnly without changing the service.
	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, dir, srv, hosted.Address(), helperAsk, func(ctx context.Context) error {
		findings, err := c.services(ctx, cfg)
		if err != nil {
			return fmt.Errorf("scoped services check: %w", err)
		}
		if len(findings) != 1 || findings[0].Key != "held:helper-svc" {
			return fmt.Errorf("helper-scoped findings = %+v, want only held:helper-svc", findings)
		}
		if findings[0].Repair == nil {
			return fmt.Errorf("held:helper-svc missing Repair callback")
		}
		_, err = findings[0].Repair(ctx)
		if err == nil || err.Error() != runner.HostOnly {
			t.Errorf("scoped Repair err = %v, want %q", err, runner.HostOnly)
		}
		for _, st := range rn.Here() {
			if st.Name == "helper-svc" && (!st.Held || st.Up || st.Wanted) {
				t.Errorf("scoped Repair mutated helper-svc: Held=%t Up=%t Wanted=%t", st.Held, st.Up, st.Wanted)
			}
		}
		return nil
	})

	// Scoped to other: only peer's held:other-svc appears.
	otherAsk := server.TicketAsk{Profile: "other", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, dir, srv, hosted.Address(), otherAsk, func(ctx context.Context) error {
		findings, err := c.services(ctx, cfg)
		if err != nil {
			return fmt.Errorf("other-scoped services check: %w", err)
		}
		if len(findings) != 1 || !strings.HasPrefix(findings[0].Key, "held:other-svc@") {
			t.Errorf("other-scoped findings = %+v, want only held:other-svc@<pid>", findings)
		}
		return nil
	})

	// Plain context sees every finding and Repair starts helper-svc.
	findings, err := c.services(context.Background(), cfg)
	if err != nil {
		t.Fatalf("plain services check: %v", err)
	}
	var helperFinding *doctor.Finding
	hasHost, hasOther := false, false
	for i := range findings {
		switch {
		case findings[i].Key == "held:helper-svc":
			helperFinding = &findings[i]
		case findings[i].Key == "held:host-svc":
			hasHost = true
		case strings.HasPrefix(findings[i].Key, "held:other-svc@"):
			hasOther = true
		}
	}
	if helperFinding == nil || !hasHost || !hasOther {
		t.Fatalf("plain findings = %+v, want helper-svc, host-svc, and other-svc", findings)
	}
	if _, err := helperFinding.Repair(context.Background()); err != nil {
		t.Fatalf("plain Repair(helper-svc): %v", err)
	}
	startCtx, startCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer startCancel()
	if _, met, err := rn.Await(startCtx, []string{"helper-svc"}, runner.UntilUp, false, 0); err != nil || !met {
		t.Fatalf("plain Repair did not start helper-svc: met=%t err=%v", met, err)
	}
	for _, st := range rn.Here() {
		if st.Name == "helper-svc" && (st.Held || !st.Wanted || !st.Up) {
			t.Errorf("after plain Repair: Held=%t Wanted=%t Up=%t, want false/true/true", st.Held, st.Wanted, st.Up)
		}
	}
}
