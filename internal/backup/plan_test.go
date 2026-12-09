package backup

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A backup host on a fresh icebath folder, for a look at what a plan takes
func planHost(t *testing.T) *Backup {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	b := New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return b
}

// A folder that a capture of a retired write-ahead log made beside a database stays out of every backup whole, finished or still being
// filled, beside a database named as SQLite names one or beside one a rule names. The database itself is taken, and so is every folder
// whose name only looks like a capture's (upstream hermes_cli/backup.py, _EXCLUDED_PREFIXES)
func TestPlanLeavesCapturesOfRetiredLogsOut(t *testing.T) {
	b := planHost(t)
	dir := t.TempDir()
	stamp := sqlitex.RetiredSuffix + "20261208-063005-4242"
	// Files of the tree by whether a backup takes them
	files := map[string]bool{
		"state.db":                          true,
		"notes" + stamp + "/keep.txt":       true,
		"state.db.retired-walrus/keep.txt":  true,
		"state.db.old/keep.txt":             true,
		"store/sessions":                    true,
		"store/other" + stamp + "/keep.txt": true,
		"boards/main/kanban.db":             true,

		"state.db" + stamp + "/state.db":                                false,
		"state.db" + stamp + "/state.db-wal":                            false,
		"state.db" + stamp + "/state.db-shm":                            false,
		"state.db" + stamp + "/" + sqlitex.RetiredManifest:              false,
		"state.db" + stamp + "-1.partial/state.db-wal":                  false,
		"state.db" + stamp + "-1.partial/" + sqlitex.RetiredManifest:    false,
		"boards/main/kanban.db" + stamp + "/kanban.db":                  false,
		"boards/main/kanban.db" + stamp + "/" + sqlitex.RetiredManifest: false,
		"store/sessions" + stamp + "/sessions":                          false,
		"store/sessions" + stamp + "/" + sqlitex.RetiredManifest:        false,
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	x := &part{name: sharedPart, dir: dir}
	x.add("store/sessions", Kept{Kind: State, Database: true, Title: "Sessions"})
	databases := []string{"state.db", "store/sessions", "boards/main/kanban.db"}
	for _, why := range []purpose{archive, local, whole} {
		taken := map[string]member{}
		for _, m := range b.plan([]*part{x}, why).members {
			taken[m.name] = m
		}
		for name, want := range files {
			m, got := taken[sharedPart+"/"+name]
			switch {
			case got != want:
				t.Errorf("purpose %d: the backup took %s: %v; want %v", why, name, got, want)
			case got && m.database != slices.Contains(databases, name):
				t.Errorf("purpose %d: %s was taken as a database: %v; want %v", why, name, m.database, !m.database)
			}
		}
		if len(taken) != len(databases)+4 {
			t.Errorf("purpose %d: the backup took %d files, %v; want the %d of the tree outside the captures", why, len(taken),
				slices.Sorted(maps.Keys(taken)), len(databases)+4)
		}
	}
}

// A folder is a capture only when the name before the suffix is that of a database file, and the suffix may come more than once
func TestRetiredTellsACaptureByTheDatabaseBeforeTheSuffix(t *testing.T) {
	x := &part{name: sharedPart, dir: t.TempDir()}
	x.add("store/sessions", Kept{Kind: State, Database: true})
	x.add("store/*.kept", Kept{Kind: State, Database: true})
	x.add("store/plain", Kept{Kind: State})
	for _, c := range []struct {
		names []string
		want  bool
	}{
		{[]string{"state.db" + sqlitex.RetiredSuffix + "20261208-063005-1"}, true},
		{[]string{"STATE.SQLITE3" + sqlitex.RetiredSuffix + "20261208-063005-1-2"}, true},
		{[]string{"state.db3" + sqlitex.RetiredSuffix + "20261208-063005-1.partial"}, true},
		{[]string{"store", "sessions" + sqlitex.RetiredSuffix + "20261208-063005-1"}, true},
		{[]string{"store", "boards.kept" + sqlitex.RetiredSuffix + "20261208-063005-1"}, true},
		{[]string{"notes" + sqlitex.RetiredSuffix + "x" + ".db" + sqlitex.RetiredSuffix + "20261208-063005-1"}, true},
		{[]string{"store", "plain" + sqlitex.RetiredSuffix + "20261208-063005-1"}, false},
		{[]string{"sessions" + sqlitex.RetiredSuffix + "20261208-063005-1"}, false},
		{[]string{sqlitex.RetiredSuffix + "20261208-063005-1"}, false},
		{[]string{"state.db.retired-wal"}, false},
		{[]string{"state.db"}, false},
		{nil, false},
	} {
		if got := x.retired(c.names); got != c.want {
			t.Errorf("retired(%q) = %v; want %v", c.names, got, c.want)
		}
	}
}

// The emergency copies an update makes beside a database stay out of every backup, published or still staged, beside any database,
// and a restore never writes over one. The databases themselves are taken (upstream hermes_cli/backup.py, _EXCLUDED_PREFIXES)
func TestPlanLeavesEmergencyCopiesOut(t *testing.T) {
	b := planHost(t)
	dir := t.TempDir()
	moment := "2026-12-08T06-30-05-000001Z-4242"
	// Files of the tree by whether a backup takes them
	files := map[string]bool{
		"state.db":              true,
		"boards/main/kanban.db": true,
		"notes.txt":             true,

		"state.db" + emergencyInfix + moment + ".bak":              false,
		"state.db" + emergencyInfix + moment + ".partial":          false,
		"state.db" + emergencyInfix + moment + ".partial-wal":      false,
		"boards/main/kanban.db" + emergencyInfix + moment + ".bak": false,
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	x := &part{name: sharedPart, dir: dir}
	for _, why := range []purpose{archive, local, whole} {
		taken := map[string]bool{}
		for _, m := range b.plan([]*part{x}, why).members {
			taken[m.name] = true
		}
		for name, want := range files {
			if got := taken[sharedPart+"/"+name]; got != want {
				t.Errorf("purpose %d: the backup took %s: %v; want %v", why, name, got, want)
			}
		}
		if len(taken) != 3 {
			t.Errorf("purpose %d: the backup took %d files, %v; want the 3 that are no emergency copy", why, len(taken),
				slices.Sorted(maps.Keys(taken)))
		}
	}
	for name, want := range files {
		if got := keepsOwn(nil, name); got == want {
			t.Errorf("a restore keeps the file in place of %s: %v; want %v", name, got, !want)
		}
	}
}
