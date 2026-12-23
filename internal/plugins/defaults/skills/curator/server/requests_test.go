package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	curatorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	curatorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/curator/v1/curatorv1connect"
)

// curated builds the curator service over a fresh default profile with skill change history on, up to ten snapshots kept, no snapshot
// before a run and no merge pass, and returns it with the profile's settings and skills.
func curated(t *testing.T) (*service, *config.Config, *skills.Scope) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	curatorconfig.Register(cfg)
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for key, val := range map[string]any{curatorconfig.BackupEnabled: false, curatorconfig.BackupKeep: 10, curatorconfig.Consolidate: false,
		skillsconfig.Ledger: true} {
		if err := cfg.Set(key, val); err != nil {
			t.Fatal(err)
		}
	}
	stores := &sessions.Registry{}
	host := runner.New(cfg, nil, stores, nil)
	skillset := &skills.Registry{}
	cur := Register(&server.Registry{}, cfg, skillset, &host.Registry, stores, nil, nil)
	t.Cleanup(func() {
		_ = host.Close()
		cfg.Close()
	})
	return &service{config: cfg, curator: cur}, cfg, skillset.Scope(cfg, "")
}

// writeSkill writes the folder of a skill named name, with its SKILL.md, under root.
func writeSkill(t *testing.T, root, name string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: " + name + "\ndescription: Keeps test notes.\n---\nBody.\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunWithARequestIDFollowsTheFirstRun verifies that a Run stream sent again with the same request ID follows the run the first one
// started to its end, without starting another, and that another request ID or none starts a new run.
func TestRunWithARequestIDFollowsTheFirstRun(t *testing.T) {
	srv, cfg, _ := curated(t)
	services := connect.NewServer()
	curatorv1connect.RegisterCuratorServiceHandler(services, srv)
	client := curatorv1connect.NewCuratorServiceClient(connect.NewClient(connectinprocess.New(services)))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ran := func(id string) *curatorv1.Run {
		t.Helper()
		stream, err := client.Run(ctx, &curatorv1.RunRequest{RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		for {
			event, err := stream.Receive()
			if err != nil {
				t.Fatalf("the run stream with request ID %q ended before the run did: %v", id, err)
			}
			if done := event.GetDone(); done != nil {
				return done
			}
		}
	}
	counted := func() int {
		_, _, _, runs, _ := srv.curator.State(cfg)
		return runs
	}
	first := ran("run-a")
	if again := ran("run-a"); again.GetId() != first.GetId() || counted() != 1 {
		t.Fatalf("Run sent again with its request ID ended with run %s after %d runs, want run %s after one", again.GetId(), counted(),
			first.GetId())
	}
	if other := ran("run-b"); other.GetId() == first.GetId() || counted() != 2 {
		t.Errorf("Run with another request ID ended with run %s after %d runs, want a second run", other.GetId(), counted())
	}
	if bare := ran(""); bare.GetId() == first.GetId() || counted() != 3 {
		t.Errorf("Run with no request ID ended with run %s after %d runs, want a third run", bare.GetId(), counted())
	}
}

// TestStopWithARequestIDStopsOnce verifies that Stop sent again with the same request ID answers as the first one did without asking the
// run to stop again, after the run ended, and that another request ID or none stops again and is refused because nothing runs.
func TestStopWithARequestIDStopsOnce(t *testing.T) {
	srv, cfg, _ := curated(t)
	stops := 0
	srv.curator.mu.Lock()
	srv.curator.going[cfg.Profile()] = &going{stop: func(error) { stops++ }, done: make(chan struct{})}
	srv.curator.mu.Unlock()
	stop := func(id string) (*curatorv1.ChangeResponse, error) {
		return srv.Stop(t.Context(), &curatorv1.StopRequest{RequestId: id})
	}
	first, err := stop("stop-a")
	if err != nil || stops != 1 {
		t.Fatalf("stopping the run = %v, %v after %d stops, want it asked to stop once", first, err, stops)
	}
	// The run ends, so stopping it again finds nothing running.
	srv.curator.mu.Lock()
	delete(srv.curator.going, cfg.Profile())
	srv.curator.mu.Unlock()
	if again, err := stop("stop-a"); err != nil || !proto.Equal(again, first) || stops != 1 {
		t.Errorf("Stop sent again with its request ID = %v, %v after %d stops, want the first answer %v", again, err, stops, first)
	}
	for _, id := range []string{"stop-b", ""} {
		if _, err := stop(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Stop with request ID %q = %v, want it done again and refused with FailedPrecondition", id, err)
		}
	}
}

// TestSkillActionsWithARequestIDActOnce verifies that Archive, Restore and Adopt sent again with the same request ID answer as the first
// one did without acting again, where Archive and Restore done again would be refused because the skill moved, and that another request
// ID or none acts again and is refused.
func TestSkillActionsWithARequestIDActOnce(t *testing.T) {
	srv, _, scope := curated(t)
	writeSkill(t, scope.Dir(), "notes")
	if err := scope.Created(skills.As(t.Context(), skills.ActorUser), "notes", true); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what string
		act  func(id string) (*curatorv1.ChangeResponse, error)
	}{
		{"archive", func(id string) (*curatorv1.ChangeResponse, error) {
			return srv.Archive(t.Context(), &curatorv1.SkillRequest{Name: "notes", RequestId: id})
		}},
		{"restore", func(id string) (*curatorv1.ChangeResponse, error) {
			return srv.Restore(t.Context(), &curatorv1.SkillRequest{Name: "notes", RequestId: id})
		}},
	} {
		first, err := c.act(c.what + "-a")
		if err != nil {
			t.Fatalf("the %s of notes = %v", c.what, err)
		}
		if again, err := c.act(c.what + "-a"); err != nil || !proto.Equal(again, first) {
			t.Errorf("the %s sent again with its request ID = %v, %v, want the first answer %v", c.what, again, err, first)
		}
		for _, id := range []string{c.what + "-b", ""} {
			if _, err := c.act(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("the %s with request ID %q = %v, want it done again and refused with FailedPrecondition", c.what, id, err)
			}
		}
	}
	adopt := func(id string) (*curatorv1.ChangeResponse, error) {
		return srv.Adopt(t.Context(), &curatorv1.SkillRequest{Name: "notes", RequestId: id})
	}
	first, err := adopt("adopt-a")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := adopt("adopt-a"); err != nil || !proto.Equal(again, first) {
		t.Errorf("Adopt sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
}

// TestUndoWithARequestIDUndoesOnce verifies that Undo sent again with the same request ID answers as the first one did, where undoing
// again would be refused because the run is undone, and that another request ID or none undoes again and is refused.
func TestUndoWithARequestIDUndoesOnce(t *testing.T) {
	srv, cfg, _ := curated(t)
	now := time.Now().UTC()
	if err := srv.curator.change(cfg, func(st *state) {
		st.History = append(st.History, Run{ID: "run001", Started: now.Add(-time.Minute), Ended: now})
	}); err != nil {
		t.Fatal(err)
	}
	undo := func(id string) (*curatorv1.ChangeResponse, error) {
		return srv.Undo(t.Context(), &curatorv1.UndoRequest{Id: "run001", RequestId: id})
	}
	first, err := undo("undo-a")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := undo("undo-a"); err != nil || !proto.Equal(again, first) {
		t.Errorf("Undo sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"undo-b", ""} {
		if _, err := undo(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Undo with request ID %q = %v, want it done again and refused with FailedPrecondition", id, err)
		}
	}
}

// TestPruneAndPurgeWithARequestIDActOnce verifies that Prune and Purge sent again with the same request ID answer the skills the first one
// archived or deleted, and that another request ID or none acts again and finds nothing left.
func TestPruneAndPurgeWithARequestIDActOnce(t *testing.T) {
	srv, _, scope := curated(t)
	old := time.Now().Add(-72 * time.Hour)
	records := map[string]map[string]any{}
	for _, name := range []string{"idle-one", "idle-two"} {
		writeSkill(t, scope.Dir(), name)
		records[name] = map[string]any{"created_by": skills.ByAgent, "created_at": old.UTC().Format(time.RFC3339Nano),
			"first_seen_at": old.UTC().Format(time.RFC3339Nano), "state": skills.StateActive}
	}
	usage, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope.Dir(), ".usage.json"), usage, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what string
		act  func(id string) (*curatorv1.PruneResponse, error)
	}{
		{"prune", func(id string) (*curatorv1.PruneResponse, error) {
			return srv.Prune(t.Context(), &curatorv1.PruneRequest{Days: 1, RequestId: id})
		}},
		{"purge", func(id string) (*curatorv1.PruneResponse, error) {
			// The skills the prune archived are made old enough to delete from the archive.
			for _, name := range []string{"idle-one", "idle-two"} {
				if err := os.Chtimes(filepath.Join(scope.ArchiveDir(), name), old, old); err != nil && !os.IsNotExist(err) {
					return nil, err
				}
			}
			return srv.Purge(t.Context(), &curatorv1.PruneRequest{Days: 1, RequestId: id})
		}},
	} {
		first, err := c.act(c.what + "-a")
		if err != nil || len(first.GetNames()) != 2 {
			t.Fatalf("the %s = %v, %v, want both idle skills", c.what, first, err)
		}
		if again, err := c.act(c.what + "-a"); err != nil || !proto.Equal(again, first) {
			t.Errorf("the %s sent again with its request ID = %v, %v, want the first answer %v", c.what, again, err, first)
		}
		for _, id := range []string{c.what + "-b", ""} {
			if done, err := c.act(id); err != nil || len(done.GetNames()) != 0 {
				t.Errorf("the %s with request ID %q = %v, %v, want it done again with nothing left", c.what, id, done, err)
			}
		}
	}
}

// TestRevertWithARequestIDRevertsOnce verifies that Revert sent again with the same request ID answers as the first one did without
// recording another change, and that another request ID or none reverts again, recording it or being refused.
func TestRevertWithARequestIDRevertsOnce(t *testing.T) {
	srv, _, scope := curated(t)
	writeSkill(t, scope.ArchiveDir(), "old-notes")
	if err := scope.Purge(skills.As(t.Context(), skills.ActorUser), "old-notes"); err != nil {
		t.Fatal(err)
	}
	entries := func() []skills.LogEntry {
		t.Helper()
		listed, err := scope.Entries("", -1)
		if err != nil {
			t.Fatal(err)
		}
		return listed
	}
	purged := ""
	for _, entry := range entries() {
		if entry.Action == "purge" {
			purged = entry.ID
		}
	}
	if purged == "" {
		t.Fatalf("the change history %v holds no purge to revert", entries())
	}
	revert := func(id string) (*curatorv1.ChangeResponse, error) {
		return srv.Revert(t.Context(), &curatorv1.RevertRequest{Id: purged, RequestId: id})
	}
	first, err := revert("revert-a")
	if err != nil {
		t.Fatal(err)
	}
	recorded := len(entries())
	if again, err := revert("revert-a"); err != nil || !proto.Equal(again, first) || len(entries()) != recorded {
		t.Errorf("Revert sent again with its request ID = %v, %v with %d changes recorded, want the first answer %v with %d", again, err,
			len(entries()), first, recorded)
	}
	for _, id := range []string{"revert-b", ""} {
		before := len(entries())
		if _, err := revert(id); err == nil && len(entries()) == before {
			t.Errorf("Revert with request ID %q recorded nothing and was not refused, want it done again", id)
		}
	}
}

// TestSnapshotsWithARequestIDAreTakenOnce verifies that TakeSnapshot and RestoreSnapshot sent again with the same request ID answer as the
// first one did without taking another snapshot, the one a restore takes first included, and that another request ID or none takes one
// again.
func TestSnapshotsWithARequestIDAreTakenOnce(t *testing.T) {
	srv, _, scope := curated(t)
	writeSkill(t, scope.Dir(), "notes")
	listed := func() int {
		t.Helper()
		snaps, err := scope.Snapshots().List()
		if err != nil {
			t.Fatal(err)
		}
		return len(snaps)
	}
	take := func(id string) (*curatorv1.ChangeResponse, error) {
		return srv.TakeSnapshot(t.Context(), &curatorv1.TakeSnapshotRequest{RequestId: id})
	}
	first, err := take("take-a")
	if err != nil || listed() != 1 {
		t.Fatalf("taking a snapshot = %v, %v with %d snapshots, want one", first, err, listed())
	}
	if again, err := take("take-a"); err != nil || !proto.Equal(again, first) || listed() != 1 {
		t.Errorf("TakeSnapshot sent again with its request ID = %v, %v with %d snapshots, want the first answer %v with one", again, err,
			listed(), first)
	}
	for want, id := range []string{"take-b", ""} {
		if _, err := take(id); err != nil || listed() != want+2 {
			t.Errorf("TakeSnapshot with request ID %q = %v with %d snapshots, want %d", id, err, listed(), want+2)
		}
	}
	snaps, err := scope.Snapshots().List()
	if err != nil || len(snaps) == 0 {
		t.Fatalf("snapshots = %v, %v, want the ones taken", snaps, err)
	}
	restore := func(id string) (*curatorv1.ChangeResponse, error) {
		return srv.RestoreSnapshot(t.Context(), &curatorv1.RestoreSnapshotRequest{Id: snaps[0].ID, RequestId: id})
	}
	restored, err := restore("restore-a")
	if err != nil || listed() != 4 {
		t.Fatalf("restoring a snapshot = %v, %v with %d snapshots, want the one taken before the restore", restored, err, listed())
	}
	if again, err := restore("restore-a"); err != nil || !proto.Equal(again, restored) || listed() != 4 {
		t.Errorf("RestoreSnapshot sent again with its request ID = %v, %v with %d snapshots, want the first answer %v with 4", again, err,
			listed(), restored)
	}
	if _, err := restore("restore-b"); err != nil || listed() != 5 {
		t.Errorf("RestoreSnapshot with another request ID = %v with %d snapshots, want 5", err, listed())
	}
	if _, err := restore(""); err != nil || listed() != 6 {
		t.Errorf("RestoreSnapshot with no request ID = %v with %d snapshots, want 6", err, listed())
	}
}

// TestRemoveSnapshotWithARequestIDRemovesOnce verifies that RemoveSnapshot sent again with the same request ID answers as the first one
// did, where removing again would find the snapshot gone, and that another request ID or none removes again and is refused.
func TestRemoveSnapshotWithARequestIDRemovesOnce(t *testing.T) {
	srv, _, scope := curated(t)
	writeSkill(t, scope.Dir(), "notes")
	if _, err := srv.TakeSnapshot(t.Context(), &curatorv1.TakeSnapshotRequest{}); err != nil {
		t.Fatalf("taking a snapshot: %v", err)
	}
	snaps, err := scope.Snapshots().List()
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots = %v, %v, want the one taken", snaps, err)
	}
	remove := func(id string) (*curatorv1.ChangeResponse, error) {
		return srv.RemoveSnapshot(t.Context(), &curatorv1.RemoveSnapshotRequest{Id: snaps[0].ID, RequestId: id})
	}
	removed, err := remove("remove-a")
	if err != nil {
		t.Fatalf("removing the snapshot: %v", err)
	}
	if again, err := remove("remove-a"); err != nil || !proto.Equal(again, removed) {
		t.Errorf("RemoveSnapshot sent again with its request ID = %v, %v, want the first answer %v", again, err, removed)
	}
	for _, id := range []string{"remove-b", ""} {
		if _, err := remove(id); err == nil {
			t.Errorf("RemoveSnapshot of a removed snapshot with request ID %q succeeded, want it done again and refused", id)
		}
	}
}
