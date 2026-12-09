package projects

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// foldered is a store that holds the sessions given and answers the reads a refresh of prompts makes: the folders the sessions of a profile
// recorded, the sessions a filter lists of a profile at or under a folder, and the rebuild of a prompt, which it records. Any other read
// reaches the nil store it holds, so a refresh that makes one fails the test
type foldered struct {
	sessions.Store
	// name is the storage the settings select, under which the store registers
	name string
	held []*sessionsv1.Session
	// asked has the profile and the archived flag of each read of the folders, listed the filter of each listing, and refreshed the
	// session of each rebuild of a prompt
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
	// A folder lists the sessions at it or under it, with either separator, as the store matches the folder of a filter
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

// A change of a project builds the prompt again of each session of each profile in a folder whose project the change made a difference
// to, archived ones included, each once: the store names the folders the sessions of each profile recorded, and only the sessions of a
// folder in the project are listed, each folder on its own and every one of them a listing of one folder, so a session in a folder under
// another one is built under its own folder. A session in a folder outside the project, in a folder given without its full path, or with no
// folder is never built again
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
		t.Errorf("the prompts built again are of %v, want %v", store.refreshed, want)
	}
	if want := []string{"default true", "work true"}; !slices.Equal(store.asked, want) {
		t.Errorf("the folders were read for %v, want %v", store.asked, want)
	}
	var listed []string
	for _, filter := range store.listed {
		listed = append(listed, filter.GetProfile()+" "+filter.GetDirectory())
		if !filter.GetIncludeArchived() || !filter.GetIncludeHidden() || !filter.GetIncludeChildren() || !filter.GetIncludeEmpty() {
			t.Errorf("a listing for the prompts leaves sessions out: %v", filter)
		}
	}
	slices.Sort(listed)
	want := []string{"default " + site, "default " + sub, "work " + site}
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Errorf("the listings read %v, want %v", listed, want)
	}
}
