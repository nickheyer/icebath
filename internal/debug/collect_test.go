package debug

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// twoLogs is a status registrant offering one log inside the profile folder and one in the shared logs folder.
type twoLogs struct{ mine, shared string }

func (twoLogs) Sections(context.Context, status.Ask) []status.Section { return nil }

func (l twoLogs) Logs(*config.Config) []status.Log {
	return []status.Log{{Title: "Profile log", Path: l.mine}, {Title: "Shared log", Path: l.shared}}
}

// collecting runs the test callback inside a request context authenticated by a ticket.
type collecting struct {
	mu  sync.Mutex
	run func(ctx context.Context)
}

func (*collecting) Mount(*connect.Server) {}

func (p *collecting) Routes(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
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

// TestTheReportForOneProfileHoldsItsOwnLogs verifies that the full debug report collected for a connection held to one profile holds
// the logs inside that profile's folder alone, while a connection for every profile also gets the shared logs.
func TestTheReportForOneProfileHoldsItsOwnLogs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	st := status.New(cfg)
	d := New(cfg, st)
	srv := server.New(cfg)
	probe := &collecting{}
	srv.Register(probe)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "helper"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("helper"); err != nil {
		t.Fatal(err)
	}
	logs := twoLogs{mine: filepath.Join(cfg.ProfileDir("helper"), "logs", "own.log"), shared: filepath.Join(dir, "logs", "shared.log")}
	for path, text := range map[string]string{logs.mine: "helper line\n", logs.shared: "every profile line\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st.Register(logs)
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	report := func(scope string) string {
		t.Helper()
		ask := server.TicketAsk{Profile: "helper", Instance: srv.Instance(), Purpose: server.PurposeInteractive, Scope: scope}
		var issued server.TicketAnswer
		if err := server.Query(t.Context(), dir, server.VerbTicket, ask, &issued); err != nil {
			t.Fatalf("mint ticket: %v", err)
		}
		var said string
		probe.mu.Lock()
		probe.run = func(ctx context.Context) {
			bundle := d.Collect(ctx, cfg.In("helper"), 0, false, SharedLogs(ctx))
			for _, part := range bundle.Parts {
				said += part.Text
			}
		}
		probe.mu.Unlock()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+hosted.Address()+"/v1/probe", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(server.TicketHeader, issued.Ticket)
		request.Header.Set(server.ProfileHeader, "helper")
		response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("probe status = %d", response.StatusCode)
		}
		return said
	}
	if held := report(server.ScopeProfile); !strings.Contains(held, "helper line") || strings.Contains(held, "every profile line") {
		t.Errorf("report for a connection held to helper = %q, want its own log alone", held)
	}
	if every := report(server.ScopeHost); !strings.Contains(every, "helper line") || !strings.Contains(every, "every profile line") {
		t.Errorf("report for a connection for every profile = %q, want both logs", every)
	}
}
