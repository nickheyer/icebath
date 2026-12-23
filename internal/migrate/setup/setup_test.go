package setup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/setup"
)

// TestACallerElsewhereIsToldWhatStillStandsWithoutASearch verifies that the first-run step tells a caller that is not on the computer
// that runs icebath which programs were imported, counting one whose newest import was undone while the one before it was not, without
// searching that computer, and that a program with every import undone is not counted.
func TestACallerElsewhereIsToldWhatStillStandsWithoutASearch(t *testing.T) {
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
	mg := migrate.New(cfg, nil, nil)
	var searched atomic.Int32
	for _, name := range []string{"kept", "gone"} {
		mg.Register(migrate.Sources{{Name: name, Title: name + " app", Find: func(*config.Config) []migrate.Place {
			searched.Add(1)
			return nil
		}}})
	}
	at := time.Now().UTC()
	record, err := json.Marshal(migrate.Record{Version: 1, Imports: []migrate.Import{
		{ID: "kept-1", Source: "kept", Title: "Kept app", At: at, State: migrate.Done, Things: map[string]migrate.Held{}},
		{ID: "kept-2", Source: "kept", Title: "Kept app", At: at.Add(time.Minute), State: migrate.Undone, Undone: at.Add(2 * time.Minute),
			Things: map[string]migrate.Held{}},
		{ID: "gone-1", Source: "gone", Title: "Gone app", Place: "/elsewhere/gone", At: at, State: migrate.Undone,
			Undone: at.Add(time.Minute), Things: map[string]migrate.Held{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), profile.ImportRecord), record, 0o600); err != nil {
		t.Fatal(err)
	}
	found := steps{migrate: mg}.look(context.Background(), cfg, setup.Caller{})
	if found.Said != "Already imported: Kept app." || searched.Load() != 0 {
		t.Errorf("first-run step for a caller elsewhere = %q, searched %d times, want the program still imported named without a search",
			found.Said, searched.Load())
	}
}
