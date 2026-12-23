package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// holds is the profile store of a backup over a config, holding nothing back.
type holds struct{ cfg *config.Config }

func (h holds) Names() ([]string, error) { return h.cfg.Profiles(), nil }
func (h holds) Exists(name string) bool  { return h.cfg.Exists(name) }
func (h holds) Hold(_ []string, _ string, _ bool, work func() error) (int, error) {
	return 0, work()
}

// TestWhatIcebathKeepsAboutExtensionsIsASecret verifies that the folder of a profile where icebath keeps an extension's OAuth sign-in and
// its other records is backed up as a secret, so a bare archive, meant to be handed on, leaves it out, while the extension's own folders
// are still backed up as data.
func TestWhatIcebathKeepsAboutExtensionsIsASecret(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := backup.New(cfg, holds{cfg: cfg}, nil)
	Register(host)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	profile := cfg.ProfileDir("default")
	// An extension's own data may hold a folder of the same name, which is its data, not icebath's records.
	for _, file := range []string{"extension-state/sample-a/oauth.json", "extension-state/sample-a/registered.json",
		"extension-data/sample-a/notes.txt", "extension-data/sample-a/extension-state/notes.txt"} {
		path := filepath.Join(profile, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"access_token":"sample-access-token"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	titled := func(bare bool) map[string]backup.Content {
		t.Helper()
		contents, _, err := host.Contents(backup.Ask{Profiles: []string{"default"}, Alone: true, Bare: bare})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]backup.Content{}
		for _, content := range contents {
			out[content.Title] = content
		}
		return out
	}
	whole := titled(false)
	if signIns, ok := whole["Extension sign-ins"]; !ok || signIns.Kind != backup.Secret || signIns.Files != 2 {
		t.Errorf("a full backup holds %+v, want the two records as the secret Extension sign-ins", whole)
	}
	bare := titled(true)
	if data, ok := bare["Extension data"]; !ok || data.Kind != backup.Data || data.Files != 2 || len(bare) != 1 {
		t.Errorf("a bare archive holds %+v, want only the extension's data, both its files", bare)
	}
}
