package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	checkpointsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
)

// newProfile returns the settings of a fresh default profile with the Checkpoints settings registered.
func newProfile(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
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
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// saved takes a checkpoint of a new project folder named name beside the others of root, and returns the folder.
func saved(t *testing.T, cfg *config.Config, root, name string) string {
	t.Helper()
	folder := filepath.Join(root, name)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "notes.txt"), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if checkpoints.Open(cfg).Take(t.Context(), folder, "test") == "" {
		t.Fatalf("Take(%s) saved no checkpoint", folder)
	}
	return folder
}

// TestPrunesStartFromValuesInUse verifies a prune that gives no retention or size limit uses the profile's settings with their references
// resolved, that an explicit zero turns either off, and that a negative one is refused.
func TestPrunesStartFromValuesInUse(t *testing.T) {
	cfg := newProfile(t)
	if err := cfg.Set(checkpointsconfig.Retention, "${ICEBATH_TEST_KEEP_DAYS}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(checkpointsconfig.MaxTotalSize, "${ICEBATH_TEST_KEEP_MB}"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_KEEP_DAYS", "14")
	t.Setenv("ICEBATH_TEST_KEEP_MB", "500")
	s := &service{config: cfg}
	pruned, err := s.Prune(t.Context(), &checkpointsv1.PruneRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if pruned.GetRetentionDays() != 14 || pruned.GetMaxSizeMb() != 500 {
		t.Fatalf("Prune() used (%d days, %d MB), want the settings in use (14 days, 500 MB)", pruned.GetRetentionDays(), pruned.GetMaxSizeMb())
	}
	zero, negative := int32(0), int32(-1)
	pruned, err = s.Prune(t.Context(), &checkpointsv1.PruneRequest{RetentionDays: &zero, MaxSizeMb: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if pruned.GetRetentionDays() != 0 || pruned.GetMaxSizeMb() != 0 {
		t.Fatalf("Prune(0, 0) used (%d days, %d MB), want both off", pruned.GetRetentionDays(), pruned.GetMaxSizeMb())
	}
	if _, err := s.Prune(t.Context(), &checkpointsv1.PruneRequest{RetentionDays: &negative}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Prune(-1 days) error = %v, want InvalidArgument", err)
	}
}

// TestPruneKeepsGoneFoldersUntilNamed verifies the service never deletes the checkpoints of a folder that is gone unless the request
// confirms it, lists it instead, deletes nothing in a dry run, and deletes exactly the confirmed project.
func TestPruneKeepsGoneFoldersUntilNamed(t *testing.T) {
	cfg := newProfile(t)
	root := fsx.Written(t.TempDir())
	saved(t, cfg, root, "kept")
	gone := saved(t, cfg, root, "gone")
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	s := &service{config: cfg}
	pruned, err := s.Prune(t.Context(), &checkpointsv1.PruneRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned.GetMissing()) != 1 || pruned.GetOrphans() != 0 {
		t.Fatalf("Prune() = %v, want the gone folder listed and kept", pruned)
	}
	hash := pruned.GetMissing()[0].GetHash()
	planned, err := s.Prune(t.Context(), &checkpointsv1.PruneRequest{Confirmed: []string{hash}, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if planned.GetOrphans() != 1 || len(planned.GetDeleted()) != 1 {
		t.Fatalf("Prune(dry run) = %v, want the confirmed project reported", planned)
	}
	status, err := s.Status(t.Context(), &checkpointsv1.StatusRequest{})
	if err != nil || len(status.GetProjects()) != 2 {
		t.Fatalf("Status() after a dry run = (%v, %v), want both projects", status, err)
	}
	if _, err := s.Prune(t.Context(), &checkpointsv1.PruneRequest{Confirmed: []string{hash}}); err != nil {
		t.Fatal(err)
	}
	status, err = s.Status(t.Context(), &checkpointsv1.StatusRequest{})
	if err != nil || len(status.GetProjects()) != 1 || !status.GetProjects()[0].GetExists() {
		t.Fatalf("Status() after confirming = (%v, %v), want only the project whose folder exists", status, err)
	}
}

// TestCheckpointsVerbs verifies /checkpoints asks before clearing, names the gone folders and deletes them only once named, and refuses
// what it does not know with its usage.
func TestCheckpointsVerbs(t *testing.T) {
	cfg := newProfile(t)
	root := fsx.Written(t.TempDir())
	saved(t, cfg, root, "kept")
	gone := saved(t, cfg, root, "gone")
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	v := &Verbs{service: &service{config: cfg}}
	run := func(line string) string {
		t.Helper()
		said, err := v.Run(t.Context(), cfg, line)
		if err != nil {
			return err.Error()
		}
		return said
	}
	if said := run("teleport"); !strings.Contains(said, "Unknown /checkpoints command") {
		t.Errorf("/checkpoints teleport = %q, want the unknown command named", said)
	}
	if said := run("prune orphans"); !strings.Contains(said, "Name the folders that are gone") {
		t.Errorf("/checkpoints prune orphans = %q, want the hashes asked for", said)
	}
	said := run("prune")
	if !strings.Contains(said, "are gone") || !strings.Contains(said, gone) {
		t.Fatalf("/checkpoints prune = %q, want the gone folder %s listed", said, gone)
	}
	status := checkpoints.Open(cfg).Status(t.Context())
	hash := ""
	for _, project := range status.Projects {
		if !project.Exists {
			hash = project.Hash
		}
	}
	if len(status.Projects) != 2 || hash == "" {
		t.Fatalf("projects after /checkpoints prune = %+v, want the gone folder kept", status.Projects)
	}
	run("prune orphans " + hash[:8])
	if left := checkpoints.Open(cfg).Status(t.Context()).Projects; len(left) != 1 || !left[0].Exists {
		t.Fatalf("projects after /checkpoints prune orphans = %+v, want only the folder that exists", left)
	}
	if said := run("clear"); !strings.Contains(said, "--yes") || !checkpoints.Open(cfg).Status(t.Context()).Exists {
		t.Fatalf("/checkpoints clear = %q, want it to ask for --yes and delete nothing", said)
	}
	if said := run("clear --yes"); !strings.Contains(said, "Deleted every checkpoint") || checkpoints.Open(cfg).Status(t.Context()).Exists {
		t.Errorf("/checkpoints clear --yes = %q, want every checkpoint deleted", said)
	}
}
