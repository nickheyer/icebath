package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	"github.com/lotekrelay/icebath/v2/internal/server"
	diagnosticsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/diagnostics/v1"
)

// probe runs the test callback inside a request context authenticated by a ticket.
type probe struct {
	mu  sync.Mutex
	run func(ctx context.Context)
}

func (*probe) Mount(*connect.Server) {}

func (p *probe) Routes(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
	mux.HandleFunc("GET /v1/probe", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		run := p.run
		p.mu.Unlock()
		if run != nil {
			run(r.Context())
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// as runs fn in the context of a request whose ticket ask mints.
func (p *probe) as(t *testing.T, dir string, srv *server.Server, addr string, ask server.TicketAsk, fn func(ctx context.Context)) {
	t.Helper()
	ask.Instance = srv.Instance()
	var issued server.TicketAnswer
	if err := server.Query(t.Context(), dir, server.VerbTicket, ask, &issued); err != nil {
		t.Fatalf("mint ticket (%+v): %v", ask, err)
	}
	var ran atomic.Bool
	p.mu.Lock()
	p.run = func(ctx context.Context) {
		ran.Store(true)
		fn(ctx)
	}
	p.mu.Unlock()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/v1/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(server.TicketHeader, issued.Ticket)
	request.Header.Set(server.ProfileHeader, ask.Profile)
	response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent || !ran.Load() {
		t.Fatalf("probe status = %d (ran=%t), want 204", response.StatusCode, ran.Load())
	}
}

// TestDumpsAndProfilesNeedAClientOnThisComputer verifies that DiagnosticsService makes and lists memory dumps and CPU profiles, which
// describe the whole process and every profile in it, only for a client on the computer that runs icebath connected for the whole
// settings folder (server.Here): a client elsewhere that signed in with the server's password and a connection held to one profile are
// refused before anything is recorded, while a local program with a host-wide interactive ticket lists the dumps.
func TestDumpsAndProfilesNeedAClientOnThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	s := &service{diagnostics: diagnostics.New(cfg)}
	srv := server.New(cfg)
	check := &probe{}
	srv.Register(check)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	refused := func(who string, ctx context.Context) {
		t.Helper()
		_, dumped := s.HeapDump(ctx, &diagnosticsv1.HeapDumpRequest{})
		_, listed := s.Dumps(ctx, &diagnosticsv1.DumpsRequest{})
		_, profiled := s.CpuProfile(ctx, &diagnosticsv1.CpuProfileRequest{})
		for name, err := range map[string]error{"HeapDump": dumped, "Dumps": listed, "CpuProfile": profiled} {
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("%s from %s = %v, want PermissionDenied", name, who, err)
			}
		}
	}
	// A request over the network with no ticket is a client that signed in with the server's password, wherever it runs.
	refused("a client elsewhere connected with the password", context.Background())
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	// The checks run on the test server's request goroutine, so they report with Errorf, never Fatal.
	held := server.TicketAsk{Profile: "default", Purpose: server.PurposeInteractive, Scope: server.ScopeProfile}
	check.as(t, dir, srv, hosted.Address(), held, func(ctx context.Context) {
		refused("a connection held to one profile", ctx)
	})
	every := server.TicketAsk{Profile: "default", Purpose: server.PurposeInteractive, Scope: server.ScopeHost}
	check.as(t, dir, srv, hosted.Address(), every, func(ctx context.Context) {
		if _, err := s.Dumps(ctx, &diagnosticsv1.DumpsRequest{}); err != nil {
			t.Errorf("Dumps from a local program with a host-wide ticket = %v, want the dumps listed", err)
		}
	})
	if dumps := s.diagnostics.Dumps(); len(dumps) != 0 {
		t.Errorf("a refused request recorded a dump: %v", dumps)
	}
}
