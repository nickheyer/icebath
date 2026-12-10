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

// healthChecks initializes a test SQLite store, config, and database path under dir.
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
	// Match production profile discovery: default plus any existing profile directory.
	host.Profiling(func(name string) bool { return name == "default" || cfg.Exists(name) })
	t.Cleanup(func() {
		self.Close()
		cfg.Close()
	})
	path := file(cfg)
	if path == "" {
		t.Fatal("config did not specify a database path")
	}
	return checks{stores: &host.Registry}, cfg, path
}

// TestHealthCheckReadsTheLatchAndTheProbe verifies health checks across uninitialized, healthy, and latched corrupt states.
func TestHealthCheckReadsTheLatchAndTheProbe(t *testing.T) {
	ctx := t.Context()
	c, cfg, path := healthChecks(t, t.TempDir())
	found, err := c.health(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Status != doctor.Note || found[0].Key != "uninitialized" {
		t.Fatalf("uninitialized health = %+v, want single uninitialized note", found)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("health check created %s: %v", path, err)
	}
	kept, err := c.stores.Store(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kept.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"}); err != nil {
		t.Fatal(err)
	}
	if found, err = c.health(ctx, cfg); err != nil || len(found) != 1 || found[0].Status != doctor.Good || found[0].Detail != path {
		t.Fatalf("healthy database = (%+v, %v)", found, err)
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
		t.Fatalf("corrupt file health = %+v, want damaged fail with repair", found)
	}
	if found, _ = c.health(ctx, cfg); len(found) != 1 || found[0].Key != "damaged" {
		t.Fatalf("latched second run = %+v, want damaged", found)
	}
}

// TestHealthCheckComesFirst verifies check ordering places health first and stats last.
func TestHealthCheckComesFirst(t *testing.T) {
	c, cfg, _ := healthChecks(t, t.TempDir())
	listed := c.Checks(cfg)
	if len(listed) != 6 || listed[0].Name != "sessions.sqlite.health" || listed[3].Name != "sessions.sqlite.state" ||
		listed[4].Name != "sessions.sqlite.crossed" || listed[5].Name != "sessions.sqlite.stats" {
		t.Fatalf("unexpected checks: %+v", listed)
	}
	for i := 1; i < len(listed); i++ {
		if listed[i-1].Order >= listed[i].Order {
			t.Fatalf("checks out of order: %+v", listed)
		}
	}
}

// TestStatsCheckReadsTheStoreStatistics verifies stats skips missing databases and reports size, counts, and search tables for existing ones.
func TestStatsCheckReadsTheStoreStatistics(t *testing.T) {
	ctx := t.Context()
	c, cfg, path := healthChecks(t, t.TempDir())
	found, err := c.stats(ctx, cfg)
	if err != nil || len(found) != 0 {
		t.Fatalf("missing database stats = (%+v, %v)", found, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stats created %s: %v", path, err)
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
		t.Fatalf("stats-size = %+v in %+v", f, found)
	}
	if f := by["stats-rows"]; f.Status != doctor.Note || !strings.Contains(f.Detail, "1 session") || !strings.Contains(f.Detail, "journal mode wal") {
		t.Fatalf("stats-rows = %+v", f)
	}
	if f := by["stats-search"]; f.Status != doctor.Note || !strings.Contains(f.Detail, "messages_fts") {
		t.Fatalf("stats-search = %+v", f)
	}
	if f, ok := by["large-store"]; ok {
		t.Fatalf("unexpected large-store warning: %+v", f)
	}
}

// TestStatsFindingsFollowWhatWasRead verifies statsFindings handles partial metrics and large-store rebuild advisories.
func TestStatsFindingsFollowWhatWasRead(t *testing.T) {
	large, page := int64(largeStore+1), int64(7)
	found := keyed(statsFindings(&sessionsv1.StatsResponse{Sessions: 2, Messages: 5, PageCount: &page, SearchTables: []string{},
		LogicalSizeBytes: &large, Rebuild: &sessionsv1.Rebuild{Pending: true}}))
	if f := found["stats-size"]; f.Detail != "logical size "+strs.Size(float64(large))+", 7 pages" {
		t.Fatalf("stats-size = %q", f.Detail)
	}
	if f := found["stats-rows"]; f.Detail != "5 messages, 2 sessions" {
		t.Fatalf("stats-rows = %q", f.Detail)
	}
	if f := found["stats-search"]; f.Detail != "none" {
		t.Fatalf("stats-search = %q, want \"none\"", f.Detail)
	}
	if f := found["large-store"]; f.Status != doctor.Warn || !strings.Contains(f.Fix, "Automatic cleanup") || !strings.Contains(f.Fix, "Rebuild search") {
		t.Fatalf("large-store = %+v", f)
	}
	found = keyed(statsFindings(&sessionsv1.StatsResponse{SearchTablesUnknown: true, LogicalSizeBytes: &large}))
	if _, ok := found["stats-search"]; ok {
		t.Fatal("unexpected stats-search finding when unknown")
	}
	if _, ok := found["stats-size"]; !ok {
		t.Fatal("missing stats-size finding")
	}
	if f := found["large-store"]; strings.Contains(f.Fix, "Rebuild search") {
		t.Fatalf("unexpected Rebuild search hint: %q", f.Fix)
	}
	found = keyed(statsFindings(&sessionsv1.StatsResponse{LogicalSizeBytes: &large, SearchTeardownPending: true}))
	if f := found["large-store"]; !strings.Contains(f.Fix, "Rebuild search") {
		t.Fatalf("missing Rebuild search hint: %q", f.Fix)
	}
}

// keyed indexes findings by key.
func keyed(found []doctor.Finding) map[string]doctor.Finding {
	out := map[string]doctor.Finding{}
	for _, finding := range found {
		out[finding.Named()] = finding
	}
	return out
}

// TestStateCheckReadsTheDiagnosis verifies state skips missing databases and reports holders, integrity, writes, journal mode, and reader pool metrics.
func TestStateCheckReadsTheDiagnosis(t *testing.T) {
	ctx := t.Context()
	c, cfg, path := healthChecks(t, t.TempDir())
	found, err := c.state(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Fatalf("missing database state = %+v", found)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("state check created %s: %v", path, err)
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
		t.Fatalf("integrity = %+v in %+v", f, found)
	}
	if f := by["writes"]; f.Status != doctor.Good {
		t.Fatalf("writes = %+v in %+v", f, found)
	}
	if f := by["holders"]; f.Status != doctor.Note || f.Text == "" {
		t.Fatalf("holders = %+v", f)
	}
	if f := by["journal"]; f.Status != doctor.Note || !strings.Contains(f.Text, "wal") || f.Detail == "" {
		t.Fatalf("journal = %+v", f)
	}
	if f, ok := by["readers"]; !ok || f.Status != doctor.Note {
		t.Fatalf("readers = %+v in %+v", f, found)
	}
	for _, key := range []string{"old-log", "search-detached", "rebuild-blocked", "search-state", "write-failing", "integrity-damage"} {
		if f, ok := by[key]; ok {
			t.Fatalf("unexpected %s finding: %+v", key, f)
		}
	}
	for _, f := range found {
		if f.Wrong() {
			t.Fatalf("unexpected problem finding: %+v", f)
		}
	}
}

// TestCrossedCheckSettlesCrossings verifies profile-crossing detection, scoping, and repair actions.
func TestCrossedCheckSettlesCrossings(t *testing.T) {
	ctx := t.Context()
	c, cfg, path := healthChecks(t, t.TempDir())
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o755); err != nil {
		t.Fatal(err)
	}
	found, err := c.crossed(ctx, cfg)
	if err != nil || len(found) != 1 || found[0].Status != doctor.Good {
		t.Fatalf("missing database crossed = (%+v, %v)", found, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("crossed check created %s: %v", path, err)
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
			t.Fatalf("%s finding = %+v in %+v", key, f, found)
		}
		for _, name := range names {
			if !strings.Contains(f.Detail, name) {
				t.Fatalf("%s detail = %q, missing %s", key, f.Detail, name)
			}
		}
	}
	if strings.Contains(by["crossed-parents"].Detail, "h-cross") {
		t.Fatalf("default crossed-parents leaked unrelated crossing: %s", by["crossed-parents"].Detail)
	}
	for key, want := range map[string]string{
		"crossed-parents": "1 session was detached from its parent.",
		"crossed-routes":  "1 session retained its profile and migrated its chat key and routes.",
		"crossed-keys":    "1 session moved to the profile matching its chat key. 1 session retained its profile and migrated its chat key and routes.",
		"stray-routes":    "1 route was removed.",
	} {
		if said, err := by[key].Repair(ctx); err != nil || said != want {
			t.Fatalf("%s repair = (%q, %v), want %q", key, said, err, want)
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
		t.Fatalf("detached session = %v", got)
	}
	if got := session("m-key").GetProfile(); got != "work" {
		t.Fatalf("m-key profile = %s, want work", got)
	}
	if got := session("z-ghost"); got.GetProfile() != "default" || got.GetPeer().GetSessionKey() != "agent:main:telegram:dm:5" {
		t.Fatalf("z-ghost = %v", got)
	}
	routes, err := kept.Routes(ctx, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := routes["agent:main:telegram:dm:3"]; !ok || len(routes) != 1 {
		t.Fatalf("routes = %v, want single route for x-routed", routes)
	}
	if found, err = c.crossed(ctx, cfg); err != nil || len(found) != 1 || found[0].Status != doctor.Good {
		t.Fatalf("crossed after repair = (%+v, %v)", found, err)
	}
	if found, err = c.crossed(ctx, cfg.In("work")); err != nil || !strings.Contains(keyed(found)["crossed-parents"].Detail, "h-cross") {
		t.Fatalf("work crossed = (%+v, %v), missing h-cross", found, err)
	}
}
