package backup

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// profileHolds implements ProfileStore over config for tests, recording Hold calls and refusing when refuse is set.
type profileHolds struct {
	cfg    *config.Config
	calls  int
	held   [][]string
	refuse error
}

func (p *profileHolds) Names() ([]string, error) { return p.cfg.Profiles(), nil }

func (p *profileHolds) Exists(name string) bool { return p.cfg.Exists(name) }

func (p *profileHolds) Hold(names []string, _ string, _ bool, work func() error) (int, error) {
	p.calls++
	p.held = append(p.held, slices.Clone(names))
	if p.refuse != nil {
		return 0, p.refuse
	}
	return 0, work()
}

// planHost creates a Backup instance backed by a temporary config directory.
func planHost(t *testing.T) *Backup {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	b := New(cfg, &profileHolds{cfg: cfg}, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return b
}

// Verify retired-WAL capture directories beside databases are excluded from backups,
// while non-capture directories with similar names and the live databases themselves are included.
func TestPlanLeavesCapturesOfRetiredLogsOut(t *testing.T) {
	b := planHost(t)
	dir := t.TempDir()
	stamp := sqlitex.RetiredSuffix + "20261208-063005-4242"
	// Expected inclusion status for each test file.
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
				t.Errorf("purpose %d: %s included = %v, want %v", why, name, got, want)
			case got && m.database != slices.Contains(databases, name):
				t.Errorf("purpose %d: %s database flag = %v, want %v", why, name, m.database, !m.database)
			}
		}
		if len(taken) != len(databases)+4 {
			t.Errorf("purpose %d: included %d files (%v), want %d", why, len(taken),
				slices.Sorted(maps.Keys(taken)), len(databases)+4)
		}
	}
}

// Verify retired() only matches directories prefixed by a valid database filename or database rule.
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

// Verify pre-update emergency backup copies and staging files are excluded from backups and skipped on restore.
func TestPlanLeavesEmergencyCopiesOut(t *testing.T) {
	b := planHost(t)
	dir := t.TempDir()
	moment := "2026-12-08T06-30-05-000001Z-4242"
	// Expected inclusion status for each test file.
	files := map[string]bool{
		"state.db":              true,
		"boards/main/kanban.db": true,
		"notes.txt":             true,

		"state.db" + emergencyInfix + moment + ".bak":              false,
		"state.db" + emergencyInfix + moment + ".partial":          false,
		"state.db" + emergencyInfix + moment + ".partial-wal":      false,
		"boards/main/kanban.db" + emergencyInfix + moment + ".bak": false,
		"state.db" + damagedInfix + "20261208-063005.bak":          false,
		"boards/main/kanban.db" + damagedInfix + moment + ".bak":   false,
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
				t.Errorf("purpose %d: %s included = %v, want %v", why, name, got, want)
			}
		}
		if len(taken) != 3 {
			t.Errorf("purpose %d: included %d files (%v), want 3", why, len(taken),
				slices.Sorted(maps.Keys(taken)))
		}
	}
	for name, want := range files {
		if got := keepsOwn(nil, name, 0, ""); got == want {
			t.Errorf("keepsOwn(nil, %q, 0, \"\") = %v, want %v", name, got, !want)
		}
	}
}

// TestPlanFollowsALinkedPartFolder verifies planning follows a symlink at the part root itself and lists the files
// inside rather than recording the root as a single link member.
func TestPlanFollowsALinkedPartFolder(t *testing.T) {
	b := planHost(t)
	base := t.TempDir()
	realDir := filepath.Join(base, "real-icebath")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "config.yaml"), []byte("profile: default\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(base, "linked-icebath")
	if err := os.Symlink(realDir, linkedDir); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	x := &part{name: sharedPart, dir: linkedDir}
	var names []string
	for _, m := range b.plan([]*part{x}, local).members {
		names = append(names, m.name)
	}
	if !slices.Contains(names, sharedPart+"/config.yaml") {
		t.Fatalf("planned members = %v, want %s/config.yaml", names, sharedPart)
	}
	if slices.Contains(names, sharedPart) {
		t.Fatalf("planned members = %v, must not contain a member named %q", names, sharedPart)
	}
}
