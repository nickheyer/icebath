package backup

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

func TestKeptScrubRefusesUnparsedConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("work"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	broken := []byte("providers:\n\tx: {api_key: plain}\n")

	out, err := kept{}.Scrub(cfg, backup.Kept{Path: "config.yaml", Shared: true}, broken)
	if out != nil {
		t.Fatalf("shared Scrub returned bytes %q, want nil", out)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "The shared config.yaml is not valid YAML") {
		t.Fatalf("shared Scrub error = %v", err)
	}

	out, err = kept{}.Scrub(cfg, backup.Kept{Path: "config.yaml", Shared: false}, broken)
	if out != nil {
		t.Fatalf("profile Scrub returned bytes %q, want nil", out)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "config.yaml in profile work") {
		t.Fatalf("profile Scrub error = %v", err)
	}

	other := []byte("not: yaml\tcontent")
	out, err = kept{}.Scrub(cfg, backup.Kept{Path: "other.txt", Shared: false}, other)
	if err != nil || !bytes.Equal(out, other) {
		t.Fatalf("non-config Scrub = (%q, %v), want unchanged bytes and nil error", out, err)
	}
}

type cfgProfiles struct{ cfg *config.Config }

func (p cfgProfiles) Names() ([]string, error) { return p.cfg.Profiles(), nil }
func (p cfgProfiles) Exists(name string) bool  { return p.cfg.Exists(name) }
func (p cfgProfiles) Hold(_ []string, _ string, _ bool, work func() error) (int, error) {
	return 0, work()
}

func TestABareBackupLeavesOutSettingsItCannotStrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	b := backup.New(cfg, cfgProfiles{cfg: cfg}, nil)
	Register(b)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("work"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	if err := cfg.Set(backupconfig.Secrets, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "config.yaml"), []byte("providers:\n\tx: {api_key: plain}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "notes.txt"), []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}

	made, err := b.Create(t.Context(), backup.Ask{Profiles: []string{"work"}}, nil)
	if err != nil {
		t.Fatalf("Create bare backup: %v", err)
	}
	const wantPrefix = "profiles/work/config.yaml: config.yaml in profile work is not valid YAML"
	if len(made.Manifest.Failed) != 1 || !strings.HasPrefix(made.Manifest.Failed[0], wantPrefix) {
		t.Fatalf("Manifest.Failed = %v, want 1 line starting %q", made.Manifest.Failed, wantPrefix)
	}
	if slices.ContainsFunc(made.Manifest.Members, func(e backup.Entry) bool { return e.Name == "profiles/work/config.yaml" }) {
		t.Fatalf("Manifest.Members unexpectedly included broken config.yaml: %+v", made.Manifest.Members)
	}

	zr, err := zip.OpenReader(made.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("plain")) {
			t.Fatalf("zip member %s leaked credential bytes", f.Name)
		}
	}
}
