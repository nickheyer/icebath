package sessions

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The refusal lists each process once with every file it holds, the mark of a removed name dropped, and each thing the scan could not
// inspect once, and a forced task or a quiet file gets none (upstream held_store_refusal)
func TestRefusalGroupsTheHolders(t *testing.T) {
	t.Parallel()
	own := os.Getpid()
	path := filepath.Join(t.TempDir(), "sessions.db")
	holders := []holder{
		{pid: own, target: path + "-wal" + " (deleted)"},
		{pid: own, target: path},
		{pid: own, target: path},
		{unsure: true, target: "the list of processes in /proc can't be read"},
		{pid: 7, unsure: true, target: "the list of processes in /proc can't be read"},
	}
	refused := refusal("Freeing space", path, holders, false)
	want := "  " + sqlitex.Describe(own) + " has sessions.db, sessions.db-wal open."
	if strings.Count(refused, want) != 1 || !strings.HasPrefix(refused, "Freeing space did not start, because another process is using "+path) {
		t.Fatalf("refusal = %q; want it to start with the task and list %q once", refused, want)
	}
	if strings.Count(refused, "because the list of processes in /proc can't be read.") != 1 {
		t.Fatalf("refusal = %q; want the unsure entry once", refused)
	}
	if refusal("Freeing space", path, holders, true) != "" || refusal("Freeing space", path, nil, false) != "" {
		t.Fatal("a forced task or a file nothing holds got a refusal")
	}
}

// A file nothing holds passes; a scan that can't prove that refuses with a held error the task's force goes past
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
		t.Fatalf("exclusive on a file nothing holds = %v", err)
	case len(holders) > 0:
		if _, held := errors.AsType[*sessions.HeldError](err); !held {
			t.Fatalf("exclusive with only unsure holders %v = %v; want a held error", holders, err)
		}
		if err := exclusive("Repairing", path, true); err != nil {
			t.Fatalf("forced exclusive with only unsure holders = %v", err)
		}
	}
}

// The evidence about a process whose open files can't be read is weighed in upstream's order, mapped onto settings folders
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
		{"a live process of the folder", scope, heldEvidence{pid: 10}, true},
		{"no command line", scope, heldEvidence{pid: 11}, false},
		{"another program", scope, heldEvidence{pid: 11, argv: []string{"/usr/bin/python3", database}}, false},
		{"names the log", scope, heldEvidence{pid: 11, argv: []string{"icebath", database + "-wal"}}, true},
		{"its folder is ours", scope, heldEvidence{pid: 11, argv: []string{"icebath"}, env: map[string]string{"ICEBATH_HOME": settings}}, true},
		{"its folder is another", scope, heldEvidence{pid: 11, argv: []string{"ICEBATH.EXE"}, env: map[string]string{"ICEBATH_HOME": other}},
			false},
		{"an option names our folder", scope, heldEvidence{pid: 11, argv: []string{"icebath", "--notes=" + filepath.Join(settings, "x")}}, true},
		{"missing from the records", scope, heldEvidence{pid: 11, argv: []string{"icebath", "serve"}}, false},
		{"no records to read", holdScope{settings: settings, database: database, live: map[int]bool{}}, heldEvidence{pid: 11,
			argv: []string{"icebath", "serve"}}, true},
		{"a folder of its own and no store folder", holdScope{database: database, live: map[int]bool{}}, heldEvidence{pid: 11,
			argv: []string{"icebath"}, env: map[string]string{"ICEBATH_HOME": other}}, true},
	} {
		if got := test.scope.holds(test.e); got != test.holder {
			t.Errorf("%s: holds = %v; want %v", test.name, got, test.holder)
		}
	}
}

// The scope takes the settings folder from a store of this process with the file, or from the database's folder when it keeps process
// records, and lists the live processes of that folder
func TestHeldScopeReadsTheRecords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self, err := running.Join(dir, running.Process{Purpose: running.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	defer self.Close()
	scope := heldScope(filepath.Join(dir, "sessions.db"))
	if scope.settings != fsx.Resolved(dir) || !scope.listed || !scope.live[os.Getpid()] {
		t.Fatalf("heldScope = %+v; want the folder %s with this process live", scope, dir)
	}
	elsewhere := filepath.Join(t.TempDir(), "custom.db")
	if scope := heldScope(elsewhere); scope.settings != "" || scope.listed {
		t.Fatalf("heldScope of a database with no store and no records = %+v; want no folder", scope)
	}
	cfg := config.New(dir)
	defer cfg.Close()
	st := &store{config: cfg}
	st.holding(elsewhere)
	if scope := heldScope(elsewhere); scope.settings != fsx.Resolved(dir) || !scope.live[os.Getpid()] {
		t.Fatalf("heldScope of the database a store of this process opened = %+v; want the store's folder", scope)
	}
	// The registry keeps the store only while something else does
	runtime.KeepAlive(st)
}

// Another live store of this process on the file is an in-process holder, and one that closed its file or found it replaced is not
// (upstream in_process_state_db_holders and its retired generation)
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
		t.Fatalf("inProcessHolders = %+v; want the second store, in this process", held)
	}
	if held := second.inProcessHolders(path); len(held) != 0 {
		t.Fatalf("inProcessHolders of the open store = %+v; want none, as the first store has no file open", held)
	}
	second.halted = errors.New("replaced")
	if held := first.inProcessHolders(path); len(held) != 0 {
		t.Fatalf("inProcessHolders = %+v; want none for a store whose file was replaced", held)
	}
	// The registry keeps the stores only while something else does
	runtime.KeepAlive(second)
}
