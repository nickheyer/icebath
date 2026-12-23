package server

import (
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	localconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	localterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/terminal"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects/tree"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	projectsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// served returns the project service over the sessions, command and projects hosts of a fresh settings folder, with its settings and
// its session store.
func served(t *testing.T) (*service, *config.Config, sessions.Store) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	points := hooks.New(cfg)
	stores := sessions.New(cfg, points)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	host := terminal.New(cfg, points)
	localconfig.Register(cfg)
	localterminal.Register(&host.Registry, nil, nil)
	toolsconfig.Register(cfg, nil, nil, nil)
	folders := projects.New(cfg, stores, host)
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
		_ = host.Close()
		_ = stores.Close()
		cfg.Close()
	})
	store, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	verbs := &Verbs{config: cfg, projects: folders, sessions: &stores.Registry}
	return &service{config: cfg, projects: folders, verbs: verbs, stores: &stores.Registry, trees: tree.New()}, cfg, store
}

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, so every request that runs takes effect again and one answered from its receipt leaves what undo put back, and sentOnce
// leaves things as it found them. effects counts what the requests did, or tells whether the change they make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// TestProjectChangesAnswerARepeatOnce verifies, for every project call that takes a request ID, that a request sent again with the same
// request ID gets the first answer and does nothing twice, also after what it changed was put back, and that the same request with
// another request ID, and with none, acts again.
func TestProjectChangesAnswerARepeatOnce(t *testing.T) {
	s, cfg, store := served(t)
	ctx := t.Context()
	// fresh returns a new folder as projects keep it, with links followed.
	fresh := func() string { return fsx.Resolved(t.TempDir()) }
	main, other, more, docs := fresh(), fresh(), fresh(), fresh()
	// must fails the test when a change that sets up a step was refused.
	must := func(_ *projectsv1.ChangeResponse, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// count returns how many projects there are, archived ones included.
	count := func() int {
		t.Helper()
		kept, err := s.projects.List(true)
		if err != nil {
			t.Fatal(err)
		}
		return len(kept)
	}
	// site returns the project with slug, failing the test when there is none.
	site := func(slug string) projects.Project {
		t.Helper()
		project, err := s.projects.Get(slug)
		if err != nil {
			t.Fatal(err)
		}
		return project
	}
	// gone archives and deletes the project with slug.
	gone := func(slug string) {
		t.Helper()
		must(s.Archive(ctx, &projectsv1.ArchiveRequest{Profile: "default", Project: slug}))
		must(s.Delete(ctx, &projectsv1.DeleteRequest{Profile: "default", Project: slug}))
	}
	// created makes the project named name in folder.
	created := func(name, folder string) {
		t.Helper()
		must(s.Create(ctx, &projectsv1.CreateRequest{Profile: "default", Name: name, Folders: []string{folder}}))
	}
	// in reports 1 when check holds for the site project, and 0 otherwise.
	in := func(check func(project projects.Project) bool) func() int {
		return func() int {
			if check(site("site")) {
				return 1
			}
			return 0
		}
	}

	sentOnce(t, "Create", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.Create(ctx, &projectsv1.CreateRequest{Profile: "default", Name: "Site", Folders: []string{main}, RequestId: id})
	}, count, func() { gone("site") })
	created("Site", main)

	// folder fills in the profile, the project and the request ID of a FolderRequest.
	folder := func(request *projectsv1.FolderRequest, id string) *projectsv1.FolderRequest {
		request.Profile, request.Project, request.RequestId = "default", "site", id
		return request
	}
	sentOnce(t, "AddFolder", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.AddFolder(ctx, folder(&projectsv1.FolderRequest{Path: other}, id))
	}, func() int { return len(site("site").Folders) }, func() {
		must(s.RemoveFolder(ctx, folder(&projectsv1.FolderRequest{Path: other}, "")))
	})
	must(s.AddFolder(ctx, folder(&projectsv1.FolderRequest{Path: other}, "")))
	sentOnce(t, "RemoveFolder", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.RemoveFolder(ctx, folder(&projectsv1.FolderRequest{Path: other}, id))
	}, func() int { return len(site("site").Folders) }, func() {
		must(s.AddFolder(ctx, folder(&projectsv1.FolderRequest{Path: other}, "")))
	})
	must(s.AddFolder(ctx, folder(&projectsv1.FolderRequest{Path: more}, "")))
	sentOnce(t, "MainFolder", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.MainFolder(ctx, folder(&projectsv1.FolderRequest{Path: more}, id))
	}, in(func(project projects.Project) bool { return project.Main() == more }), func() {
		must(s.MainFolder(ctx, folder(&projectsv1.FolderRequest{Path: main}, "")))
	})
	sentOnce(t, "Label", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.Label(ctx, folder(&projectsv1.FolderRequest{Path: main, Label: "web"}, id))
	}, in(func(project projects.Project) bool {
		for _, kept := range project.Folders {
			if kept.Path == main && kept.Label == "web" {
				return true
			}
		}
		return false
	}), func() {
		must(s.Label(ctx, folder(&projectsv1.FolderRequest{Path: main}, "")))
	})
	sentOnce(t, "Archive", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.Archive(ctx, &projectsv1.ArchiveRequest{Profile: "default", Project: "site", RequestId: id})
	}, in(func(project projects.Project) bool { return project.Archived }), func() {
		must(s.Archive(ctx, &projectsv1.ArchiveRequest{Profile: "default", Project: "site", Restore: true}))
	})
	sentOnce(t, "Use", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.Use(ctx, &projectsv1.UseRequest{Profile: "default", Project: "site", RequestId: id})
	}, func() int {
		if active, ok := s.projects.Active(cfg); ok && active.Slug == "site" {
			return 1
		}
		return 0
	}, func() {
		must(s.Use(ctx, &projectsv1.UseRequest{Profile: "default"}))
	})

	session, err := store.Create(ctx, &sessionsv1.Session{Profile: "default", Directory: docs, Title: "Chat"})
	if err != nil {
		t.Fatal(err)
	}
	sentOnce(t, "Enter", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.Enter(ctx, &projectsv1.EnterRequest{Profile: "default", Project: "site", Session: session.GetId(), RequestId: id})
	}, func() int {
		found, err := store.Get(ctx, session.GetId())
		if err != nil {
			t.Fatal(err)
		}
		if found.GetDirectory() == site("site").Main() {
			return 1
		}
		return 0
	}, func() {
		if _, err := s.projects.Move(ctx, cfg, session.GetId(), docs, false); err != nil {
			t.Fatal(err)
		}
	})

	sentOnce(t, "Command", func(id string) (*projectsv1.CommandResponse, error) {
		said, err := s.Command(ctx, &projectsv1.CommandRequest{Profile: "default", Words: "create Docs " + docs, RequestId: id})
		if err == nil && !said.GetOk() {
			t.Fatalf("/projects create = %q", said.GetOutput())
		}
		return said, err
	}, count, func() { gone("docs") })

	must(s.Archive(ctx, &projectsv1.ArchiveRequest{Profile: "default", Project: "site"}))
	sentOnce(t, "Delete", func(id string) (*projectsv1.ChangeResponse, error) {
		return s.Delete(ctx, &projectsv1.DeleteRequest{Profile: "default", Project: "site", RequestId: id})
	}, count, func() {
		created("Site", main)
		must(s.Archive(ctx, &projectsv1.ArchiveRequest{Profile: "default", Project: "site"}))
	})
}
