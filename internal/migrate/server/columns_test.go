package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	migratev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// headed sets the ticket, profile and window headers on every request it sends.
type headed struct {
	next    http.RoundTripper
	headers map[string]string
}

func (h headed) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	for name, value := range h.headers {
		request.Header.Set(name, value)
	}
	return h.next.RoundTrip(request)
}

// ticketed returns a connection to the served address authenticated by a ticket ask mints, sent from window. A ticket authenticates
// the one connection it is spent on, so each call gets a fresh one.
func ticketed(t *testing.T, dir string, srv *server.Server, address string, ask server.TicketAsk, window string) *connect.Client {
	t.Helper()
	ask.Instance = srv.Instance()
	var issued server.TicketAnswer
	if err := server.Query(t.Context(), dir, server.VerbTicket, ask, &issued); err != nil {
		t.Fatalf("mint ticket (%+v): %v", ask, err)
	}
	transport := &http.Transport{DisableKeepAlives: true}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: headed{next: transport, headers: map[string]string{server.TicketHeader: issued.Ticket,
		server.ProfileHeader: ask.Profile, server.WindowHeader: window}}}
	return connect.NewClient(connecthttp.NewTransport(client, "http://"+address))
}

// declarer answers ServerService.Ping by declaring the calling window one that answers server requests, as an icebath window declares
// itself, so a ticket's request from that window, while it attends, is proven and a CanLower guard lets it through.
type declarer struct {
	serverv1connect.UnimplementedServerServiceHandler
	srv *server.Server
}

func (d *declarer) Mount(services *connect.Server) {
	serverv1connect.RegisterServerServiceHandler(services, d)
}

func (d *declarer) Ping(ctx context.Context, _ *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	answers := true
	if _, err := d.srv.Declare(ctx, server.Declaration{ServerRequests: &answers}); err != nil {
		return nil, err
	}
	return &serverv1.PingResponse{}, nil
}

