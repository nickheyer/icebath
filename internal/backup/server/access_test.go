package server

import (
	"context"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	backupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
)

// profiles is the profile store of the settings folder under test.
type profiles struct{ cfg *config.Config }

func (p profiles) Names() ([]string, error) { return p.cfg.Profiles(), nil }
func (p profiles) Exists(name string) bool  { return p.cfg.Exists(name) }
func (p profiles) Hold(_ []string, _ string, _ bool, work func() error) (int, error) {
	return 0, work()
}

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

// changes calls each BackupService procedure that changes icebath's data or writes an archive to a chosen path, which a connection
// held to one profile is refused before the procedure uses its stream, and returns each one's error by name.
func changes(ctx context.Context, s *service, dir string) map[string]error {
	return map[string]error{
		"Restore":        s.Restore(ctx, &backupv1.RestoreRequest{Path: "1"}, backupv1connect.BackupServiceRestoreServerStream{}),
		"Remove":         func() error { _, err := s.Remove(ctx, &backupv1.RemoveRequest{Path: "1"}); return err }(),
		"Prune":          func() error { _, err := s.Prune(ctx, &backupv1.PruneRequest{Keep: 1}); return err }(),
		"RemoveSnapshot": func() error { _, err := s.RemoveSnapshot(ctx, &backupv1.RemoveSnapshotRequest{Id: "1"}); return err }(),
		"PruneSnapshots": func() error { _, err := s.PruneSnapshots(ctx, &backupv1.PruneSnapshotsRequest{Keep: 1}); return err }(),
		"Check mend":     s.Check(ctx, &backupv1.CheckRequest{Mend: true}, backupv1connect.BackupServiceCheckServerStream{}),
		"Create --to": s.Create(ctx, &backupv1.CreateRequest{Output: filepath.Join(dir, "elsewhere.zip")},
			backupv1connect.BackupServiceCreateServerStream{}),
	}
}

