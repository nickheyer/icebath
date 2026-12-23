package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	migratev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
)

// recorded sets up a profile whose import record holds two imports from the other app's folder, the newest of them undone, and one
// import of a pasted export, with the counting sources registered.
func recorded(t *testing.T) (*config.Config, *migrate.Migrate, *sources) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	mg := migrate.New(cfg, nil, nil)
	counts := &sources{}
	counts.register(mg, dir)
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
	at := time.Now().UTC()
	folder := filepath.Join(dir, ".other")
	record, err := json.Marshal(migrate.Record{Version: 1, Imports: []migrate.Import{
		{ID: "other-1", Source: "other", Title: "Other app", Place: folder, At: at, State: migrate.Done, Things: map[string]migrate.Held{}},
		{ID: "other-2", Source: "other", Title: "Other app", Place: folder, At: at.Add(time.Minute), State: migrate.Undone,
			Undone: at.Add(2 * time.Minute), Things: map[string]migrate.Held{}},
		{ID: "pasted-1", Source: "pasted", Title: "Pasted app", At: at, State: migrate.Done, Things: map[string]migrate.Held{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), profile.ImportRecord), record, 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, mg, counts
}

// TestAgainCoversEveryPlaceAnImportStandsAt verifies that /migrate again re-imports from a place whose newest import was undone while
// the one before it was not, and reports an import of a pasted export as one that cannot be re-read instead of searching for the
// program's files.
func TestAgainCoversEveryPlaceAnImportStandsAt(t *testing.T) {
	cfg, mg, counts := recorded(t)
	v := &Verbs{migrate: mg}
	said, err := v.Run(context.Background(), cfg, From{Own: true, Here: true}, "again")
	if err != nil {
		t.Fatal(err)
	}
	if counts.read.Load() == 0 || !strings.Contains(said, "Other app: unchanged since last import.") {
		t.Errorf("/migrate again = %q, read the other app %d times, want the place of its import not undone re-read", said,
			counts.read.Load())
	}
	if !strings.Contains(said, "Pasted app: This import came from pasted text") || counts.pastedFound.Load() != 0 {
		t.Errorf("/migrate again = %q, searched for the pasted app %d times, want its import reported as not re-readable", said,
			counts.pastedFound.Load())
	}
}

// TestUndoAnswersAClientElsewhereAndAgainDoesNot verifies that one of icebath's own clients elsewhere undoes what was imported into
// the profile, through /migrate undo and through MigrateService.Undo, which reads no file of the other app, while MigrateService.Again,
// which re-reads it, is refused to such a client before anything is read.
func TestUndoAnswersAClientElsewhereAndAgainDoesNot(t *testing.T) {
	cfg, mg, counts := recorded(t)
	elsewhere := context.Background()
	s := &service{config: cfg, migrate: mg}
	// The stream is never written: Again is refused before it runs, and Undo of an import that is not there fails before it reports.
	if err := s.Again(elsewhere, &migratev1.AgainRequest{Source: "other"}, migratev1connect.MigrateServiceAgainServerStream{}); connect.CodeOf(err) !=
		connect.CodePermissionDenied {
		t.Errorf("Again from elsewhere = %v, want PermissionDenied", err)
	}
	if err := s.Undo(elsewhere, &migratev1.UndoRequest{Id: "missing"}, migratev1connect.MigrateServiceUndoServerStream{}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "not found") {
		t.Errorf("Undo from elsewhere of an import not in the record = %v, want it looked up and not found", err)
	}
	if counts.found.Load()+counts.read.Load()+counts.pastedFound.Load()+counts.pastedRead.Load() != 0 {
		t.Fatalf("a client elsewhere had the other apps searched or read")
	}
	v := &Verbs{migrate: mg}
	said, err := v.Run(elsewhere, cfg, From{Own: true}, "undo pasted")
	if err != nil || !strings.HasPrefix(said, "Undid pasted import") {
		t.Fatalf("/migrate undo pasted from an own client elsewhere = %q, %v, want the import undone", said, err)
	}
	record, err := migrate.Read(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if imp, _ := record.Import("pasted-1"); imp.State != migrate.Undone {
		t.Errorf("pasted import after undo from elsewhere = %q, want %q", imp.State, migrate.Undone)
	}
	if _, err := v.Run(elsewhere, cfg, From{Own: true}, "again pasted"); err == nil {
		t.Errorf("/migrate again from an own client elsewhere = nil error, want it refused")
	}
}