// hosted sets up a served profile helper whose import record holds an import from the other app's folder and one of a pasted export,
// and a profile default whose record holds a pasted import of its own, with the counting sources registered, and returns what a test
// needs to call MigrateService as a ticketed connection.
func hosted(t *testing.T) (dir string, srv *server.Server, address string, check *probe, s *service, counts *sources, folder string) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv = server.New(cfg)
	check = &probe{}
	srv.Register(check)
	srv.Register(&declarer{srv: srv})
	mg := migrate.New(cfg, nil, nil)
	counts = &sources{}
	counts.register(mg, dir)
	Register(srv, cfg, mg)
	s = &service{config: cfg, migrate: mg}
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
	folder = filepath.Join(dir, ".other")
	at := time.Now().UTC()
	record, err := json.Marshal(migrate.Record{Version: 1, Imports: []migrate.Import{
		{ID: "other-1", Source: "other", Title: "Other app", Place: folder, At: at, State: migrate.Done, Things: map[string]migrate.Held{}},
		{ID: "pasted-1", Source: "pasted", Title: "Pasted app", At: at, State: migrate.Done, Things: map[string]migrate.Held{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("helper"), profile.ImportRecord), record, 0o600); err != nil {
		t.Fatal(err)
	}
	record, err = json.Marshal(migrate.Record{Version: 1, Imports: []migrate.Import{
		{ID: "default-1", Source: "pasted", Title: "Pasted app", At: at, State: migrate.Done, Things: map[string]migrate.Held{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), profile.ImportRecord), record, 0o600); err != nil {
		t.Fatal(err)
	}
	served, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(served.Close)
	return dir, srv, served.Address(), check, s, counts, folder
}

// TestAConnectionHeldToOneProfileLooksAtAndUndoesItsImportsAndReadsNoFolder verifies, for a connection held to one profile, every
// operation of the migrate rule: it is shown the places of the profile's import record without this computer being searched for
// setups; it is refused planning from the other app's folder, re-importing from it and renaming it; it has the profile's imports
// compared with the other app's files, as /migrate lists the same counts in a chat; and it undoes an import.
func TestAConnectionHeldToOneProfileLooksAtAndUndoesItsImportsAndReadsNoFolder(t *testing.T) {
	dir, srv, address, check, s, counts, folder := hosted(t)
	held := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeProfile}
	// The callback runs on the server's handler goroutine, so it reports with Errorf and returns instead of stopping the test there.
	check.as(t, dir, srv, address, held, func(ctx context.Context) {
		if _, scoped := server.Scoped(ctx); server.Here(ctx) || !scoped {
			t.Errorf("a ticket held to helper is Here %t, Scoped %t, want a connection elsewhere held to one profile", server.Here(ctx), scoped)
			return
		}
		listed, err := s.Sources(ctx, &migratev1.SourcesRequest{Profile: "helper"})
		if err != nil {
			t.Errorf("Sources = %v", err)
			return
		}
		places := map[string][]*migratev1.Place{}
		for _, source := range listed.GetSources() {
			places[source.GetName()] = source.GetPlaces()
		}
		if got := places["other"]; len(got) != 1 || got[0].GetPath() != folder || got[0].GetLast().GetId() != "other-1" {
			t.Errorf("Sources lists %v for the other app, want the recorded place with its import", got)
		}
		if got := places["pasted"]; len(got) != 1 || got[0].GetPath() != "" || got[0].GetLast().GetId() != "pasted-1" {
			t.Errorf("Sources lists %v for the pasted app, want the pasted import's place", got)
		}
		if _, err := s.Plan(ctx, &migratev1.PlanRequest{Profile: "helper", Ask: &migratev1.Ask{Source: "other"}}); connect.CodeOf(err) !=
			connect.CodePermissionDenied {
			t.Errorf("Plan from the other app's folder = %v, want PermissionDenied", err)
		}
		// The stream is never written: Apply is refused before it plans.
		for _, ask := range []*migratev1.Ask{{Source: "other"}, {Source: "pasted", Text: "pasted words", Into: "default"}} {
			if err := s.Apply(ctx, &migratev1.ApplyRequest{Profile: "helper", Ask: ask}, migratev1connect.MigrateServiceApplyServerStream{}); connect.CodeOf(err) !=
				connect.CodePermissionDenied {
				t.Errorf("Apply of %v = %v, want PermissionDenied", ask, err)
			}
		}
		if err := s.Again(ctx, &migratev1.AgainRequest{Profile: "helper", Source: "other", Place: folder},
			migratev1connect.MigrateServiceAgainServerStream{}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Again from the other app's folder = %v, want PermissionDenied", err)
		}
		if _, err := s.Clean(ctx, &migratev1.CleanRequest{Profile: "helper", Source: "other", Place: folder, Dry: true}); connect.CodeOf(err) !=
			connect.CodePermissionDenied {
			t.Errorf("Clean of the other app's folder = %v, want PermissionDenied", err)
		}
		// Without look, the record alone is listed and nothing is read.
		plain, err := s.Imports(ctx, &migratev1.ImportsRequest{Profile: "helper"})
		if err != nil || len(plain.GetImports()) != 2 {
			t.Errorf("Imports = %v, %v, want the profile's two imports listed", plain.GetImports(), err)
		}
		if n := counts.found.Load() + counts.read.Load() + counts.pastedFound.Load() + counts.pastedRead.Load(); n != 0 {
			t.Errorf("a connection held to one profile had this computer searched or the apps read %d times", n)
			return
		}
		if _, err := s.Imports(ctx, &migratev1.ImportsRequest{Profile: "helper", Look: true}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Imports with look from a profile-scoped connection = %v, want PermissionDenied", err)
		}
		if n := counts.found.Load() + counts.read.Load() + counts.pastedFound.Load() + counts.pastedRead.Load(); n != 0 {
			t.Errorf("Imports with look from a profile-scoped connection read the computer %d times", n)
		}
		// The stream is never written: Undo of an import that is not there fails before it reports.
		if err := s.Undo(ctx, &migratev1.UndoRequest{Profile: "helper", Id: "missing"}, migratev1connect.MigrateServiceUndoServerStream{}); connect.CodeOf(err) !=
			connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "not found") {
			t.Errorf("Undo of an import not in the record = %v, want it looked up and not found", err)
		}
	})
}

// TestAConnectionHeldToOneProfileReachesNoOtherProfileThroughTheServer verifies, through the server's own handler stack (the Connect
// handler behind the interceptors that redeem a ticket, guard a procedure and confine the profile field), that a connection held to one
// profile lists the sources and the import record of its own profile and undoes an import there, the profile field filled in when the
// request leaves it empty, and is refused all three for another profile, whose import stays as it was; and that it plans an import into
// its own profile and is refused one into another.
func TestAConnectionHeldToOneProfileReachesNoOtherProfileThroughTheServer(t *testing.T) {
	dir, srv, address, _, s, _, folder := hosted(t)
	// The window attends and answers server requests, as an icebath window does, so Undo's CanLower guard lets the ticket through to the
	// profile check, whatever the terminal the test runs in.
	const window = "c0ffee0123456789"
	t.Cleanup(srv.Windows.Attend(window, false))
	held := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeProfile}
	calls := func() migratev1connect.MigrateServiceClient {
		return migratev1connect.NewMigrateServiceClient(ticketed(t, dir, srv, address, held, window))
	}
	if _, err := serverv1connect.NewServerServiceClient(ticketed(t, dir, srv, address, held, window)).Ping(t.Context(),
		&serverv1.PingRequest{}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	undo := func(request *migratev1.UndoRequest) error {
		stream, err := calls().Undo(ctx, request)
		if err != nil {
			return err
		}
		defer stream.Close()
		for {
			if _, err := stream.Receive(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		}
	}
	state := func(profile, id string) string {
		record, err := migrate.Read(s.config.In(profile))
		if err != nil {
			t.Fatal(err)
		}
		imp, _ := record.Import(id)
		return imp.State
	}
	elsewhere := func(what string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "not default") {
			t.Errorf("%s for profile default = %v, want PermissionDenied naming default", what, err)
		}
	}

	_, err := calls().Sources(ctx, &migratev1.SourcesRequest{Profile: "default"})
	elsewhere("Sources", err)
	_, err = calls().Imports(ctx, &migratev1.ImportsRequest{Profile: "default"})
	elsewhere("Imports", err)
	_, err = calls().Imports(ctx, &migratev1.ImportsRequest{Profile: "default", Look: true})
	elsewhere("Imports with look", err)
	elsewhere("Undo", undo(&migratev1.UndoRequest{Profile: "default", Source: "pasted"}))
	if got := state("default", "default-1"); got != migrate.Done {
		t.Errorf("the default profile's import after a refused Undo is %q, want %q", got, migrate.Done)
	}
	if _, err := calls().Plan(ctx, &migratev1.PlanRequest{Profile: "helper", Ask: &migratev1.Ask{Source: "pasted", Text: "pasted words",
		Into: "default"}}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Plan into default = %v, want PermissionDenied", err)
	}

	for _, name := range []string{"helper", ""} {
		listed, err := calls().Sources(ctx, &migratev1.SourcesRequest{Profile: name})
		if err != nil {
			t.Fatalf("Sources for profile %q = %v, want its sources", name, err)
		}
		var places []*migratev1.Place
		for _, source := range listed.GetSources() {
			if source.GetName() == "other" {
				places = source.GetPlaces()
			}
		}
		if len(places) != 1 || places[0].GetPath() != folder {
			t.Errorf("Sources for profile %q lists %v for the other app, want helper's recorded place", name, places)
		}
	}
	imports, err := calls().Imports(ctx, &migratev1.ImportsRequest{Profile: "helper"})
	if err != nil || len(imports.GetImports()) != 2 {
		t.Errorf("Imports for helper = %v, %v, want its two imports", imports, err)
	}
	if _, err := calls().Plan(ctx, &migratev1.PlanRequest{Profile: "helper", Ask: &migratev1.Ask{Source: "pasted", Text: "pasted words",
		Into: "helper"}}); err != nil {
		t.Errorf("Plan into helper = %v, want it planned", err)
	}
	if err := undo(&migratev1.UndoRequest{Profile: "helper", Source: "pasted"}); err != nil || state("helper", "pasted-1") != migrate.Undone {
		t.Errorf("Undo in helper = %v, pasted-1 is %q, want it undone", err, state("helper", "pasted-1"))
	}
}

// TestAgainOfAPastedImportFailsItsPrecondition verifies that MigrateService.Again of an import of a pasted export, asked by a client on
// the computer that runs icebath, fails with FailedPrecondition before anything is searched or read, where it would otherwise import
// whatever a search for the program's files found as if it were the export.
func TestAgainOfAPastedImportFailsItsPrecondition(t *testing.T) {
	dir, srv, address, check, s, counts, _ := hosted(t)
	every := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeHost}
	check.as(t, dir, srv, address, every, func(ctx context.Context) {
		if !server.Here(ctx) {
			t.Error("a local ticket for every profile is not Here")
			return
		}
		// The stream is never written: Again fails before it reports.
		if err := s.Again(ctx, &migratev1.AgainRequest{Profile: "helper", Source: "pasted"}, migratev1connect.MigrateServiceAgainServerStream{}); connect.CodeOf(err) !=
			connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "pasted text") {
			t.Errorf("Again of a pasted import = %v, want FailedPrecondition saying it came from pasted text", err)
		}
	})
	if counts.pastedFound.Load()+counts.pastedRead.Load() != 0 {
		t.Errorf("Again of a pasted import searched %d times and read %d times, want neither", counts.pastedFound.Load(),
			counts.pastedRead.Load())
	}
}