// TestBackupsAreKeptFromAConnectionHeldToOneProfileAndTheirChangesFromAChat verifies that a connection held to one profile can use no
// part of BackupService, whose archives hold every profile, that a client connected for every profile keeps the whole service wherever
// it runs, as an icebath client on another computer does, and that /backup and /snapshot keep restoring, removing,
// pruning, mending and writing an archive to a chosen path from a chat.
func TestBackupsAreKeptFromAConnectionHeldToOneProfileAndTheirChangesFromAChat(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	bk := backup.New(cfg, profiles{cfg: cfg}, nil)
	srv := server.New(cfg)
	check := &probe{}
	srv.Register(check)
	verbs := Register(srv, cfg, bk)
	s := &service{config: cfg, backup: bk}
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

	// A request from a client elsewhere that signed in with the server's password carries no ticket, so nothing holds it to one
	// profile: it manages backups as a client on this computer does. Each call below fails only for want of the archive or snapshot
	// it names.
	elsewhere := context.Background()
	_, removed := s.Remove(elsewhere, &backupv1.RemoveRequest{Path: "1"})
	_, pruned := s.Prune(elsewhere, &backupv1.PruneRequest{Keep: 1})
	_, removedSnapshot := s.RemoveSnapshot(elsewhere, &backupv1.RemoveSnapshotRequest{Id: "1"})
	_, prunedSnapshots := s.PruneSnapshots(elsewhere, &backupv1.PruneSnapshotsRequest{Keep: 1})
	// The archive is looked up before the stream is used, so a restore of one that does not exist answers without a stream.
	restored := s.Restore(elsewhere, &backupv1.RestoreRequest{Path: "1"}, backupv1connect.BackupServiceRestoreServerStream{})
	for name, err := range map[string]error{"Remove": removed, "Prune": pruned, "RemoveSnapshot": removedSnapshot,
		"PruneSnapshots": prunedSnapshots, "Restore": restored} {
		if connect.CodeOf(err) == connect.CodePermissionDenied {
			t.Errorf("%s from a client elsewhere connected for every profile = %v, want it allowed", name, err)
		}
	}
	if _, err := s.Archives(elsewhere, &backupv1.ArchivesRequest{}); err != nil {
		t.Errorf("Archives from elsewhere = %v, want the archives listed", err)
	}
	if _, err := s.Snapshots(elsewhere, &backupv1.SnapshotsRequest{}); err != nil {
		t.Errorf("Snapshots from elsewhere = %v, want the snapshots listed", err)
	}

	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	held := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeProfile}
	check.as(t, dir, srv, hosted.Address(), held, func(ctx context.Context) {
		refused := changes(ctx, s, dir)
		_, refused["Archives"] = s.Archives(ctx, &backupv1.ArchivesRequest{})
		_, refused["Snapshots"] = s.Snapshots(ctx, &backupv1.SnapshotsRequest{})
		_, refused["Snapshot"] = s.Snapshot(ctx, &backupv1.SnapshotRequest{})
		_, refused["Contents"] = s.Contents(ctx, &backupv1.ContentsRequest{Profiles: []string{"default"}})
		refused["Create"] = s.Create(ctx, &backupv1.CreateRequest{Profiles: []string{"default"}}, backupv1connect.BackupServiceCreateServerStream{})
		refused["Verify"] = s.Verify(ctx, &backupv1.VerifyRequest{Path: "1"}, backupv1connect.BackupServiceVerifyServerStream{})
		refused["Check"] = s.Check(ctx, &backupv1.CheckRequest{}, backupv1connect.BackupServiceCheckServerStream{})
		refused["Download"] = s.Download(ctx, &backupv1.DownloadRequest{Path: "1"}, backupv1connect.BackupServiceDownloadServerStream{})
		_, refused["Upload"] = s.Upload(ctx, backupv1connect.BackupServiceUploadServerStream{})
		_, refused["UploadPart"] = s.UploadPart(ctx, &backupv1.UploadPartRequest{})
		for name, err := range refused {
			if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "held to one profile") {
				t.Errorf("%s for a connection held to helper = %v, want it refused as held to one profile", name, err)
			}
		}
		_, scoped := server.Scoped(ctx)
		for _, line := range []string{"list", "create --profile default", "contents --profile default"} {
			if said, err := verbs.Run(ctx, From{Here: false, Scoped: scoped}, Command, line); err == nil {
				t.Errorf("/backup %s for a connection held to helper = %q, want it refused", line, said)
			}
		}
	})
	every := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeHost}
	check.as(t, dir, srv, hosted.Address(), every, func(ctx context.Context) {
		if _, err := s.Archives(ctx, &backupv1.ArchivesRequest{}); err != nil {
			t.Errorf("Archives for a connection for every profile = %v, want the archives listed", err)
		}
	})

	// /backup and /snapshot keep what changes icebath's data, and writing an archive to a chosen path, from a chat, and a restore away
	// from a guarded sender.
	for _, line := range []string{"restore 1", "remove 1", "prune 1", "mend", "create --to " + filepath.Join(dir, "chat.zip")} {
		if said, err := verbs.Run(elsewhere, From{}, Command, line); err == nil {
			t.Errorf("/backup %s from a chat = %q, want it refused", line, said)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "chat.zip")); !os.IsNotExist(err) {
		t.Errorf("a refused /backup create --to still wrote the archive: %v", err)
	}
	guarded := tools.WithGuard(elsewhere, "This sender may not lower protections.")
	for _, command := range []string{Command, SnapshotCommand} {
		said, err := verbs.Run(guarded, From{Here: true}, command, "restore 1")
		if err == nil || !strings.Contains(err.Error(), "may not lower protections") {
			t.Errorf("/%s restore from a guarded sender = %q, %v, want it refused with the guard", command, said, err)
		}
	}
}

// TestRestoringIsGuardedLikeTheSettingsItWrites verifies that a restore needs the capability writing the same settings through
// ConfigService.Set needs, that moving an archive between the server and a client (which hands out every profile's keys, or starts a
// restore of a client's archive) needs it too, and that nothing else of BackupService does.
func TestRestoringIsGuardedLikeTheSettingsItWrites(t *testing.T) {
	want := map[string]string{
		backupv1connect.BackupServiceRestoreProcedure:    server.CanLower,
		backupv1connect.BackupServiceDownloadProcedure:   server.CanLower,
		backupv1connect.BackupServiceUploadProcedure:     server.CanLower,
		backupv1connect.BackupServiceUploadPartProcedure: server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("BackupService guards no procedure, so a client that could not write a setting restores an archive holding it")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
