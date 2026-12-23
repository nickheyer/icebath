package server

import (
	"context"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/server"
	migratev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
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

// sources registers a program read from its files on this computer and one that takes a pasted export, counting how often this
// computer is searched and either is read.
type sources struct {
	found, read, pastedFound, pastedRead atomic.Int32
	text                                 atomic.Value
}

func (c *sources) register(mg *migrate.Migrate, dir string) {
	mg.Register(migrate.Sources{{
		Name:  "other",
		Title: "Other app",
		Find: func(*config.Config) []migrate.Place {
			c.found.Add(1)
			return []migrate.Place{{Path: filepath.Join(dir, ".other"), Label: "home"}}
		},
		Read: func(context.Context, *config.Config, migrate.Place, migrate.Ask) (migrate.Setup, error) {
			c.read.Add(1)
			return migrate.Setup{}, nil
		},
	}, {
		Name:   "pasted",
		Title:  "Pasted app",
		Prompt: "Export everything.",
		Pasted: true,
		Fields: []migrate.Field{{Name: "workspace", Title: "Workspace", Folder: true}},
		Find: func(*config.Config) []migrate.Place {
			c.pastedFound.Add(1)
			return nil
		},
		Read: func(_ context.Context, _ *config.Config, _ migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
			c.pastedRead.Add(1)
			c.text.Store(ask.Text)
			return migrate.Setup{}, nil
		},
	}})
}

// TestImportsNeedAClientOnThisComputer verifies that MigrateService reads another app's files on the computer that runs icebath, and
// imports from them, only for a client on that computer connected for the whole settings folder, that a client elsewhere can list the
// sources and the import record without the folders found on that computer, and that it still imports an export it pastes, which
// reads nothing there.
func TestImportsNeedAClientOnThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	srv := server.New(cfg)
	mg := migrate.New(cfg, nil, nil)
	counts := &sources{}
	counts.register(mg, dir)
	Register(srv, cfg, mg)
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
	s := &service{config: cfg, migrate: mg}

	// A request from a client elsewhere carries no in-process connection and no ticket for the whole settings folder.
	elsewhere := context.Background()
	ask := &migratev1.Ask{Source: "other"}
	if _, err := s.Plan(elsewhere, &migratev1.PlanRequest{Ask: ask}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Plan from elsewhere = %v, want PermissionDenied", err)
	}
	if _, err := s.Clean(elsewhere, &migratev1.CleanRequest{Source: "other", Dry: true}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Clean from elsewhere = %v, want PermissionDenied", err)
	}
	if _, err := s.Imports(elsewhere, &migratev1.ImportsRequest{Look: true}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Imports with look from elsewhere = %v, want PermissionDenied", err)
	}
	if _, err := s.Imports(elsewhere, &migratev1.ImportsRequest{}); err != nil {
		t.Errorf("Imports from elsewhere = %v, want the record listed", err)
	}
	listed, err := s.Sources(elsewhere, &migratev1.SourcesRequest{})
	if err != nil || len(listed.GetSources()) != 2 || len(listed.GetSources()[0].GetPlaces()) != 0 {
		t.Errorf("Sources from elsewhere = %v, %v, want the sources without the folders found on this computer", listed, err)
	}
	// A program that takes no pasted export, a paste with no text, or one naming a folder of this computer reads this computer.
	for _, refused := range []*migratev1.Ask{{Source: "other", Text: "pasted words"}, {Source: "pasted"},
		{Source: "pasted", Text: "pasted words", Values: map[string]string{"workspace": dir}}} {
		if _, err := s.Plan(elsewhere, &migratev1.PlanRequest{Ask: refused}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Plan of %v from elsewhere = %v, want PermissionDenied", refused, err)
		}
	}
	if counts.found.Load() != 0 || counts.read.Load() != 0 || counts.pastedFound.Load() != 0 || counts.pastedRead.Load() != 0 {
		t.Fatalf("a client elsewhere had this computer searched %d+%d times and the apps read %d+%d times", counts.found.Load(),
			counts.pastedFound.Load(), counts.read.Load(), counts.pastedRead.Load())
	}
	// An export the client pastes reads nothing on this computer, so a client elsewhere plans it.
	if _, err := s.Plan(elsewhere, &migratev1.PlanRequest{Ask: &migratev1.Ask{Source: "pasted", Text: "pasted words"}}); err != nil {
		t.Fatalf("Plan of a pasted export from elsewhere = %v, want it planned", err)
	}
	if counts.pastedRead.Load() != 1 || counts.text.Load() != "pasted words" || counts.pastedFound.Load() != 0 {
		t.Fatalf("Plan of a pasted export from elsewhere read %d times (%v) and searched %d times, want the paste read alone",
			counts.pastedRead.Load(), counts.text.Load(), counts.pastedFound.Load())
	}

	// A client on this computer is shown the folders found and plans an import from them.
	local := migratev1connect.NewMigrateServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	listed, err = local.Sources(t.Context(), &migratev1.SourcesRequest{})
	if err != nil || len(listed.GetSources()) != 2 || len(listed.GetSources()[0].GetPlaces()) != 1 {
		t.Fatalf("Sources on this computer = %v, %v, want the folder found", listed, err)
	}
	if _, err := local.Plan(t.Context(), &migratev1.PlanRequest{Ask: ask}); err != nil || counts.read.Load() == 0 {
		t.Fatalf("Plan on this computer = %v, read %d times, want the other app read", err, counts.read.Load())
	}
}

