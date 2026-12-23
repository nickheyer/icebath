package doctor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// inCall runs a callback inside a Connect handler, so its context is the one a client's request has.
type inCall struct {
	serverv1connect.UnimplementedServerServiceHandler
	mu  sync.Mutex
	run func(ctx context.Context)
}

func (p *inCall) Mount(services *connect.Server) {
	serverv1connect.RegisterServerServiceHandler(services, p)
}

func (p *inCall) Ping(ctx context.Context, _ *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	p.mu.Lock()
	run := p.run
	p.mu.Unlock()
	run(ctx)
	return &serverv1.PingResponse{}, nil
}

// TestAnInterruptedImportIsRepairedOnlyWhereMigrateAgainRuns verifies that /doctor fix re-imports an interrupted import only for the
// callers /migrate again and MigrateService.Again serve, a client on the computer that runs icebath whose sender may lower a protection,
// and that a chat sender, a client elsewhere and a guarded sender have nothing read; and that an interrupted import of a pasted export,
// which nothing can re-read, offers no repair and says to paste the export again.
func TestAnInterruptedImportIsRepairedOnlyWhereMigrateAgainRuns(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	srv := server.New(cfg)
	probe := &inCall{}
	srv.Register(probe)
	mg := migrate.New(cfg, nil, nil)
	folder := filepath.Join(dir, ".other")
	var read atomic.Int32
	mg.Register(migrate.Sources{{Name: "other", Title: "Other app",
		Find: func(*config.Config) []migrate.Place { return []migrate.Place{{Path: folder, Label: "home"}} },
		Read: func(context.Context, *config.Config, migrate.Place, migrate.Ask) (migrate.Setup, error) {
			read.Add(1)
			return migrate.Setup{}, nil
		}}, {Name: "pasted", Title: "Pasted app", Pasted: true, Find: func(*config.Config) []migrate.Place { return nil },
		Read: func(context.Context, *config.Config, migrate.Place, migrate.Ask) (migrate.Setup, error) {
			read.Add(1)
			return migrate.Setup{}, nil
		}}})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Close()
		cfg.Close()
	})
	at := time.Now().UTC()
	record, err := json.Marshal(migrate.Record{Version: 1, Imports: []migrate.Import{
		{ID: "other-1", Source: "other", Title: "Other app", Place: folder, At: at, State: migrate.Running, Things: map[string]migrate.Held{}},
		{ID: "pasted-1", Source: "pasted", Title: "Pasted app", At: at, State: migrate.Running, Things: map[string]migrate.Held{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), profile.ImportRecord), record, 0o600); err != nil {
		t.Fatal(err)
	}
	findings, err := checks{migrate: mg}.unfinished(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]doctor.Finding{}
	for _, finding := range findings {
		found[finding.Key] = finding
	}
	if pasted := found["pasted-1"]; pasted.Repair != nil || !strings.Contains(pasted.Fix, "/migrate paste pasted") {
		t.Errorf("interrupted pasted import offers a repair %t with fix %q, want none and the export pasted again", pasted.Repair != nil,
			pasted.Fix)
	}
	repair := found["other-1"].Repair
	if repair == nil {
		t.Fatalf("interrupted import from a folder offers no repair: %+v", findings)
	}
	if _, err := repair(context.Background()); err == nil || !strings.Contains(err.Error(), "computer that runs icebath") {
		t.Errorf("repair for a client elsewhere = %v, want it refused", err)
	}
	here := func(fn func(ctx context.Context)) {
		t.Helper()
		probe.mu.Lock()
		probe.run = fn
		probe.mu.Unlock()
		conn := client.InProcess(srv.Services, client.NewIdentity("default"))
		if _, err := serverv1connect.NewServerServiceClient(conn).Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	var refusals []error
	here(func(ctx context.Context) {
		if !server.Here(ctx) {
			refusals = append(refusals, nil)
			return
		}
		_, chat := repair(tools.WithAuthor(ctx, tools.Author{ID: "chat-user-1", Name: "Someone"}))
		_, guarded := repair(tools.WithGuard(ctx, "This sender may not lower protections."))
		refusals = append(refusals, chat, guarded)
	})
	if len(refusals) != 2 || refusals[0] == nil || refusals[1] == nil || !strings.Contains(refusals[1].Error(), "may not lower") {
		t.Errorf("repair for a chat sender and a guarded sender on this computer = %v, want both refused", refusals)
	}
	if n := read.Load(); n != 0 {
		t.Fatalf("refused repairs read the other app %d times", n)
	}
	var said string
	var failed error
	here(func(ctx context.Context) { said, failed = repair(ctx) })
	if failed != nil || !strings.HasPrefix(said, "Re-imported") || read.Load() != 1 {
		t.Errorf("repair for a client on this computer = %q, %v, read %d times, want the other app re-read", said, failed, read.Load())
	}
}