// TestAnAgentProcessIsRefusedEveryMigrateCall verifies that MigrateService declares no procedure an agent process may call, so the
// server refuses such a process every one of them, listing sources and the import record included.
func TestAnAgentProcessIsRefusedEveryMigrateCall(t *testing.T) {
	if readable, ok := any(&service{}).(server.Readable); ok {
		t.Fatalf("MigrateService lets an agent process call %v", readable.Reads())
	}
}

// TestUndoWithoutAPlaceUndoesTheLatestImport verifies that /migrate undo <program> without --place undoes that program's latest import
// that is not undone, from whatever place it came, a folder of the other app or a pasted export, as the help, the import report and the
// security check's advice promise, and then the one before it, until none is left; that --place undoes the latest from that place;
// and that the program is named in any letter case.
func TestUndoWithoutAPlaceUndoesTheLatestImport(t *testing.T) {
	cfg, mg, _ := recorded(t)
	at := time.Now().UTC()
	record, err := migrate.Read(cfg)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := record.Import("other-1")
	second := filepath.Join(filepath.Dir(first.Place), "second")
	record.Imports = append(record.Imports, migrate.Import{ID: "other-3", Source: "other", Title: "Other app", Place: second,
		At: at.Add(3 * time.Minute), State: migrate.Done, Things: map[string]migrate.Held{}},
		migrate.Import{ID: "other-4", Source: "other", Title: "Other app", Place: first.Place, At: at.Add(4 * time.Minute),
			State: migrate.Done, Things: map[string]migrate.Held{}})
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), profile.ImportRecord), data, 0o600); err != nil {
		t.Fatal(err)
	}
	v := &Verbs{migrate: mg}
	state := func(id string) string {
		record, err := migrate.Read(cfg)
		if err != nil {
			t.Fatal(err)
		}
		imp, _ := record.Import(id)
		return imp.State
	}
	// --place undoes the latest import from that place, though a later one came from another place.
	said, err := v.Run(context.Background(), cfg, From{Own: true}, "undo other --place "+second)
	if err != nil || state("other-3") != migrate.Undone || state("other-4") != migrate.Done || state("other-1") != migrate.Done {
		t.Fatalf("/migrate undo other --place %s = %q, %v, other-3 is %q, other-4 %q and other-1 %q, want other-3 alone undone", second,
			said, err, state("other-3"), state("other-4"), state("other-1"))
	}
	// Without it, the latest import that stands, not an earlier one.
	said, err = v.Run(context.Background(), cfg, From{Own: true}, "undo other")
	if err != nil || !strings.HasPrefix(said, "Undid other import") || state("other-4") != migrate.Undone ||
		state("other-1") != migrate.Done {
		t.Fatalf("/migrate undo other = %q, %v, other-4 is %q and other-1 %q, want other-4 alone undone", said, err, state("other-4"),
			state("other-1"))
	}
	// Then the latest that still stands, the ones after it being undone.
	said, err = v.Run(context.Background(), cfg, From{Own: true}, "undo other")
	if err != nil || state("other-1") != migrate.Undone {
		t.Fatalf("/migrate undo other once its later imports are undone = %q, %v, other-1 is %q, want it undone", said, err,
			state("other-1"))
	}
	if said, err := v.Run(context.Background(), cfg, From{Own: true}, "undo other"); err == nil {
		t.Errorf("/migrate undo other with every import undone = %q, want it refused", said)
	}
	if state("pasted-1") != migrate.Done {
		t.Errorf("undoing the other app undid the pasted import")
	}
	// The program is named in any letter case, as plan and clean take it.
	if said, err := v.Run(context.Background(), cfg, From{Own: true}, "undo Pasted"); err != nil || state("pasted-1") != migrate.Undone {
		t.Errorf("/migrate undo Pasted = %q, %v, want the pasted import undone", said, err)
	}
}
