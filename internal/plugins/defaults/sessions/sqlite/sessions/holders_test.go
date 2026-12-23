package sessions

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Verifies that refusal deduplicates PIDs/files, strips " (deleted)" suffixes, deduplicates unsure reasons, and honors force.
func TestRefusalGroupsTheHolders(t *testing.T) {
	t.Parallel()
	own := os.Getpid()
	path := filepath.Join(t.TempDir(), "sessions.db")
	holders := []holder{
		{pid: own, target: path + "-wal" + " (deleted)"},
		{pid: own, target: path},
		{pid: own, target: path},
		{unsure: true, target: "cannot read process list in /proc"},
		{pid: 7, unsure: true, target: "cannot read process list in /proc"},
	}
	refused := refusal("Freeing space", path, holders, false)
	want := "  " + sqlitex.Describe(own) + " has sessions.db, sessions.db-wal open."
	if strings.Count(refused, want) != 1 || !strings.HasPrefix(refused, "Freeing space did not start because another process is using "+path) {
		t.Fatalf("refusal = %q; want prefix with task and %q once", refused, want)
	}
	if strings.Count(refused, "cannot read process list in /proc.") != 1 {
		t.Fatalf("refusal = %q; want unsure entry once", refused)
	}
	if refusal("Freeing space", path, holders, true) != "" || refusal("Freeing space", path, nil, false) != "" {
		t.Fatal("forced task or empty holder list unexpectedly produced a refusal")
	}
}

// Verifies exclusive behavior when no holders exist vs when only unsure holders exist.
func TestExclusiveFollowsTheScan(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	holders := foreignHolders(path)
	err := exclusive("Repairing", path, false)
	switch {
	case len(holders) == 0 && err != nil:
		t.Fatalf("exclusive with no holders = %v", err)
	case len(holders) > 0:
		if _, held := errors.AsType[*sessions.HeldError](err); !held {
			t.Fatalf("exclusive with unsure holders %v = %v, want *sessions.HeldError", holders, err)
		}
		if err := exclusive("Repairing", path, true); err != nil {
			t.Fatalf("forced exclusive with unsure holders = %v", err)
		}
	}
}

// Verifies holdScope.holds precedence across live PIDs, argv paths, ICEBATH_HOME, and missing process registries.
func TestHoldScopeWeighsTheEvidence(t *testing.T) {
	t.Parallel()
	settings := fsx.Resolved(t.TempDir())
	database := filepath.Join(settings, "sessions.db")
	scope := holdScope{settings: settings, database: database, family: []string{database, database + "-wal", database + "-shm",
		database + "-journal"}, live: map[int]bool{10: true}, listed: true}
	other := fsx.Resolved(t.TempDir())
	for _, test := range []struct {
		name   string
		scope  holdScope
		e      heldEvidence
		holder bool
	}{
		{"live process in config dir", scope, heldEvidence{pid: 10}, true},
		{"no argv", scope, heldEvidence{pid: 11}, false},
		{"non-icebath binary", scope, heldEvidence{pid: 11, argv: []string{"/usr/bin/python3", database}}, false},
		{"argv references WAL", scope, heldEvidence{pid: 11, argv: []string{"icebath", database + "-wal"}}, true},
		{"matching ICEBATH_HOME", scope, heldEvidence{pid: 11, argv: []string{"icebath"}, env: map[string]string{"ICEBATH_HOME": settings}}, true},
		{"different ICEBATH_HOME", scope, heldEvidence{pid: 11, argv: []string{"ICEBATH.EXE"}, env: map[string]string{"ICEBATH_HOME": other}},
			false},
		{"flag references config dir", scope, heldEvidence{pid: 11, argv: []string{"icebath", "--notes=" + filepath.Join(settings, "x")}}, true},
		{"absent from process registry", scope, heldEvidence{pid: 11, argv: []string{"icebath", "serve"}}, false},
		{"unreadable process registry", holdScope{settings: settings, database: database, live: map[int]bool{}}, heldEvidence{pid: 11,
			argv: []string{"icebath", "serve"}}, true},
		{"unmatched ICEBATH_HOME without store dir", holdScope{database: database, live: map[int]bool{}}, heldEvidence{pid: 11,
			argv: []string{"icebath"}, env: map[string]string{"ICEBATH_HOME": other}}, true},
	} {
		if got := test.scope.holds(test.e); got != test.holder {
			t.Errorf("%s: holds = %v; want %v", test.name, got, test.holder)
		}
	}
}

// Verifies that heldScope resolves the config directory and live PIDs from process records or in-process stores.
func TestHeldScopeReadsTheRecords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self, err := running.Join(dir, running.Process{Purpose: running.AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	defer self.Close()
	scope := heldScope(filepath.Join(dir, "sessions.db"))
	if scope.settings != fsx.Resolved(dir) || !scope.listed || !scope.live[os.Getpid()] {
		t.Fatalf("heldScope = %+v; want settings %s with current PID live", scope, dir)
	}
	elsewhere := filepath.Join(t.TempDir(), "custom.db")
	if scope := heldScope(elsewhere); scope.settings != "" || scope.listed {
		t.Fatalf("heldScope for isolated db = %+v; want empty settings", scope)
	}
	cfg := config.New(dir)
	defer cfg.Close()
	st := &store{config: cfg}
	st.holding(elsewhere)
	if scope := heldScope(elsewhere); scope.settings != fsx.Resolved(dir) || !scope.live[os.Getpid()] {
		t.Fatalf("heldScope for registered store = %+v; want store settings dir", scope)
	}
	// Keep st alive so its weak pointer remains in heldStores.
	runtime.KeepAlive(st)
}

// Verifies that inProcessHolders detects other live in-process stores on the same path and ignores closed or halted stores.
func TestInProcessHolders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	cfg := config.New(dir)
	defer cfg.Close()
	uri, err := sqlitex.URI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first, second := &store{config: cfg}, &store{config: cfg, db: db, path: path}
	first.holding(path)
	second.holding(path)
	if held := first.inProcessHolders(path); len(held) != 1 || held[0].pid != os.Getpid() {
		t.Fatalf("inProcessHolders = %+v; want second store in current process", held)
	}
	if held := second.inProcessHolders(path); len(held) != 0 {
		t.Fatalf("inProcessHolders for open store = %+v; want empty when sibling is closed", held)
	}
	second.halted = errors.New("replaced")
	if held := first.inProcessHolders(path); len(held) != 0 {
		t.Fatalf("inProcessHolders = %+v; want empty for halted store", held)
	}
	// Keep second alive so its weak pointer remains in heldStores.
	runtime.KeepAlive(second)
}
