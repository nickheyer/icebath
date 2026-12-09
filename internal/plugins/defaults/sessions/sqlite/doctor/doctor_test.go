package doctor

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// healthChecks returns the checks of the plugin over a SQLite store kept under dir, the settings of the default profile, and the path
// of the database file
func healthChecks(t *testing.T, dir string) (checks, *config.Config, string) {
	t.Helper()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	// The host knows the profiles as it does in production: default, and each one with a folder
	host.Profiling(func(name string) bool { return name == "default" || cfg.Exists(name) })
	t.Cleanup(func() {
		self.Close()
		cfg.Close()
	})
	path := file(cfg)
	if path == "" {
		t.Fatal("the settings name no database file")
	}
	return checks{stores: &host.Registry}, cfg, path
}

// The health check notes a database that is not made yet, finds a written one that reads cleanly, and fails a file that is not a
// database, offering a repair for it
func TestHealthCheckReadsTheLatchAndTheProbe(t *testing.T) {
	ctx := t.Context()
	c, cfg, path := healthChecks(t, t.TempDir())
	found, err := c.health(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Status != doctor.Note || found[0].Key != "uninitialized" {
		t.Fatalf("a database that is not made yet is found as %+v", found)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the check made %s: %v", path, err)
	}
	kept, err := c.stores.Store(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kept.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"}); err != nil {
		t.Fatal(err)
	}
	if found, err = c.health(ctx, cfg); err != nil || len(found) != 1 || found[0].Status != doctor.Good || found[0].Detail != path {
		t.Fatalf("a written database is found as %+v (%v)", found, err)
	}

	c, cfg, path = healthChecks(t, t.TempDir())
	if err := os.WriteFile(path, bytes.Repeat([]byte("this is not sqlite"), 512), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err = c.health(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Status != doctor.Fail || found[0].Key != "damaged" || found[0].Repair == nil || found[0].Fix == "" {
		t.Fatalf("a file that is not a database is found as %+v", found)
	}
	if found, _ = c.health(ctx, cfg); len(found) != 1 || found[0].Key != "damaged" {
		t.Fatalf("the latched file is found as %+v on the second run", found)
	}
}

// The health check comes first among the checks of the database file, before the file system, the log, the diagnosis, the profile
// crossings and the statistics, which come last
func TestHealthCheckComesFirst(t *testing.T) {
	c, cfg, _ := healthChecks(t, t.TempDir())
	listed := c.Checks(cfg)
	if len(listed) != 6 || listed[0].Name != "sessions.sqlite.health" || listed[3].Name != "sessions.sqlite.state" ||
		listed[4].Name != "sessions.sqlite.crossed" || listed[5].Name != "sessions.sqlite.stats" {
		t.Fatalf("the checks are %+v", listed)
	}
	for i := 1; i < len(listed); i++ {
		if listed[i-1].Order >= listed[i].Order {
			t.Fatalf("the checks are not in their order: %+v", listed)
		}
	}
}

// The statistics check finds nothing in a database that is not made yet and makes no file. In a written database it notes the size of
// the file, the messages and sessions it keeps with its journal mode, and its search tables, and warns of no large store
func TestStatsCheckReadsTheStoreStatistics(t *testing.T) {
	ctx := t.Context()
	c, cfg, path := healthChecks(t, t.TempDir())
	found, err := c.stats(ctx, cfg)
	if err != nil || len(found) != 0 {
		t.Fatalf("a database that is not made yet is found as %+v (%v)", found, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the statistics check made %s: %v", path, err)
	}
	kept, err := c.stores.Store(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kept.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"}); err != nil {
		t.Fatal(err)
	}
	if found, err = c.stats(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	by := keyed(found)
	if f := by["stats-size"]; f.Status != doctor.Note || !strings.Contains(f.Detail, "logical size") || !strings.Contains(f.Detail, "free") {
		t.Fatalf("the size of a written database is found as %+v in %+v", f, found)
	}
	if f := by["stats-rows"]; f.Status != doctor.Note || !strings.Contains(f.Detail, "1 session") || !strings.Contains(f.Detail, "journal mode wal") {
		t.Fatalf("what a written database keeps is found as %+v", f)
	}
	if f := by["stats-search"]; f.Status != doctor.Note || !strings.Contains(f.Detail, "messages_fts") {
		t.Fatalf("the search tables of a written database are found as %+v", f)
	}
	if f, ok := by["large-store"]; ok {
		t.Fatalf("a small database is found large: %+v", f)
	}
}

// The statistics read only as far as each fact was read: a fact left unset gives no words, a store that lists no search table says none,
// and one whose list could not be read gives no finding for it. A store past the large size warns, and adds the rebuild of the search
// index while one is pending (upstream _render_state_db_stats)
func TestStatsFindingsFollowWhatWasRead(t *testing.T) {
	large, page := int64(largeStore+1), int64(7)
	found := keyed(statsFindings(&sessionsv1.StatsResponse{Sessions: 2, Messages: 5, PageCount: &page, SearchTables: []string{},
		LogicalSizeBytes: &large, Rebuild: &sessionsv1.Rebuild{Pending: true}}))
	if f := found["stats-size"]; f.Detail != "logical size "+strs.Size(float64(large))+", 7 pages" {
		t.Fatalf("the size with the free pages and the log unread reads %q", f.Detail)
	}
	if f := found["stats-rows"]; f.Detail != "5 messages, 2 sessions" {
		t.Fatalf("what the store keeps reads %q", f.Detail)
	}
	if f := found["stats-search"]; f.Detail != "none" {
		t.Fatalf("a store that lists no search table reads %q", f.Detail)
	}
	if f := found["large-store"]; f.Status != doctor.Warn || !strings.Contains(f.Fix, "Automatic cleanup") || !strings.Contains(f.Fix, "Rebuild search") {
		t.Fatalf("a large store with a pending rebuild is found as %+v", f)
	}
	found = keyed(statsFindings(&sessionsv1.StatsResponse{SearchTablesUnknown: true, LogicalSizeBytes: &large}))
	if _, ok := found["stats-search"]; ok {
		t.Fatal("search tables whose read failed give a finding")
	}
	if _, ok := found["stats-size"]; !ok {
		t.Fatal("the size read is left out beside a failed read")
	}
	if f := found["large-store"]; strings.Contains(f.Fix, "Rebuild search") {
		t.Fatalf("a large store with no rebuild pending is told to rebuild: %q", f.Fix)
	}
	found = keyed(statsFindings(&sessionsv1.StatsResponse{LogicalSizeBytes: &large, SearchTeardownPending: true}))
	if f := found["large-store"]; !strings.Contains(f.Fix, "Rebuild search") {
		t.Fatalf("a large store whose replaced search index waits to be cleared is not told to rebuild: %q", f.Fix)
	}
}

// keyed returns the findings by their key
func keyed(found []doctor.Finding) map[string]doctor.Finding {
	out := map[string]doctor.Finding{}
	for _, finding := range found {
		out[finding.Named()] = finding
	}
	return out
}

// The diagnosis finds nothing in a database that is not made yet and makes no file. In a written database it counts the processes that
// have it open, finds no damage in the quick integrity check, finds that it takes writes, notes its journal mode and how the readers of
// this process did, and reports no search index set aside
func TestStateCheckReadsTheDiagnosis(t *testing.T) {
	ctx := t.Context()
	c, cfg, path := healthChecks(t, t.TempDir())
	found, err := c.state(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Fatalf("a database that is not made yet is found as %+v", found)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the diagnosis made %s: %v", path, err)
	}
	kept, err := c.stores.Store(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kept.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"}); err != nil {
		t.Fatal(err)
	}
	if found, err = c.state(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	by := keyed(found)
	if f := by["integrity"]; f.Status != doctor.Good {
		t.Fatalf("the quick integrity check of a written database is found as %+v in %+v", f, found)
	}
	if f := by["writes"]; f.Status != doctor.Good {
		t.Fatalf("the write check of a written database is found as %+v in %+v", f, found)
	}
	if f := by["holders"]; f.Status != doctor.Note || f.Text == "" {
		t.Fatalf("the holders of a written database are found as %+v", f)
	}
	if f := by["journal"]; f.Status != doctor.Note || !strings.Contains(f.Text, "wal") || f.Detail == "" {
		t.Fatalf("the journal mode of a written database is found as %+v", f)
	}
	if f, ok := by["readers"]; !ok || f.Status != doctor.Note {
		t.Fatalf("the readers of a database this process has open are found as %+v in %+v", f, found)
	}
	for _, key := range []string{"old-log", "search-detached", "rebuild-blocked", "search-state", "write-failing", "integrity-damage"} {
		if f, ok := by[key]; ok {
			t.Fatalf("a sound database is found with %s: %+v", key, f)
		}
	}
	for _, f := range found {
		if f.Wrong() {
			t.Fatalf("a sound database is found wrong: %+v", f)
		}
	}
}

// The profile check finds nothing crossing in a database that is not made yet, and makes no file. It finds each crossing that the profile
// takes part in, leaves out one between two other profiles, finds the routes of a profile that does not exist, and its repairs settle
// each one: a crossed parent is detached, a session moves to the profile of its chat key, a session whose chat key belongs to its own
// profile or to none takes its key and its routes home, and a stray route is dropped. Then it finds nothing
func TestCrossedCheckSettlesCrossings(t *testing.T) {
	ctx := t.Context()
	c, cfg, path := healthChecks(t, t.TempDir())
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o755); err != nil {
		t.Fatal(err)
	}
	found, err := c.crossed(ctx, cfg)
	if err != nil || len(found) != 1 || found[0].Status != doctor.Good {
		t.Fatalf("a database that is not made yet is found as %+v (%v)", found, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the check made %s: %v", path, err)
	}
	kept, err := c.stores.Store(store)
	if err != nil {
		t.Fatal(err)
	}
	made := func(id, profile, key, parent string) {
		t.Helper()
		session := &sessionsv1.Session{Id: id, Profile: profile, Source: "telegram"}
		if key != "" {
			session.Peer = &sessionsv1.Peer{SessionKey: key, ChatId: "7"}
		}
		if parent != "" {
			session.Relation, session.ParentId = sessions.RelationBranch, parent
		}
		if _, err := kept.Create(ctx, session); err != nil {
			t.Fatal(err)
		}
	}
	routed := func(key, entry string) {
		t.Helper()
		if err := kept.SetRoute(ctx, "telegram", key, entry); err != nil {
			t.Fatal(err)
		}
	}
	made("p-work", "work", "", "")
	made("c-cross", "default", "", "p-work")
	made("h-cross", "home", "", "p-work")
	made("m-key", "default", "agent:work:telegram:dm:2", "")
	made("x-routed", "default", "agent:main:telegram:dm:3", "")
	routed("agent:work:telegram:dm:3", `{"session_id":"x-routed","profile":"work"}`)
	made("z-ghost", "default", "agent:ghost:telegram:dm:5", "")
	routed("agent:ghost:telegram:dm:9", `{"mode":"on"}`)
	if found, err = c.crossed(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	by := keyed(found)
	for key, names := range map[string][]string{"crossed-parents": {"c-cross"}, "crossed-routes": {"x-routed"},
		"crossed-keys": {"m-key", "z-ghost"}, "stray-routes": {"agent:ghost:telegram:dm:9 in telegram"}} {
		f, ok := by[key]
		if !ok || f.Status != doctor.Warn || f.Repair == nil || f.Fix == "" {
			t.Fatalf("the %s finding is %+v in %+v", key, f, found)
		}
		for _, name := range names {
			if !strings.Contains(f.Detail, name) {
				t.Fatalf("the %s finding names %q, without %s", key, f.Detail, name)
			}
		}
	}
	if strings.Contains(by["crossed-parents"].Detail, "h-cross") {
		t.Fatalf("the check of default names a crossing between two other profiles: %s", by["crossed-parents"].Detail)
	}
	for key, want := range map[string]string{
		"crossed-parents": "1 session was detached from its parent.",
		"crossed-routes":  "1 session stayed and took its chat key and its routes into its profile.",
		"crossed-keys": "1 session moved to the profile its chat key belongs to. 1 session stayed and took its chat key and its routes " +
			"into its profile.",
		"stray-routes": "1 route was dropped.",
	} {
		if said, err := by[key].Repair(ctx); err != nil || said != want {
			t.Fatalf("the repair of %s said %q (%v), want %q", key, said, err, want)
		}
	}
	session := func(id string) *sessionsv1.Session {
		t.Helper()
		got, err := kept.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := session("c-cross"); got.GetParentId() != "" || got.GetProfile() != "default" {
		t.Fatalf("the detached session reads %v", got)
	}
	if got := session("m-key").GetProfile(); got != "work" {
		t.Fatalf("the session with the chat key of work is on %s", got)
	}
	if got := session("z-ghost"); got.GetProfile() != "default" || got.GetPeer().GetSessionKey() != "agent:main:telegram:dm:5" {
		t.Fatalf("the session with the chat key of a missing profile reads %v", got)
	}
	routes, err := kept.Routes(ctx, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := routes["agent:main:telegram:dm:3"]; !ok || len(routes) != 1 {
		t.Fatalf("the routes after the repairs are %v, want the one route into x-routed in its own profile", routes)
	}
	if found, err = c.crossed(ctx, cfg); err != nil || len(found) != 1 || found[0].Status != doctor.Good {
		t.Fatalf("after the repairs the check finds %+v (%v)", found, err)
	}
	if found, err = c.crossed(ctx, cfg.In("work")); err != nil || !strings.Contains(keyed(found)["crossed-parents"].Detail, "h-cross") {
		t.Fatalf("the check of work finds %+v (%v), without the crossing it takes part in", found, err)
	}
}