// TestAConnectionHeldToOneProfileImportsIntoItAlone verifies that a connection held to one profile plans a pasted export into that
// profile and is refused one into another profile or a new one, which the server's confinement of the profile field never sees.
func TestAConnectionHeldToOneProfileImportsIntoItAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	check := &probe{}
	srv.Register(check)
	mg := migrate.New(cfg, nil, nil)
	counts := &sources{}
	counts.register(mg, dir)
	Register(srv, cfg, mg)
	s := &service{config: cfg, migrate: mg}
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
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)

	paste := func(into string) *migratev1.PlanRequest {
		return &migratev1.PlanRequest{Profile: "helper", Ask: &migratev1.Ask{Source: "pasted", Text: "pasted words", Into: into}}
	}
	held := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeProfile}
	check.as(t, dir, srv, hosted.Address(), held, func(ctx context.Context) {
		if _, err := s.Plan(ctx, paste("")); err != nil {
			t.Errorf("Plan of a pasted export into its own profile = %v, want it planned", err)
		}
		if _, err := s.Plan(ctx, paste("Helper ")); err != nil {
			t.Errorf("Plan of a pasted export naming its own profile = %v, want it planned", err)
		}
		for _, into := range []string{"default", "made-here"} {
			if _, err := s.Plan(ctx, paste(into)); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("Plan of a pasted export into %s for a connection held to helper = %v, want PermissionDenied", into, err)
			}
		}
	})
	every := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeHost}
	check.as(t, dir, srv, hosted.Address(), every, func(ctx context.Context) {
		if _, err := s.Plan(ctx, paste("default")); err != nil {
			t.Errorf("Plan of a pasted export into default for a connection for every profile = %v, want it planned", err)
		}
	})
}

// TestImportsAndUndoAreGuardedLikeTheSettingsTheyWrite verifies that importing and undoing need the capability writing the same
// settings through ConfigService.Set needs, and that planning, listing and renaming the other app's folder do not.
func TestImportsAndUndoAreGuardedLikeTheSettingsTheyWrite(t *testing.T) {
	want := map[string]string{
		migratev1connect.MigrateServiceApplyProcedure: server.CanLower,
		migratev1connect.MigrateServiceAgainProcedure: server.CanLower,
		migratev1connect.MigrateServiceUndoProcedure:  server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("MigrateService guards no procedure, so a client that could not write a tool server's settings imports one")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
