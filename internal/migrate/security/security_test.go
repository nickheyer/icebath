package security

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// TestAWritablePlaceIsReportedWhileAnImportFromItStands verifies that an import source other users can write is reported while any
// import from it is not undone, also when its newest import was undone and the one before it was not, and not once every import from
// it is undone.
func TestAWritablePlaceIsReportedWhileAnImportFromItStands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits for other users are a Unix notion")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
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
	place := filepath.Join(dir, "shared-source")
	if err := os.Mkdir(place, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(place, 0o777); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	write := func(imports ...migrate.Import) {
		t.Helper()
		record, err := json.Marshal(migrate.Record{Version: 1, Imports: imports})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), profile.ImportRecord), record, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := migrate.Import{ID: "first", Source: "other", Title: "Other app", Place: place, At: at, State: migrate.Done,
		Things: map[string]migrate.Held{}}
	second := migrate.Import{ID: "second", Source: "other", Title: "Other app", Place: place, At: at.Add(time.Minute), State: migrate.Undone,
		Undone: at.Add(2 * time.Minute), Things: map[string]migrate.Held{}}
	write(first, second)
	findings, err := sources(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Key != place {
		t.Errorf("findings with an import from %s not undone = %+v, want it reported", place, findings)
	}
	first.State, first.Undone = migrate.Undone, at.Add(3*time.Minute)
	write(first, second)
	if findings, err = sources(t.Context(), cfg); err != nil || len(findings) != 0 {
		t.Errorf("findings with every import from %s undone = %+v, %v, want none", place, findings, err)
	}
}
