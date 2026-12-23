package server_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	migratedoctor "github.com/lotekrelay/icebath/v2/internal/migrate/doctor"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// TestTheDoctorsReimportHoldsAnUnprovenClientToCanLower verifies, with the grants of real callers, that /doctor fix re-imports an
// interrupted import only where MigrateService.Again would: a local program with a host-wide ticket that nothing proves the user started
// is held to CanLower (with no window to confirm in, refused) before the other app is read; a connection held to one profile and an agent
// process are refused as callers elsewhere are; and a seated terminal's program re-imports it.
func TestTheDoctorsReimportHoldsAnUnprovenClientToCanLower(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	t.Cleanup(func() { cfg.Close() })
	mg := migrate.New(cfg, nil, nil)
	folder := filepath.Join(dir, ".other")
	var read atomic.Int32
	mg.Register(migrate.Sources{{Name: "other", Title: "Other app",
		Find: func(*config.Config) []migrate.Place { return []migrate.Place{{Path: folder, Label: "home"}} },
		Read: func(context.Context, *config.Config, migrate.Place, migrate.Ask) (migrate.Setup, error) {
			read.Add(1)
			return migrate.Setup{}, nil
		}}})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(migrate.Record{Version: 1, Imports: []migrate.Import{{ID: "other-1", Source: "other", Title: "Other app",
		Place: folder, At: time.Now().UTC(), State: migrate.Running, Things: map[string]migrate.Held{}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), profile.ImportRecord), record, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg)
	t.Cleanup(func() { srv.Close() })
	host := doctor.New(cfg)
	migratedoctor.Register(host, mg)
	fix := func(grant server.Grant) (string, error) {
		t.Helper()
		var repaired []doctor.Repaired
		if _, err := host.Run(server.Granting(context.Background(), srv, grant), cfg, doctor.Ask{Only: []string{"migrate.unfinished"},
			Repair: true, Finding: "migrate.unfinished/other-1"}, func(result doctor.Result) {
			repaired = append(repaired, result.Repairs...)
		}); err != nil {
			t.Fatal(err)
		}
		if len(repaired) != 1 {
			t.Fatalf("repairs = %+v, want the interrupted import's", repaired)
		}
		return repaired[0].Said, repaired[0].Err
	}
	// A grant's capabilities are sorted, as Tickets.Mint sorts them.
	interactive := slices.Sorted(slices.Values([]string{server.CanApprove, server.CanLock, server.CanLower, server.CanRead}))
	for _, c := range []struct {
		name  string
		grant server.Grant
		want  string
	}{
		{"an unproven local program with a host-wide ticket", server.Grant{Profile: "default", Subject: "uid:1000",
			Purpose: server.PurposeInteractive, Scope: server.ScopeHost, Capabilities: interactive},
			"No client that answers server requests is connected"},
		{"a connection held to one profile", server.Grant{Profile: "default", Subject: "uid:1000", Purpose: server.PurposeInteractive,
			Scope: server.ScopeProfile, Capabilities: interactive, Seated: true}, "computer that runs icebath"},
		{"an agent process", server.Grant{Profile: "default", Subject: "uid:1000", Purpose: server.PurposeInteractive,
			Scope: server.ScopeHost, Capabilities: []string{server.CanRead}, Agent: true}, "computer that runs icebath"},
	} {
		if said, err := fix(c.grant); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("repair for %s = %q, %v, want it refused (%q)", c.name, said, err, c.want)
		}
	}
	if n := read.Load(); n != 0 {
		t.Fatalf("refused repairs read the other app %d times", n)
	}
	said, err := fix(server.Grant{Profile: "default", Subject: "uid:1000", Purpose: server.PurposeInteractive, Scope: server.ScopeHost,
		Capabilities: interactive, Seated: true})
	if err != nil || !strings.HasPrefix(said, "Re-imported") || read.Load() != 1 {
		t.Errorf("repair for a seated terminal's program = %q, %v, read %d times, want the other app re-read", said, err, read.Load())
	}
}
