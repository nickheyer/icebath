package backup

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// profiles is the backup's view of the profiles of cfg. It runs the work of a profile hold at once.
type profiles struct{ cfg *config.Config }

func (p profiles) Names() ([]string, error) { return p.cfg.Profiles(), nil }

func (p profiles) Exists(name string) bool { return p.cfg.Exists(name) }

func (profiles) Hold(_ []string, _ string, _ bool, work func() error) (int, error) { return 0, work() }

// apiHost returns a backup host whose only registrant is the API state's, and the default profile's api folder, whose index names the
// response one, whose body is beside it.
func apiHost(t *testing.T) (*backup.Backup, string) {
	t.Helper()
	dir := fsx.Written(t.TempDir())
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	b := backup.New(cfg, profiles{cfg}, nil)
	Register(b)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	folder := filepath.Join(cfg.ProfileDir("default"), "api")
	stored(t, folder, "one")
	return b, folder
}

// stored writes the body of response name and an index that names it alone, sweeping every other body, as a write of the API state does.
func stored(t *testing.T, folder, name string) {
	t.Helper()
	bodies := filepath.Join(folder, "responses")
	if err := os.MkdirAll(bodies, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bodies, name+".json"), []byte(`{"id":"`+name+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(bodies)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != name+".json" {
			if err := os.Remove(filepath.Join(bodies, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(folder, "state.json"), []byte(`{"responses":{"`+name+`":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// locked takes the API state's lock as a write of the API state does, and returns what lets it go.
func locked(t *testing.T, folder string) func() {
	t.Helper()
	release, err := fsx.Lock(t.Context(), fsx.LockPath(filepath.Join(folder, "state.json")), 0)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// A backup made while a write of the API state holds its lock waits for it, and then copies the index and the bodies as that write left
// them: the index names the response the write stored, and its body is in the archive, while the body the write swept is not.
func TestBackupCopiesTheAPIStateAsItsWriteLeftIt(t *testing.T) {
	b, folder := apiHost(t)
	out := filepath.Join(t.TempDir(), "api.zip")
	synctest.Test(t, func(t *testing.T) {
		release := locked(t, folder)
		done := make(chan error, 1)
		go func() {
			_, err := b.Create(t.Context(), backup.Ask{Profiles: []string{"default"}, Alone: true, Output: out}, nil)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			release()
			t.Fatalf("the backup finished while a write of the API state held its lock (%v)", err)
		default:
		}
		stored(t, folder, "two")
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	zr, err := zip.OpenReader(out)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	files := map[string]string{}
	for _, f := range zr.File {
		if rel, ok := strings.CutPrefix(f.Name, "profiles/default/api/"); ok {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(r)
			r.Close()
			if err != nil {
				t.Fatal(err)
			}
			files[rel] = string(data)
		}
	}
	if len(files) != 2 || files["state.json"] != `{"responses":{"two":{}}}` || files["responses/two.json"] != `{"id":"two"}` {
		t.Fatalf("the archive holds the API state %q, want the index naming two and two's body alone", files)
	}
}

// A restore waits for the lock a write of the API state holds before it puts the first file back, so a write that read the index before
// the restore neither sweeps the bodies the restore puts back nor writes its index over the restored one. Once the lock is let go the
// restored index names the restored body.
func TestRestorePutsTheAPIStateBackWhileNoWriteRuns(t *testing.T) {
	b, folder := apiHost(t)
	archive := filepath.Join(t.TempDir(), "one.zip")
	if _, err := b.Create(t.Context(), backup.Ask{Profiles: []string{"default"}, Alone: true, Output: archive}, nil); err != nil {
		t.Fatal(err)
	}
	stored(t, folder, "two")
	synctest.Test(t, func(t *testing.T) {
		release := locked(t, folder)
		done := make(chan error, 1)
		go func() {
			_, err := b.Restore(t.Context(), archive, backup.Restoring{Profiles: []string{"default"}, Alone: true, Others: true}, nil)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			release()
			t.Fatalf("the restore finished while a write of the API state held its lock (%v)", err)
		default:
		}
		if fsx.Exists(filepath.Join(folder, "responses", "one.json")) {
			release()
			t.Fatal("the restore put a body back while a write of the API state held its lock")
		}
		stored(t, folder, "three")
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	index, err := os.ReadFile(filepath.Join(folder, "state.json"))
	if err != nil || string(index) != `{"responses":{"one":{}}}` || !fsx.Exists(filepath.Join(folder, "responses", "one.json")) {
		t.Fatalf("the restored API state has the index %q (%v), want the index naming one with one's body beside it", index, err)
	}
}
