package slash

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
	"github.com/lotekrelay/icebath/v2/internal/logs"
	logsserver "github.com/lotekrelay/icebath/v2/internal/logs/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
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

// TestAWebClientHeldToOneProfileReadsItsOwnLogs verifies that /logs from an icebath client on a connection held to one profile reads that
// profile's logs alone, never the shared logs that hold the records of every profile.
func TestAWebClientHeldToOneProfileReadsItsOwnLogs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	lg := logs.New(cfg)
	srv := server.New(cfg)
	check := &probe{}
	srv.Register(check)
	c := commands{verbs: logsserver.Register(srv, cfg, lg)}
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
	for path, message := range map[string]string{filepath.Join(lg.Folder(), logs.Main): "every profile record",
		filepath.Join(lg.FolderOf("helper"), logs.Main): "helper record"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		line := `{"level":"info","time":"2026-12-20T09:00:00Z","message":"` + message + `"}` + "\n"
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)

	ask := server.TicketAsk{Profile: "helper", Instance: srv.Instance(), Purpose: server.PurposeInteractive, Scope: server.ScopeProfile}
	var issued server.TicketAnswer
	if err := server.Query(t.Context(), dir, server.VerbTicket, ask, &issued); err != nil {
		t.Fatalf("mint ticket: %v", err)
	}
	var said string
	var ran bool
	check.mu.Lock()
	check.run = func(ctx context.Context) {
		ran = true
		said, err = c.logs(ctx, &slash.Call{Platform: "web", Config: cfg.In("helper"), Argument: "icebath"})
	}
	check.mu.Unlock()
	request, rerr := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+hosted.Address()+"/v1/probe", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	request.Header.Set(server.TicketHeader, issued.Ticket)
	request.Header.Set(server.ProfileHeader, "helper")
	response, rerr := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
	if rerr != nil {
		t.Fatal(rerr)
	}
	response.Body.Close()
	if !ran {
		t.Fatalf("probe status = %d and the command never ran", response.StatusCode)
	}
	if err != nil || strings.Contains(said, "every profile") || !strings.Contains(said, "helper record") {
		t.Fatalf("/logs from a web client held to helper = %q, %v, want the helper record alone", said, err)
	}
}
