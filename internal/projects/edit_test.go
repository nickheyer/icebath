package projects

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// foldered is an in-memory session store stub supporting folder listing, bare filtering, and prompt refresh tracking.
type foldered struct {
	sessions.Store
	// name is the configured store key under which this stub registers.
	name string
	held []*sessionsv1.Session
	// asked, listed, and refreshed record calls made during refresh.
	asked     []string
	listed    []*sessionsv1.Filter
	refreshed []string
}

func (f *foldered) Stores() map[string]sessions.Store { return map[string]sessions.Store{f.name: f} }

func (f *foldered) Folders(_ context.Context, profile string, archived bool) ([]sessions.Folder, error) {
	f.asked = append(f.asked, profile+" "+strconv.FormatBool(archived))
	var out []sessions.Folder
	for _, session := range f.held {
		if session.GetProfile() != profile || strings.TrimSpace(session.GetDirectory()) == "" || session.GetArchived() && !archived {
			continue
		}
		at := slices.IndexFunc(out, func(folder sessions.Folder) bool { return folder.Path == session.GetDirectory() })
		if at < 0 {
			out, at = append(out, sessions.Folder{Path: session.GetDirectory()}), len(out)
		}
		out[at].Sessions++
	}
	return out, nil
}

func (f *foldered) Bare(_ context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	f.listed = append(f.listed, filter)
	// Match sessions at or below filter.Directory using either path separator.
	prefix := strings.TrimRight(filter.GetDirectory(), `/\`)
	var out []*sessionsv1.Session
	for _, session := range f.held {
		dir := session.GetDirectory()
		if session.GetProfile() == filter.GetProfile() && (dir == prefix || strings.HasPrefix(dir, prefix+"/") || strings.HasPrefix(dir, prefix+`\`)) {
			out = append(out, session)
		}
	}
	return out, false, nil
}

func (f *foldered) RefreshPrompts(_ context.Context, id string) (int64, int64, error) {
	f.refreshed = append(f.refreshed, id)
	return 0, 0, nil
}

// Verify that project changes refresh prompts for all affected sessions across profiles and exclude outside or invalid paths.
func TestRefreshBuildsThePromptsInTheProjectsFolders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	store := &foldered{}
	host.Register(store)
	p := New(cfg, host, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	store.name = cfg.GetString(sessionsconfig.Store)
	site, other := t.TempDir(), t.TempDir()
	sub := filepath.Join(site, "web")
	made := func(id, profile, folder string, archived bool) *sessionsv1.Session {
		return &sessionsv1.Session{Id: id, Profile: profile, Directory: folder, Archived: archived}
	}
	store.held = []*sessionsv1.Session{
		made("root", "default", site, false),
		made("shelved", "default", site, true),
		made("nested", "default", sub, false),
		made("outside", "default", other, false),
		made("relative", "default", "web", false),
		made("blank", "default", " ", false),
		made("worked", "work", site, false),
	}
	p.refresh(t.Context(), Project{}, Project{ID: "p-site", Slug: "site", Name: "Site", Folders: []Folder{{Path: site}}})
	slices.Sort(store.refreshed)
	if want := []string{"nested", "root", "shelved", "worked"}; !slices.Equal(store.refreshed, want) {
		t.Errorf("refreshed prompts = %v, want %v", store.refreshed, want)
	}
	if want := []string{"default true", "work true"}; !slices.Equal(store.asked, want) {
		t.Errorf("queried folders = %v, want %v", store.asked, want)
	}
	var listed []string
	for _, filter := range store.listed {
		listed = append(listed, filter.GetProfile()+" "+filter.GetDirectory())
		if !filter.GetIncludeArchived() || !filter.GetIncludeHidden() || !filter.GetIncludeChildren() || !filter.GetIncludeEmpty() {
			t.Errorf("prompt refresh filter excludes sessions: %v", filter)
		}
	}
	slices.Sort(listed)
	want := []string{"default " + site, "default " + sub, "work " + site}
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Errorf("listed filters = %v, want %v", listed, want)
	}
}
