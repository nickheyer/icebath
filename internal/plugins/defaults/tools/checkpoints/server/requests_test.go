package server

import (
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	localconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	localterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/terminal"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	checkpointsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, so every request that runs takes effect again and one answered from its receipt leaves what undo put back. effects counts
// what the requests did, or tells whether the change they make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// TestStoreChangesAnswerARepeatOnce verifies, for pruning, clearing and clearing the legacy archives of the checkpoint store, that a
// request sent again with the same request ID gets the first answer and deletes nothing again, and that another request ID and none
// delete again.
func TestStoreChangesAnswerARepeatOnce(t *testing.T) {
	cfg := newProfile(t)
	ctx := t.Context()
	s := &service{config: cfg}
	root := fsx.Written(t.TempDir())
	// must fails the test when a step that sets up a check was refused.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// projects counts the projects the store keeps checkpoints of.
	projects := func() int { return len(checkpoints.Open(cfg).Status(ctx).Projects) }

	saved(t, cfg, root, "kept")
	// lost checkpoints the folder gone and deletes it, so the store keeps a project whose folder is gone.
	lost := func() {
		t.Helper()
		must(os.RemoveAll(saved(t, cfg, root, "gone")))
	}
	lost()
	listed, err := s.Prune(ctx, &checkpointsv1.PruneRequest{DryRun: true})
	must(err)
	if len(listed.GetMissing()) != 1 {
		t.Fatalf("Prune(dry run) = %v, want the gone folder listed", listed)
	}
	hash := listed.GetMissing()[0].GetHash()
	sentOnce(t, "Prune", func(id string) (*checkpointsv1.PruneResponse, error) {
		return s.Prune(ctx, &checkpointsv1.PruneRequest{Confirmed: []string{hash}, RequestId: id})
	}, func() int { return -projects() }, lost)

	base := checkpoints.Open(cfg).Status(ctx).Base
	legacy := filepath.Join(base, "legacy-a")
	// archived leaves a checkpoint archive of the format before the current one.
	archived := func() {
		t.Helper()
		must(os.MkdirAll(legacy, 0o755))
		must(os.WriteFile(filepath.Join(legacy, "archive.txt"), []byte("old\n"), 0o644))
	}
	archived()
	sentOnce(t, "ClearLegacy", func(id string) (*checkpointsv1.ClearLegacyResponse, error) {
		return s.ClearLegacy(ctx, &checkpointsv1.ClearLegacyRequest{RequestId: id})
	}, func() int {
		if _, err := os.Stat(legacy); os.IsNotExist(err) {
			return 1
		}
		return 0
	}, archived)

	sentOnce(t, "Clear", func(id string) (*checkpointsv1.ClearResponse, error) {
		return s.Clear(ctx, &checkpointsv1.ClearRequest{RequestId: id})
	}, func() int {
		if checkpoints.Open(cfg).Status(ctx).Exists {
			return 0
		}
		return 1
	}, func() { saved(t, cfg, root, "kept") })
}

// TestRestoreAnswersARepeatOnce verifies that a restore sent again with the same request ID gets the first answer and writes nothing
// again, and that another request ID and none restore the files again.
func TestRestoreAnswersARepeatOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	points := hooks.New(cfg)
	stores := sessions.New(cfg, points)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	host := terminal.New(cfg, points)
	localconfig.Register(cfg)
	localterminal.Register(&host.Registry, nil, nil)
	toolsconfig.Register(cfg, nil, nil, nil)
	checkpointsconfig.Register(cfg)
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
		_ = host.Close()
		_ = stores.Close()
		cfg.Close()
	})
	if err := cfg.Set(checkpointsconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	project := filepath.Join(fsx.Written(t.TempDir()), "project")
	notes := filepath.Join(project, "notes.txt")
	// wrote writes text to the project's notes.
	wrote := func(text string) {
		t.Helper()
		if err := os.WriteFile(notes, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	wrote("saved\n")
	hash := checkpoints.Open(cfg).Take(ctx, project, "test")
	if hash == "" {
		t.Fatal("no checkpoint of the project was saved")
	}
	wrote("changed\n")
	store, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Create(ctx, &sessionsv1.Session{Directory: project, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	s := &service{config: cfg, sessions: &stores.Registry, terminal: host}
	sentOnce(t, "Restore", func(id string) (*checkpointsv1.RestoreResponse, error) {
		return s.Restore(ctx, &checkpointsv1.RestoreRequest{SessionId: session.GetId(), Checkpoint: hash, All: true, RequestId: id})
	}, func() int {
		if read, err := os.ReadFile(notes); err == nil && string(read) == "saved\n" {
			return 1
		}
		return 0
	}, func() { wrote("changed\n") })
}
