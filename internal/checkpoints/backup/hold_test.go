package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// profiles is the backup's view of the profiles of cfg; it runs the work of a profile hold at once.
type profiles struct{ cfg *config.Config }

func (p profiles) Names() ([]string, error) { return p.cfg.Profiles(), nil }

func (p profiles) Exists(name string) bool { return p.cfg.Exists(name) }

func (profiles) Hold(_ []string, _ string, _ bool, work func() error) (int, error) { return 0, work() }

// stored is a backup host whose only registrant is the checkpoint folder's, with the default profile's checkpoint store, which holds
// one checkpoint of a project.
type stored struct {
	b       *backup.Backup
	cfg     *config.Config
	project string
	// store is the store's git folder, ref the project's checkpoint reference and first the checkpoint.
	store, ref, first string
}

// storedHost returns a stored host.
func storedHost(t *testing.T) *stored {
	t.Helper()
	dir := fsx.Written(t.TempDir())
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_CHECKPOINT_TIMEOUT", "")
	t.Setenv("ICEBATH_CHECKPOINTS", "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	checkpointsconfig.Register(cfg)
	b := backup.New(cfg, profiles{cfg}, nil)
	Register(b)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &stored{b: b, cfg: cfg.In("default"), project: filepath.Join(dir, "project")}
	if err := os.MkdirAll(s.project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.project, "notes.txt"), []byte("first notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s.first = checkpoints.Open(s.cfg).Take(t.Context(), s.project, "first"); s.first == "" {
		t.Fatal("no checkpoint was taken; checkpoint tests need git on the PATH")
	}
	s.store = filepath.Join(checkpoints.Base(s.cfg), "store")
	refs := strings.Fields(s.git(t, "", "for-each-ref", "--format=%(refname)", "refs/icebath"))
	if len(refs) != 1 {
		t.Fatalf("the store has references %q, want one for the project", refs)
	}
	s.ref = refs[0]
	return s
}

// git runs git on the store with input and returns what it wrote.
func (s *stored) git(t *testing.T, input string, args ...string) string {
	t.Helper()
	return gitIn(t, s.store, input, args...)
}

// gitIn runs git on the repository store with input and returns what it wrote, failing the test when git fails.
func gitIn(t *testing.T, store, input string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	cmd.Env = append(cmd.Env, "GIT_DIR="+store, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=icebath", "GIT_AUTHOR_EMAIL=icebath@local", "GIT_COMMITTER_NAME=icebath", "GIT_COMMITTER_EMAIL=icebath@local")
	cmd.Stdin = strings.NewReader(input)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, errs.String())
	}
	return strings.TrimSpace(out.String())
}

