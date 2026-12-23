package status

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
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/status"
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

func findRow(sections []status.Section, label string) (status.Row, bool) {
	for _, sec := range sections {
		for _, row := range sec.Rows {
			if row.Label == label {
				return row, true
			}
		}
	}
	return status.Row{}, false
}

func hasElsewhereRow(sections []status.Section) bool {
	for _, sec := range sections {
		for _, row := range sec.Rows {
			if strings.Contains(row.Label, "services, process") {
				return true
			}
		}
	}
	return false
}

func TestReportSectionsCountsOnlyReachedProfileServices(t *testing.T) {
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
	if _, met, err := rn.Await(upCtx, nil, runner.UntilReady, false, 0); err != nil || !met {
		t.Fatalf("local services not ready: met=%t err=%v", met, err)
	}
	if _, met, err := peer.Await(upCtx, nil, runner.UntilReady, false, 0); err != nil || !met {
		t.Fatalf("peer service not ready: met=%t err=%v", met, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		for _, st := range rn.Services() {
			if st.Elsewhere && st.Name == "other-svc" && st.Ready && slices.Equal(st.Profiles, []string{"other"}) {
				return true
			}
		}
		return false
	}, "peer published ready other-svc")

	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)

	rep := report{runner: rn}

	// Helper-scoped grant sees only helper-svc locally and hides both host-svc and peer's other-svc.
	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, dir, srv, hosted.Address(), helperAsk, func(ctx context.Context) error {
		full := rep.Sections(ctx, status.Ask{Config: cfg, Depth: status.Full})
		row, ok := findRow(full, "Services")
		if !ok {
			return fmt.Errorf("helper-scoped full report missing Services row")
		}
		if row.Value != "1 service here, all healthy" || len(row.Rows) != 1 || row.Rows[0].Label != "Service helper-svc" {
			t.Errorf("helper-scoped Services row = %q (rows=%+v), want 1 service here (helper-svc)", row.Value, row.Rows)
		}
		if hasElsewhereRow(full) {
			t.Errorf("helper-scoped report leaked peer other-svc row: %+v", full)
		}

		brief := rep.Sections(ctx, status.Ask{Config: cfg, Depth: status.Brief})
		briefRow, ok := findRow(brief, "Services")
		if !ok || briefRow.Value != "1 service here, all healthy" {
			t.Errorf("helper-scoped brief Services row = %+v (ok=%t), want 1 service here, all healthy", briefRow, ok)
		}
		return nil
	})

	// Other-scoped grant sees zero local services and only peer's other-svc in elsewhere rows.
	otherAsk := server.TicketAsk{Profile: "other", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, dir, srv, hosted.Address(), otherAsk, func(ctx context.Context) error {
		full := rep.Sections(ctx, status.Ask{Config: cfg, Depth: status.Full})
		row, ok := findRow(full, "Services")
		if !ok {
			return fmt.Errorf("other-scoped full report missing Services row")
		}
		if row.Value != "None running in this process" || len(row.Rows) != 0 {
			t.Errorf("other-scoped Services row = %q (rows=%+v), want None running in this process", row.Value, row.Rows)
		}
		if !hasElsewhereRow(full) {
			t.Errorf("other-scoped report omitted peer other-svc row: %+v", full)
		}
		return nil
	})

	// Plain context sees both local services and peer's other-svc.
	plain := rep.Sections(context.Background(), status.Ask{Config: cfg, Depth: status.Full})
	row, ok := findRow(plain, "Services")
	if !ok {
		t.Fatalf("plain full report missing Services row")
	}
	if row.Value != "2 services here, all healthy" || len(row.Rows) != 2 {
		t.Errorf("plain Services row = %q (rows=%+v), want 2 services here, all healthy", row.Value, row.Rows)
	}
	if !hasElsewhereRow(plain) {
		t.Errorf("plain report missing peer service row: %+v", plain)
	}
}
