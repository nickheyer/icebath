package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// inCall runs a slash call inside a Connect handler, so its context is the one a client's request has.
type inCall struct {
	serverv1connect.UnimplementedServerServiceHandler
	run func(ctx context.Context) (string, error)

	mu   sync.Mutex
	said string
	err  error
}

func (p *inCall) Mount(services *connect.Server) {
	serverv1connect.RegisterServerServiceHandler(services, p)
}

func (p *inCall) Ping(ctx context.Context, _ *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	said, err := p.run(ctx)
	p.mu.Lock()
	p.said, p.err = said, err
	p.mu.Unlock()
	return &serverv1.PingResponse{}, nil
}

// TestDumpsOnlyForClientsOnThisComputer verifies that /heapdump and /cpuprofile, which write files about the whole process on the
// computer that runs icebath, run for a client there and are refused, writing nothing, to a client of any kind elsewhere, as
// DiagnosticsService refuses it.
func TestDumpsOnlyForClientsOnThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	di := diagnostics.New(cfg)
	srv := server.New(cfg)
	probe := &inCall{}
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
	folder := filepath.Join(dir, "dumps")
	if err := cfg.Set(diagnosticsconfig.DumpFolder, folder); err != nil {
		t.Fatal(err)
	}
	c := commands{diagnostics: di}
	written := func() int {
		entries, _ := os.ReadDir(folder)
		return len(entries)
	}

	// A request from a client elsewhere carries no in-process connection and no ticket for the whole settings folder.
	elsewhere := context.Background()
	for _, platform := range []string{"tui", "cli", "web", "mobile", "desktop", "telegram"} {
		for _, run := range []struct {
			name string
			call func(ctx context.Context, call *slash.Call) (string, error)
			arg  string
		}{{"heapdump", c.run, ""}, {"heapdump list", c.run, "list"}, {"cpuprofile", c.profile, "1"}} {
			said, err := run.call(elsewhere, &slash.Call{Platform: platform, Argument: run.arg})
			if err == nil || !strings.Contains(err.Error(), "computer that runs icebath") {
				t.Errorf("/%s from %s elsewhere = %q, %v, want it refused", run.name, platform, said, err)
			}
		}
	}
	if n := written(); n != 0 {
		t.Fatalf("refused dumps still wrote %d files", n)
	}

	// The same command from a client on this computer writes the dump.
	probe.run = func(ctx context.Context) (string, error) {
		return c.run(ctx, &slash.Call{Platform: "tui"})
	}
	conn := client.InProcess(srv.Services, client.NewWindow("default"))
	if _, err := serverv1connect.NewServerServiceClient(conn).Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatal(err)
	}
	probe.mu.Lock()
	said, err := probe.said, probe.err
	probe.mu.Unlock()
	if err != nil || !strings.Contains(said, "Memory dump written") || written() == 0 {
		t.Fatalf("/heapdump from a client on this computer = %q, %v, %d files, want the dump written", said, err, written())
	}
}