// lock takes the store lock as a checkpoint operation does, and returns what lets it go.
func (s *stored) lock(t *testing.T, ctx context.Context) func() {
	t.Helper()
	base := fsx.Resolved(checkpoints.Base(s.cfg))
	release, err := fsx.Lock(ctx, filepath.Join(filepath.Dir(base), "."+filepath.Base(base)+".lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// commit adds a checkpoint of a new file on top of the project's reference, as a checkpoint operation does, and returns it.
func (s *stored) commit(t *testing.T) string {
	t.Helper()
	blob := s.git(t, "second notes\n", "hash-object", "-w", "--stdin")
	tree := s.git(t, "100644 blob "+blob+"\tsecond.txt\n", "mktree")
	commit := s.git(t, "second\n", "commit-tree", tree, "-p", s.ref, "-F", "-")
	s.git(t, "", "update-ref", s.ref, commit)
	return commit
}

// archived writes the checkpoint store the archive at path holds into a new folder, checks with git that every object its references
// lead to is there, and returns the commit ref names in it.
func archived(t *testing.T, path, ref string) string {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	store := t.TempDir()
	for _, f := range zr.File {
		rel, ok := strings.CutPrefix(f.Name, "profiles/default/checkpoints/store/")
		if !ok {
			continue
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		at := filepath.Join(store, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, store, "", "fsck", "--full", "--strict", "--no-dangling")
	return gitIn(t, store, "", "rev-parse", "--verify", ref+"^{commit}")
}

// A backup made while a checkpoint operation holds the store lock waits for it. Meanwhile the holder collects the store's garbage, which
// packs every object and deletes the loose files the backup had already listed, and adds a checkpoint. The archive holds the store as
// the holder left it: nothing failed, every object its references lead to, and the new checkpoint.
func TestBackupCopiesTheStoreAsTheCheckpointOperationLeftIt(t *testing.T) {
	s := storedHost(t)
	out := filepath.Join(t.TempDir(), "held.zip")
	var second string
	synctest.Test(t, func(t *testing.T) {
		release := s.lock(t, t.Context())
		type result struct {
			made backup.Made
			err  error
		}
		done := make(chan result, 1)
		go func() {
			made, err := s.b.Create(t.Context(), backup.Ask{Profiles: []string{"default"}, Alone: true, Output: out}, nil)
			done <- result{made, err}
		}()
		synctest.Wait()
		select {
		case r := <-done:
			release()
			t.Fatalf("the backup finished while a checkpoint operation held the store lock (%v)", r.err)
		default:
		}
		s.git(t, "", "gc", "--prune=now", "--quiet")
		second = s.commit(t)
		release()
		r := <-done
		if r.err != nil || len(r.made.Manifest.Failed) > 0 {
			t.Fatalf("Create = (failed %v, %v), want an archive with nothing failed", r.made.Manifest.Failed, r.err)
		}
	})
	if tip := archived(t, out, s.ref); tip != second {
		t.Fatalf("the archived store's reference names %s, want the checkpoint the lock's holder added, %s", tip, second)
	}
}

// A backup whose store lock stays taken past the wait of a checkpoint operation leaves the checkpoint folder out, each file named as
// failed with the reason, rather than copying a store that is changing.
func TestBackupLeavesTheStoreOutWhileItsLockStaysTaken(t *testing.T) {
	s := storedHost(t)
	out := filepath.Join(t.TempDir(), "busy.zip")
	synctest.Test(t, func(t *testing.T) {
		release := s.lock(t, t.Context())
		defer release()
		made, err := s.b.Create(t.Context(), backup.Ask{Profiles: []string{"default"}, Alone: true, Output: out}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range made.Manifest.Members {
			if strings.HasPrefix(e.Name, "profiles/default/checkpoints/") {
				t.Fatalf("the archive holds %s, copied while a checkpoint operation held the store lock", e.Name)
			}
		}
		if len(made.Manifest.Failed) == 0 {
			t.Fatal("the archive names no file as failed, want the checkpoint folder's files")
		}
		for _, line := range made.Manifest.Failed {
			if !strings.HasPrefix(line, "profiles/default/checkpoints/") || !strings.Contains(line, "Another session is using the checkpoints") {
				t.Fatalf("the archive failed %q, want each checkpoint file failed because another session uses the checkpoints", line)
			}
		}
	})
}

// A restore waits for the store lock that a checkpoint operation holds before it puts the first file of the store back. The project's
// checkpoints were removed and their objects collected, so the backup is the only way back to them; a garbage collection the holder runs
// meanwhile finds none of the restored objects to delete, and once the lock is let go the restore puts the whole store back: git finds
// every object, and the checkpoint lists again.
func TestRestorePutsTheStoreBackWhileNoCheckpointOperationRuns(t *testing.T) {
	s := storedHost(t)
	archive := filepath.Join(t.TempDir(), "first.zip")
	if _, err := s.b.Create(t.Context(), backup.Ask{Profiles: []string{"default"}, Alone: true, Output: archive}, nil); err != nil {
		t.Fatal(err)
	}
	s.git(t, "", "update-ref", "-d", s.ref)
	s.git(t, "", "gc", "--prune=now", "--quiet")
	if out := s.git(t, "", "cat-file", "--batch-check", "--batch-all-objects"); strings.Contains(out, s.first) {
		t.Fatalf("the store still holds the removed checkpoint %s", s.first)
	}
	synctest.Test(t, func(t *testing.T) {
		release := s.lock(t, t.Context())
		type result struct {
			out backup.Outcome
			err error
		}
		done := make(chan result, 1)
		go func() {
			out, err := s.b.Restore(t.Context(), archive, backup.Restoring{Profiles: []string{"default"}, Alone: true, Others: true}, nil)
			done <- result{out, err}
		}()
		synctest.Wait()
		select {
		case r := <-done:
			release()
			t.Fatalf("the restore finished while a checkpoint operation held the store lock: wrote %d files (%v)", r.out.Written, r.err)
		default:
		}
		if _, err := os.Stat(filepath.Join(s.store, filepath.FromSlash(s.ref))); err == nil {
			release()
			t.Fatal("the restore put the project's reference back while a checkpoint operation held the store lock")
		}
		s.git(t, "", "gc", "--prune=now", "--quiet")
		release()
		r := <-done
		if r.err != nil || len(r.out.Failed) > 0 || r.out.Written == 0 {
			t.Fatalf("Restore = (%+v, %v), want the store written with nothing failed", r.out, r.err)
		}
	})
	s.git(t, "", "fsck", "--full", "--strict", "--no-dangling")
	if tip := s.git(t, "", "rev-parse", "--verify", s.ref+"^{commit}"); tip != s.first {
		t.Fatalf("the restored reference names %s, want %s", tip, s.first)
	}
	listed := checkpoints.Open(s.cfg).List(t.Context(), s.project)
	if len(listed) != 1 || listed[0].Hash != s.first {
		t.Fatalf("the restored store lists %+v, want the checkpoint %s", listed, s.first)
	}
}

// A restore whose store lock stays taken past the wait of a checkpoint operation leaves the store as it was, each of its files named as
// failed with the reason.
func TestRestoreLeavesTheStoreAsItWasWhileItsLockStaysTaken(t *testing.T) {
	s := storedHost(t)
	archive := filepath.Join(t.TempDir(), "first.zip")
	made, err := s.b.Create(t.Context(), backup.Ask{Profiles: []string{"default"}, Alone: true, Output: archive}, nil)
	if err != nil {
		t.Fatal(err)
	}
	held := 0
	for _, e := range made.Manifest.Members {
		if strings.HasPrefix(e.Name, "profiles/default/checkpoints/") {
			held++
		}
	}
	second := s.commit(t)
	synctest.Test(t, func(t *testing.T) {
		release := s.lock(t, t.Context())
		defer release()
		out, err := s.b.Restore(t.Context(), archive, backup.Restoring{Profiles: []string{"default"}, Alone: true, Others: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if held == 0 || len(out.Failed) != held {
			t.Fatalf("Restore failed %q, want each of the %d files of the checkpoint folder failed", out.Failed, held)
		}
		for _, line := range out.Failed {
			if !strings.HasPrefix(line, "profiles/default/checkpoints/") || !strings.Contains(line, "Another session is using the checkpoints") {
				t.Fatalf("Restore failed %q, want each checkpoint file failed because another session uses the checkpoints", line)
			}
		}
	})
	if tip := s.git(t, "", "rev-parse", "--verify", s.ref+"^{commit}"); tip != second {
		t.Fatalf("the reference names %s after a restore that could not hold the store, want %s as it was", tip, second)
	}
}
