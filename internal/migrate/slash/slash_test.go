package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	migrateserver "github.com/lotekrelay/icebath/v2/internal/migrate/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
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

// TestReadingAnotherAppNeedsAClientOnThisComputer verifies that /migrate reads another app's files on the computer that runs icebath
// only for a client on that computer connected for the whole settings folder, as the first-run step reads that computer; that one of
// icebath's own clients elsewhere, a phone or a connection held to one profile among them, still imports an export it pastes and shows
// the export prompt, which read nothing there; and that a chat can only list.
func TestReadingAnotherAppNeedsAClientOnThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	srv := server.New(cfg)
	mg := migrate.New(cfg, nil, nil)
	var read, pasted atomic.Int32
	var lastText atomic.Value
	mg.Register(migrate.Sources{{
		Name:  "other",
		Title: "Other app",
		Find: func(*config.Config) []migrate.Place {
			return []migrate.Place{{Path: filepath.Join(dir, ".other"), Label: "home"}}
		},
		Read: func(context.Context, *config.Config, migrate.Place, migrate.Ask) (migrate.Setup, error) {
			read.Add(1)
			return migrate.Setup{}, nil
		},
	}, {
		Name:   "pasted",
		Title:  "Pasted app",
		Prompt: "Export everything.",
		Pasted: true,
		Find:   func(*config.Config) []migrate.Place { return nil },
		Read: func(_ context.Context, _ *config.Config, _ migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
			if ask.Text != "" {
				pasted.Add(1)
				lastText.Store(ask.Text)
			} else {
				read.Add(1)
			}
			return migrate.Setup{}, nil
		},
	}})
	c := commands{verbs: migrateserver.Register(srv, cfg, mg)}
	probe := &inCall{}
	srv.Register(probe)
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

	// A request from a client elsewhere carries no in-process connection and no ticket for the whole settings folder.
	elsewhere := context.Background()
	for _, platform := range []string{"tui", "cli", "web", "mobile", "desktop", "telegram"} {
		for _, line := range []string{"plan other", "run other", "again", "clean other --dry", "paste other some words"} {
			said, err := c.run(elsewhere, &slash.Call{Platform: platform, Config: cfg, Argument: line})
			if err == nil || platform != "telegram" && !strings.Contains(err.Error(), "computer that runs icebath") {
				t.Errorf("/migrate %s from %s elsewhere = %q, %v, want it refused", line, platform, said, err)
			}
		}
		if listed, err := c.run(elsewhere, &slash.Call{Platform: platform, Config: cfg}); err != nil || strings.Contains(listed, ".other") {
			t.Errorf("/migrate from %s elsewhere = %q, %v, want the list without the folder on this computer", platform, listed, err)
		}
	}
	if n := read.Load(); n != 0 {
		t.Fatalf("refused callers still read the other app %d times", n)
	}
	// One of icebath's own clients elsewhere imports what it pastes and is shown the export prompt; a chat is not.
	for _, platform := range []string{"tui", "cli", "web", "mobile", "desktop"} {
		if said, err := c.run(elsewhere, &slash.Call{Platform: platform, Config: cfg, Argument: "paste pasted the export"}); err != nil {
			t.Errorf("/migrate paste from %s elsewhere = %q, %v, want the pasted export planned", platform, said, err)
		}
		if said, err := c.run(elsewhere, &slash.Call{Platform: platform, Config: cfg, Argument: "prompt pasted"}); err != nil ||
			!strings.Contains(said, "Export everything.") {
			t.Errorf("/migrate prompt from %s elsewhere = %q, %v, want the export prompt", platform, said, err)
		}
	}
	for _, line := range []string{"paste pasted the export", "prompt pasted", "undo pasted"} {
		if said, err := c.run(elsewhere, &slash.Call{Platform: "telegram", Config: cfg, Argument: line}); err == nil {
			t.Errorf("/migrate %s from a chat = %q, want it refused", line, said)
		}
	}
	if read.Load() != 0 || pasted.Load() != 5 {
		t.Fatalf("pastes from own clients elsewhere read the other app %d times and the paste %d times, want the paste alone, 5 times",
			read.Load(), pasted.Load())
	}
	// --run where the usage puts it, between the program and the reply, imports the reply without itself.
	said, err := c.run(elsewhere, &slash.Call{Platform: "tui", Config: cfg, Argument: "paste pasted --run the export"})
	if err != nil || !strings.Contains(said, "Nothing to import") || lastText.Load() != "the export" {
		t.Errorf("/migrate paste pasted --run = %q, %v with reply %q, want the reply %q imported", said, err, lastText.Load(), "the export")
	}
	// A sender who may not lower a protection imports nothing, even a paste, and still plans one.
	guarded := tools.WithGuard(elsewhere, "This sender may not lower protections.")
	for _, line := range []string{"paste pasted --run the export", "paste --run pasted the export", "undo pasted"} {
		if said, err := c.run(guarded, &slash.Call{Platform: "tui", Config: cfg, Argument: line}); err == nil ||
			!strings.Contains(err.Error(), "may not lower protections") {
			t.Errorf("/migrate %s from a guarded sender = %q, %v, want it refused with the guard", line, said, err)
		}
	}
	if said, err := c.run(guarded, &slash.Call{Platform: "tui", Config: cfg, Argument: "paste pasted the export"}); err != nil {
		t.Errorf("/migrate paste plan from a guarded sender = %q, %v, want it planned", said, err)
	}

	// The same command from a client on this computer reads the other app.
	probe.run = func(ctx context.Context) (string, error) {
		return c.run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "plan other"})
	}
	conn := client.InProcess(srv.Services, client.NewIdentity("default"))
	if _, err := serverv1connect.NewServerServiceClient(conn).Ping(t.Context(), &serverv1.PingRequest{}); err != nil {
		t.Fatal(err)
	}
	probe.mu.Lock()
	said, err = probe.said, probe.err
	probe.mu.Unlock()
	if err != nil && strings.Contains(err.Error(), "computer that runs icebath") || read.Load() == 0 {
		t.Fatalf("/migrate plan from a client on this computer = %q, %v, read %d times, want the other app read", said, err, read.Load())
	}
}
