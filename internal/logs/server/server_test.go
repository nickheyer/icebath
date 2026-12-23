package server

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
	"github.com/lotekrelay/icebath/v2/internal/server"
	logsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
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
	ran := false
	p.mu.Lock()
	p.run = func(ctx context.Context) {
		ran = true
		fn(ctx)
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
}

// TestAConnectionHeldToOneProfileReadsItsOwnLogs verifies that a connection held to one profile lists and reads the logs inside that
// profile's folder alone, through LogsService and through /logs from an icebath client, while a connection for every profile also reads
// the shared logs that hold the records of every profile.
func TestAConnectionHeldToOneProfileReadsItsOwnLogs(t *testing.T) {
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
	verbs := Register(srv, cfg, lg)
	s := &service{config: cfg, logs: lg, verbs: verbs}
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
	write := func(path, message string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		line := `{"level":"info","time":"2026-12-20T09:00:00Z","message":"` + message + `"}` + "\n"
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(lg.Folder(), logs.Main), "every profile record")
	write(filepath.Join(lg.Folder(), logs.Crashes), "crash of the whole process")
	write(filepath.Join(lg.FolderOf("helper"), logs.Main), "helper record")
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	helper := cfg.In("helper")

	held := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeProfile}
	check.as(t, dir, srv, hosted.Address(), held, func(ctx context.Context) {
		// This runs on the probe's request goroutine, where a failure is reported and the callback returns, never t.Fatal.
		files, err := s.Files(ctx, &logsv1.FilesRequest{Profile: "helper"})
		if err != nil {
			t.Error(err)
			return
		}
		for _, file := range files.GetFiles() {
			for _, at := range file.GetPaths() {
				if !strings.HasPrefix(at, cfg.ProfileDir("helper")) {
					t.Errorf("Files for a connection held to helper lists %s at %s, outside the profile folder", file.GetName(), at)
				}
			}
		}
		read, err := s.Read(ctx, &logsv1.ReadRequest{Profile: "helper", File: "icebath"})
		if err != nil {
			t.Error(err)
			return
		}
		for _, record := range read.GetRecords() {
			if strings.Contains(record.GetMessage(), "every profile") {
				t.Errorf("Read for a connection held to helper returned the shared record %q", record.GetMessage())
			}
		}
		if _, err := s.Read(ctx, &logsv1.ReadRequest{Profile: "helper", File: "crash"}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Read of the shared crash log for a connection held to helper = %v, want PermissionDenied", err)
		}
		// The refusal comes before the stream is used, so an empty stream stands in for one.
		err = s.Follow(ctx, &logsv1.FollowRequest{Profile: "helper", File: "crash"}, logsv1connect.LogsServiceFollowServerStream{})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Follow of the shared crash log for a connection held to helper = %v, want PermissionDenied", err)
		}
		said, err := verbs.Run(ctx, From{Config: helper, Here: true, Profiled: !Shared(ctx)}, "icebath")
		if err != nil || strings.Contains(said, "every profile") || !strings.Contains(said, "helper record") {
			t.Errorf("/logs from an icebath client held to helper = %q, %v, want the helper record alone", said, err)
		}
	})

	every := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeHost}
	check.as(t, dir, srv, hosted.Address(), every, func(ctx context.Context) {
		read, err := s.Read(ctx, &logsv1.ReadRequest{Profile: "helper", File: "icebath"})
		if err != nil {
			t.Error(err)
			return
		}
		shared := false
		for _, record := range read.GetRecords() {
			shared = shared || strings.Contains(record.GetMessage(), "every profile")
		}
		if !shared {
			t.Errorf("Read for a connection for every profile = %v, want the shared record too", read.GetRecords())
		}
		said, err := verbs.Run(ctx, From{Config: helper, Here: true, Profiled: !Shared(ctx)}, "icebath")
		if err != nil || !strings.Contains(said, "every profile") {
			t.Errorf("/logs from an icebath client for every profile = %q, %v, want the shared record too", said, err)
		}
	})
}
