package slash

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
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

type stubStore struct {
	sessions.Store
	session *sessionsv1.Session
}

func (s stubStore) Get(_ context.Context, _ string) (*sessionsv1.Session, error) {
	return s.session, nil
}

type stubStores map[string]sessions.Store

func (s stubStores) Stores() map[string]sessions.Store { return s }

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

func standingOf(rn *runner.Runner, name string) (runner.Standing, bool) {
	for _, st := range rn.Here() {
		if st.Name == name {
			return st, true
		}
	}
	return runner.Standing{}, false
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

func TestServicesSlashEnforcesScopedVisibilityAndHostOnlyControl(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })

	sessHost := sessions.New(cfg, nil)
	sessHost.Register(stubStores{"sqlite": stubStore{session: &sessionsv1.Session{Id: "s1", Profile: "helper"}}})
	engine := access.New(cfg)

	srv := server.New(cfg)
	check := &probe{}
	srv.Register(check)

	rn := runner.New(cfg, nil, &sessHost.Registry, nil)
	rn.Register(&testStarter{name: "helper-service", claims: true})
	rn.Register(&testStarter{name: "other-service", claims: false})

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
	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, met, err := rn.Await(waitCtx, nil, runner.UntilReady, false, 0); err != nil || !met {
		t.Fatalf("services failed to become ready: met=%t err=%v", met, err)
	}

	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)

	reg := slash.New()
	Register(reg, cfg, rn, srv, engine, &sessHost.Registry)
	var run func(context.Context, *slash.Call) (string, error)
	for _, cmd := range reg.Commands(cfg) {
		if cmd.Name == "services" {
			run = cmd.Run
			break
		}
	}
	if run == nil {
		t.Fatal("services command not registered")
	}

	invoke := func(ctx context.Context, arg string) (string, error) {
		return run(ctx, &slash.Call{SessionID: "s1", Platform: "", Config: cfg, Argument: arg})
	}

	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	otherAsk := server.TicketAsk{Profile: "other", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	hostAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeHost}

	check.withTicket(t, dir, srv, hosted.Address(), helperAsk, func(ctx context.Context) error {
		out, err := invoke(ctx, "list")
		if err != nil {
			return fmt.Errorf("scoped list: %w", err)
		}
		if !strings.Contains(out, "helper-service") {
			t.Errorf("scoped list missing helper-service:\n%s", out)
		}
		if strings.Contains(out, "other-service") {
			t.Errorf("scoped list leaked other-service:\n%s", out)
		}

		_, err = invoke(ctx, "wait up other-service for 1s")
		if err == nil || !strings.Contains(err.Error(), `Unknown service "other-service"`) {
			t.Errorf("scoped wait up other-service err = %v, want unknown service error", err)
		}

		if _, err := rn.Control("other-service", runner.VerbDown, 0); err != nil {
			return fmt.Errorf("stop other-service: %w", err)
		}
		downCtx, downCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer downCancel()
		if _, met, err := rn.Await(downCtx, []string{"other-service"}, runner.UntilDown, false, 0); err != nil || !met {
			return fmt.Errorf("other-service did not stop: met=%t err=%w", met, err)
		}

		waited, err := invoke(ctx, "wait up")
		if err != nil {
			return fmt.Errorf("scoped wait up: %w", err)
		}
		if !strings.Contains(waited, "All targeted services are up.") || strings.Contains(waited, "Not all targeted services") {
			t.Errorf("scoped wait up = %q, want all targeted services up", waited)
		}

		if _, err := rn.Control("other-service", runner.VerbUp, 0); err != nil {
			return fmt.Errorf("restart other-service: %w", err)
		}
		upCtx, upCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer upCancel()
		if _, met, err := rn.Await(upCtx, []string{"other-service"}, runner.UntilUp, false, 0); err != nil || !met {
			return fmt.Errorf("other-service did not restart: met=%t err=%w", met, err)
		}

		before, ok := standingOf(rn, "helper-service")
		if !ok {
			return fmt.Errorf("helper-service not registered")
		}
		for _, verb := range []string{runner.VerbUp, runner.VerbDown, runner.VerbOnce, runner.VerbRestart} {
			_, err := invoke(ctx, verb+" helper-service")
			want := "/services " + verb + " starts and stops the services every profile shares, so it runs only on a connection that " +
				"reaches every profile of this server."
			if err == nil || err.Error() != want {
				t.Errorf("scoped %s err = %v, want %q", verb, err, want)
			}
			after, ok := standingOf(rn, "helper-service")
			if !ok {
				return fmt.Errorf("helper-service missing after %s", verb)
			}
			if after.Held != before.Held || after.Wanted != before.Wanted || after.Starts != before.Starts {
				t.Errorf("scoped %s changed helper-service standing from (Held=%t,Wanted=%t,Starts=%d) to (Held=%t,Wanted=%t,Starts=%d)",
					verb, before.Held, before.Wanted, before.Starts, after.Held, after.Wanted, after.Starts)
			}
		}
		return nil
	})

	check.withTicket(t, dir, srv, hosted.Address(), otherAsk, func(ctx context.Context) error {
		out, err := invoke(ctx, "list")
		if err != nil {
			return fmt.Errorf("other-profile list: %w", err)
		}
		if strings.Contains(out, "helper-service") || strings.Contains(out, "other-service") {
			t.Errorf("other-profile list leaked services:\n%s", out)
		}
		return nil
	})

	assertUnrestricted := func(label string, ctx context.Context) error {
		out, err := invoke(ctx, "list")
		if err != nil {
			return fmt.Errorf("%s list: %w", label, err)
		}
		if !strings.Contains(out, "helper-service") || !strings.Contains(out, "other-service") {
			t.Errorf("%s list missing services:\n%s", label, out)
		}
		if _, err := invoke(ctx, "down helper-service"); err != nil {
			return fmt.Errorf("%s down helper-service: %w", label, err)
		}
		downCtx, downCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer downCancel()
		if _, met, err := rn.Await(downCtx, []string{"helper-service"}, runner.UntilDown, false, 0); err != nil || !met {
			return fmt.Errorf("%s down did not stop helper-service: met=%t err=%w", label, met, err)
		}
		if st, ok := standingOf(rn, "helper-service"); !ok || !st.Held || st.Wanted {
			t.Errorf("%s after down: ok=%t Held=%t Wanted=%t, want Held=true Wanted=false", label, ok, st.Held, st.Wanted)
		}
		if _, err := invoke(ctx, "up helper-service"); err != nil {
			return fmt.Errorf("%s up helper-service: %w", label, err)
		}
		upCtx, upCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer upCancel()
		if _, met, err := rn.Await(upCtx, []string{"helper-service"}, runner.UntilUp, false, 0); err != nil || !met {
			return fmt.Errorf("%s up did not start helper-service: met=%t err=%w", label, met, err)
		}
		if st, ok := standingOf(rn, "helper-service"); !ok || st.Held || !st.Wanted {
			t.Errorf("%s after up: ok=%t Held=%t Wanted=%t, want Held=false Wanted=true", label, ok, st.Held, st.Wanted)
		}
		return nil
	}

	check.withTicket(t, dir, srv, hosted.Address(), hostAsk, func(ctx context.Context) error {
		return assertUnrestricted("host-scoped", ctx)
	})
	if err := assertUnrestricted("plain", context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The health line says what serves and where: a server inside a program for that program's own clients, a server at its address, a
// server that listens nowhere, and one with problems. Services of other processes are headed by what each process is.
func TestHealthSaysWhatServesAndWhere(t *testing.T) {
	trouble := []server.Problem{{Name: "chatapps", Title: "Chat apps", Why: "Default Telegram failed to connect."}}
	for _, c := range []struct {
		name   string
		health server.Health
		want   string
	}{
		{"inside a program", server.Health{Inside: true},
			"icebath is healthy: serving the clients of the program it runs in, with all desired services up and ready."},
		{"at an address", server.Health{At: "127.0.0.1:7433"},
			"icebath is healthy: serving at 127.0.0.1:7433 with all desired services up and ready."},
		{"listening nowhere", server.Health{},
			"This icebath server is not listening on any address, so health checks are unavailable."},
		{"inside a program with a problem", server.Health{Inside: true, Problems: trouble},
			"icebath is unhealthy:\n  Chat apps: Default Telegram failed to connect."},
	} {
		if got, _, _ := strings.Cut(said(c.health, nil), "\n\n"); got != c.want {
			t.Errorf("%s: said %q, want %q", c.name, got, c.want)
		}
	}
	got := said(server.Health{At: "127.0.0.1:7433"}, []runner.Standing{{PID: 41, Elsewhere: true}, {PID: 42, Server: true, Elsewhere: true}})
	for _, want := range []string{"\nIn a program with an embedded icebath server, process 41:\n", "\nIn a standalone icebath server, process 42:\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("said %q, want a heading %q", got, want)
		}
	}
}
