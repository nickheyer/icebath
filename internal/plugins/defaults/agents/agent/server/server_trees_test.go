package server_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestSpawnTreesFollowTheirSessions builds the agent through Register over a SQLite store and checks the spawn tree folders that the
// registration declares: an archive keeps the folder, a delete removes it, a move to another profile takes it along, where the session
// lists its trees again, and a later delete on that profile removes it there
func TestSpawnTreesFollowTheirSessions(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	providers := provider.New(cfg)
	providers.Register(specs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	wires := transport.New(cfg)
	toolset := tools.New(cfg, nil)
	agentconfig.Register(cfg, providers.Options, func(*config.Config) func() []config.Option { return func() []config.Option { return nil } }, providers.Kept, nil)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	checks := new(approvals.Registry)
	approvals.New(cfg, helpers, nil).Register(checks)
	agent := agentserver.Register(&server.New(cfg).Registry, cfg, &providers.Registry, &wires.Registry, &creds.Registry, &catalog.Registry, &toolset.Registry,
		&host.Registry, &slash.New().Registry, &helpers.Registry, &prompt.New().Registry, checks, new(web.Registry), new(skills.Registry),
		&contexts.New(cfg, &toolset.Registry).Registry, new(terminal.Registry), new(worktrees.Registry), new(delegation.Registry),
		new(botdesktop.Registry), new(hooks.Registry), new(projects.Registry), new(trajectories.Registry))
	t.Cleanup(func() {
		agent.Close()
		host.Close()
	})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// folder returns the folder where the session keeps its spawn trees on the profile
	folder := func(profile, id string) string {
		return filepath.Join(cfg.ProfileDir(profile), "spawn-trees", id)
	}
	// listed returns the tree paths that the agent lists for the session
	listed := func(id string) []string {
		t.Helper()
		trees, _, err := agent.Trees(ctx, id, false, 0)
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, tree := range trees {
			paths = append(paths, tree.GetPath())
		}
		return paths
	}
	// gone fails unless no entry has the name path
	gone := func(path string) {
		t.Helper()
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s is still there: %v", path, err)
		}
	}
	// deleted deletes the session through the store and releases it, the way the sessions service deletes a session
	deleted := func(id string) {
		t.Helper()
		removed, err := store.Delete(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, each := range removed {
			host.Release(ctx, each)
		}
	}
	saved := map[string]string{}
	var ids []string
	for range 3 {
		session, err := store.Create(ctx, &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
		if err != nil {
			t.Fatal(err)
		}
		id := session.GetId()
		path, err := agent.SaveTree(id, &agentv1.SpawnTree{Subagents: []*agentv1.Subagent{{Kind: "complete", Id: "child-1"}}})
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(path) != folder("default", id) {
			t.Fatalf("the tree for %s went to %s", id, path)
		}
		ids, saved[id] = append(ids, id), path
	}
	archived, moved, kept := ids[0], ids[1], ids[2]

	response, err := store.Archive(ctx, &sessionsv1.Filter{Ids: []string{archived}, IncludeEmpty: true, IncludeOwned: true}, false)
	if err != nil || response.GetArchived() != 1 {
		t.Fatalf("the archive took %d sessions: %v", response.GetArchived(), err)
	}
	if got := listed(archived); len(got) != 1 || got[0] != saved[archived] {
		t.Fatalf("after an archive the session lists the trees %v, want %s", got, saved[archived])
	}
	deleted(archived)
	gone(folder("default", archived))

	if _, err := agent.Profile(moved, "work"); err != nil {
		t.Fatal(err)
	}
	gone(folder("default", moved))
	carried := filepath.Join(folder("work", moved), filepath.Base(saved[moved]))
	if got := listed(moved); len(got) != 1 || got[0] != carried {
		t.Fatalf("after the move the session lists the trees %v, want %s", got, carried)
	}
	deleted(moved)
	gone(folder("work", moved))

	if got := listed(kept); len(got) != 1 || got[0] != saved[kept] {
		t.Fatalf("the session that stayed lists the trees %v, want %s", got, saved[kept])
	}
}
