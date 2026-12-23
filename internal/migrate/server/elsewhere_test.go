package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	migratev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
)

// TestAClientElsewhereSeesTheRecordAndImportsNoFolderOfThisComputer verifies that a client elsewhere is shown the places the profile's
// import record names, without this computer being searched, so it can still see and undo what was imported; and that a pasted export
// it plans imports nothing that names a folder of this computer, such as a skill folder the export lists, before anything reads that
// folder, while a client on this computer plans the same item.
func TestAClientElsewhereSeesTheRecordAndImportsNoFolderOfThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	srv := server.New(cfg)
	mg := migrate.New(cfg, nil, nil)
	counts := &sources{}
	counts.register(mg, dir)
	secret := filepath.Join(dir, "elsewhere-secret")
	mg.Register(migrate.Sources{{
		Name:   "listing",
		Title:  "Listing app",
		Prompt: "Export your skills.",
		Pasted: true,
		Find:   func(*config.Config) []migrate.Place { return nil },
		Read: func(context.Context, *config.Config, migrate.Place, migrate.Ask) (migrate.Setup, error) {
			return migrate.Setup{Things: []migrate.Thing{{Key: "skill/kept", Title: "Skill kept", Value: migrate.Skill{Name: "kept",
				Folder: secret}}}}, nil
		},
	}})
	var looked atomic.Int32
	mg.Register(migrate.Landers{{Kind: migrate.Skill{}.Kind(), Plan: func(context.Context, *config.Config, migrate.Thing) migrate.Fit {
		looked.Add(1)
		return migrate.Fit{State: migrate.Fresh, Does: "Installs skill kept"}
	}}})
	Register(srv, cfg, mg)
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
		srv.Close()
		cfg.Close()
	})
	earlier := filepath.Join(dir, ".other-before")
	record, err := json.Marshal(migrate.Record{Version: 1, Imports: []migrate.Import{{ID: "imported-1", Source: "other", Title: "Other app",
		Place: earlier, At: time.Now(), State: migrate.Done, Things: map[string]migrate.Held{}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), profile.ImportRecord), record, 0o600); err != nil {
		t.Fatal(err)
	}
	s := &service{config: cfg, migrate: mg}

	elsewhere := context.Background()
	listed, err := s.Sources(elsewhere, &migratev1.SourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var places []*migratev1.Place
	for _, source := range listed.GetSources() {
		if source.GetName() == "other" {
			places = source.GetPlaces()
		}
	}
	if len(places) != 1 || places[0].GetPath() != earlier || places[0].GetLast().GetId() != "imported-1" {
		t.Errorf("Sources from elsewhere listed %v for the app imported before, want the recorded place with its import", places)
	}
	if n := counts.found.Load() + counts.pastedFound.Load(); n != 0 {
		t.Errorf("Sources from elsewhere searched this computer %d times", n)
	}

	planned, err := s.Plan(elsewhere, &migratev1.PlanRequest{Ask: &migratev1.Ask{Source: "listing", Text: "the export"}})
	if err != nil {
		t.Fatalf("Plan of a pasted export from elsewhere = %v", err)
	}
	if items := planned.GetItems(); len(items) != 1 || !strings.Contains(items[0].GetWhy(), secret) || looked.Load() != 0 {
		t.Errorf("Plan from elsewhere of an export listing the folder %s = %v, looked at %d times, want the item refused unread", secret,
			items, looked.Load())
	}
	local := migratev1connect.NewMigrateServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	planned, err = local.Plan(t.Context(), &migratev1.PlanRequest{Ask: &migratev1.Ask{Source: "listing", Text: "the export"}})
	if err != nil {
		t.Fatalf("Plan of a pasted export on this computer = %v", err)
	}
	if items := planned.GetItems(); len(items) != 1 || items[0].GetWhy() != "" || looked.Load() != 1 {
		t.Errorf("Plan on this computer of an export listing a skill folder = %v, looked at %d times, want the skill planned", items,
			looked.Load())
	}
}
