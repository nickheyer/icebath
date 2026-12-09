package server

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// keptTree returns a finished spawn tree with one subagent
func keptTree() *agentv1.SpawnTree {
	return &agentv1.SpawnTree{Subagents: []*agentv1.Subagent{{Kind: "complete", Id: "child-1"}}}
}

// keptFiles returns every file below root, relative to root with forward slashes
func keptFiles(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		found = append(found, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	return found
}

// TestTreesDir checks the folder where a session keeps its spawn trees, which takes the session id as its name in the profile's
// spawn-trees folder, and a refusal for every id that can't be a folder name there
func TestTreesDir(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	a := &Agent{config: cfg}
	root := filepath.Join(cfg.ProfileDir("work"), "spawn-trees")
	for _, id := range []string{"20261208_120000_abcdef", "a..b", "a_b", "api-0123456789abcdef", "default"} {
		if dir, ok := a.treesDir("work", id); !ok || dir != filepath.Join(root, id) {
			t.Errorf("treesDir(%q) = %q, %v, want %q", id, dir, ok, filepath.Join(root, id))
		}
	}
	separator := string(filepath.Separator)
	for _, id := range []string{"", ".", "..", "../x", "a/b", "/x", ".." + separator + "x", "a" + separator + "b"} {
		if dir, ok := a.treesDir("work", id); ok {
			t.Errorf("treesDir(%q) = %q, which is not refused", id, dir)
		}
	}
}

// TestTreeFoldersLayout checks that the layout the sessions registry removes lists the folder that treesDir gives for each session, in
// the profile that the settings set, and an empty list when treesDir refuses the id
func TestTreeFoldersLayout(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	a := &Agent{config: cfg}
	layouts := treeFolders{}.Leaves(cfg.In("work"))
	if len(layouts) != 1 {
		t.Fatalf("the spawn tree folders have %d layouts, want 1", len(layouts))
	}
	layout := layouts[0]
	if root := filepath.Join(cfg.ProfileDir("work"), "spawn-trees"); layout.Dir != root || len(layout.Files) != 0 || len(layout.Runs) != 0 {
		t.Fatalf("the layout is %+v, want only folders in %s", layout, root)
	}
	if got := (treeFolders{}).Stores(); len(got) != 0 {
		t.Fatalf("the spawn tree folders declare the stores %v", got)
	}
	for _, id := range []string{"20261208_120000_abcdef", "a..b", "", ".", "..", "../x", "a/b"} {
		var want []string
		if dir, ok := a.treesDir("work", id); ok {
			want = []string{dir}
		}
		if got := layout.Paths(id); !slices.Equal(got, want) {
			t.Errorf("the layout names %v for %q, want %v", got, id, want)
		}
	}
}

// TestDeletedRemovesTrees checks that a delete through the sessions registry removes the session's spawn tree folder with every tree in
// it, that an archive, a delete in another profile and a delete for another session keep it, and that an id that can't be a folder name
// saves nothing
func TestDeletedRemovesTrees(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(treeFolders{})
	// The host has no store, so each save keeps its tree on the run's profile
	a := &Agent{config: cfg, sessions: &host.Registry}
	r := &run{profile: "work"}
	var want []string
	for _, id := range []string{"s1", "s2"} {
		path, err := a.saveTree(r, id, keptTree())
		if err != nil {
			t.Fatal(err)
		}
		folder, _ := a.treesDir("work", id)
		if filepath.Dir(path) != folder {
			t.Fatalf("the tree for %s went to %s, outside %s", id, path, folder)
		}
		want = append(want, "spawn-trees/"+id+"/"+filepath.Base(path), "spawn-trees/"+id+"/"+treesIndex)
	}
	for _, id := range []string{"../x", "a/b", "..", ".", ""} {
		if path, err := a.saveTree(r, id, keptTree()); connect.CodeOf(err) != connect.CodeInvalidArgument || path != "" {
			t.Errorf("saving a tree for %q gives %q and %v, want a refusal", id, path, err)
		}
	}
	profile := cfg.ProfileDir("work")
	slices.Sort(want)
	if got := keptFiles(t, profile); !slices.Equal(got, want) {
		t.Fatalf("the saved trees are %v, want %v", got, want)
	}
	listed := func(id string) int {
		trees, _ := a.treesOf(r, id, false, 0)
		return len(trees)
	}
	ctx := context.Background()
	settings := cfg.In("work")
	host.Deleted(ctx, settings, []string{"s1"}, "archive", "s1")
	host.Deleted(ctx, cfg.In("home"), []string{"s1"}, "delete", "s1")
	if listed("s1") != 1 {
		t.Fatal("an archive, or a delete in another profile, removed the trees of s1")
	}
	host.Deleted(ctx, settings, []string{"s1"}, "delete", "s1")
	folder, _ := a.treesDir("work", "s1")
	if _, err := os.Lstat(folder); !errors.Is(err, fs.ErrNotExist) || listed("s1") != 0 {
		t.Fatalf("a delete of s1 left its folder %s: %v", folder, err)
	}
	if listed("s2") != 1 {
		t.Fatal("a delete of s1 removed the trees of s2")
	}
	host.Deleted(ctx, settings, []string{"s2"}, "prune", "")
	if got := keptFiles(t, profile); len(got) != 0 || listed("s2") != 0 {
		t.Fatalf("a prune of s2 left %v", got)
	}
}

// placed is a store with sessions on profiles, which a test moves the way the store moves a session to another profile. looked runs once,
// inside the next read, after the read found the profile
type placed struct {
	sessions.Store
	mu       sync.Mutex
	profiles map[string]string
	looked   func()
}

func (p *placed) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": p} }

func (p *placed) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	p.mu.Lock()
	profile, ok := p.profiles[id]
	looked := p.looked
	p.looked = nil
	p.mu.Unlock()
	if looked != nil {
		looked()
	}
	if !ok {
		return nil, sessions.ErrNotFound
	}
	return &sessionsv1.Session{Id: id, Profile: profile}, nil
}

// move moves the session to the profile the way the store does: the files stay still from before the profile changes until they
// followed the session
func (p *placed) move(host *sessions.Sessions, cfg *config.Config, id, profile string) {
	defer host.Moving()()
	p.mu.Lock()
	was := p.profiles[id]
	p.profiles[id] = profile
	p.mu.Unlock()
	host.Moved(cfg.In(was), cfg.In(profile), []string{id})
}

// placedAgent returns an agent over a store that has the sessions s1 and s2 on the profile default, the host that declares the spawn
// tree folders, and a run that says default the whole time, the way a run says until the move that the store made reaches it
func placedAgent(t *testing.T) (*Agent, *run, *sessions.Sessions, *placed, *config.Config) {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	store := &placed{profiles: map[string]string{"s1": "default", "s2": "default"}}
	host.Register(store)
	host.Register(treeFolders{})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &Agent{ctx: t.Context(), config: cfg, sessions: &host.Registry}, &run{profile: "default"}, host, store, cfg
}

// treeAt returns a spawn tree with one subagent that finished at the minute, so each tree keeps its own file
func treeAt(minute int) *agentv1.SpawnTree {
	tree := keptTree()
	tree.Finished = timestamppb.New(time.Date(2026, time.December, 8, 12, minute, 0, 0, time.UTC))
	return tree
}

// waitsOnLock reports whether a goroutine is parked on the lock call that state names, such as sync.RWMutex.Lock, inside the function
// that frame names, such as (*Registry).Moving
func waitsOnLock(state, frame string) bool {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, goroutine := range strings.Split(string(buf), "\n\n") {
		header, _, _ := strings.Cut(goroutine, "\n")
		if strings.Contains(header, "["+state) && strings.Contains(goroutine, frame) {
			return true
		}
	}
	return false
}

// indexLines returns how many trees the index of the session folder lists
func indexLines(t *testing.T, folder string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(folder, treesIndex))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// TestSaveTreeFollowsMovedSession checks that a tree saved after its session moved to another profile goes to the profile that has the
// session now, beside the tree that the move carried there, even while the run still says the profile that the session left
func TestSaveTreeFollowsMovedSession(t *testing.T) {
	a, r, host, store, cfg := placedAgent(t)
	first, err := a.saveTree(r, "s1", treeAt(1))
	if err != nil {
		t.Fatal(err)
	}
	if folder, _ := a.treesDir("default", "s1"); filepath.Dir(first) != folder {
		t.Fatalf("the tree saved on default went to %s, outside %s", first, folder)
	}
	store.move(host, cfg, "s1", "work")
	second, err := a.saveTree(r, "s1", treeAt(2))
	if err != nil {
		t.Fatal(err)
	}
	folder, _ := a.treesDir("work", "s1")
	if filepath.Dir(second) != folder {
		t.Fatalf("the tree saved after the move went to %s, outside %s", second, folder)
	}
	want := []string{"s1/" + filepath.Base(first), "s1/" + filepath.Base(second), "s1/" + treesIndex}
	slices.Sort(want)
	if got := keptFiles(t, treesRoot(cfg, "work")); !slices.Equal(got, want) {
		t.Fatalf("the spawn trees on work are %v, want %v", got, want)
	}
	if got := indexLines(t, folder); got != 2 {
		t.Fatalf("the index on work lists %d trees, want both", got)
	}
	if got := keptFiles(t, treesRoot(cfg, "default")); len(got) != 0 {
		t.Fatalf("the profile that the session left keeps the spawn trees %v", got)
	}
	if trees, _ := a.treesOf(&run{profile: "work"}, "s1", false, 0); len(trees) != 2 {
		t.Fatalf("the session lists %d trees on work, want both", len(trees))
	}
}

// TestMoveWaitsForSaveTree checks that a move that starts while a tree is being saved waits until the tree is written, and then carries
// the tree with the session, so the tree never stays behind on the profile that the session left
func TestMoveWaitsForSaveTree(t *testing.T) {
	a, r, host, store, cfg := placedAgent(t)
	moved := make(chan struct{})
	// The move starts while the tree is being saved, right after the read found the session on default. The read goes on once the move
	// waits on the lock, or once the move is over when nothing holds it back, so the order is the same on every run
	store.looked = func() {
		go func() {
			defer close(moved)
			store.move(host, cfg, "s2", "work")
		}()
		for !waitsOnLock("sync.RWMutex.Lock", "(*Registry).Moving") {
			select {
			case <-moved:
				return
			default:
			}
			runtime.Gosched()
		}
	}
	path, err := a.saveTree(r, "s2", treeAt(3))
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	unread := store.looked != nil
	store.mu.Unlock()
	if unread {
		t.Fatal("the tree was saved without reading the profile that has the session")
	}
	<-moved
	if folder, _ := a.treesDir("default", "s2"); filepath.Dir(path) != folder {
		t.Fatalf("the tree went to %s while the session was on default", path)
	}
	want := []string{"s2/" + filepath.Base(path), "s2/" + treesIndex}
	slices.Sort(want)
	if got := keptFiles(t, treesRoot(cfg, "work")); !slices.Equal(got, want) {
		t.Fatalf("the spawn trees on work are %v, want the tree saved during the move %v", got, want)
	}
	if got := keptFiles(t, treesRoot(cfg, "default")); len(got) != 0 {
		t.Fatalf("the tree saved during the move stayed behind on default with %v", got)
	}
}

// TestSaveTreeRefusesDeletedSession checks that a tree for a session that the store does not have any more is refused as not found, and
// that no profile gets a folder for it
func TestSaveTreeRefusesDeletedSession(t *testing.T) {
	a, r, _, _, cfg := placedAgent(t)
	if path, err := a.saveTree(r, "gone", keptTree()); connect.CodeOf(err) != connect.CodeNotFound || path != "" {
		t.Fatalf("saving a tree for a deleted session gives %q and %v, want a refusal as not found", path, err)
	}
	for _, profile := range []string{"default", "work"} {
		if _, err := os.Lstat(filepath.Join(cfg.ProfileDir(profile), "spawn-trees")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a refused tree made the spawn-trees folder on %s: %v", profile, err)
		}
	}
}

// hooked declares no files beside the store. The first time it is asked for its layouts on the profile on, which a move to that profile
// asks while it holds the files still, it runs start
type hooked struct {
	on    string
	once  sync.Once
	start func()
}

func (*hooked) Stores() map[string]sessions.Store { return nil }

func (h *hooked) Leaves(cfg *config.Config) []sessions.Artifacts {
	if cfg.Profile() == h.on {
		h.once.Do(h.start)
	}
	return nil
}

// TestSaveTreeWaitsForMove checks, over a SQLite store, that a tree saved while the store moves its session to another profile waits for
// the move, from the commit until the folders followed the session, and then goes to the profile that has the session, beside the tree
// that the move carried there
func TestSaveTreeWaitsForMove(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	ctx := t.Context()
	a := &Agent{ctx: ctx, config: cfg, sessions: &host.Registry}
	// The run says default the whole time, the way a run says until the move that the store made reaches it
	r := &run{profile: "default"}
	var id string
	type saved struct {
		path string
		err  error
	}
	during := make(chan saved, 1)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	// The save starts during the move, after the commit and before the folders follow the session. The move goes on once the save waits
	// on the lock, or once the save is over when nothing holds it back, so the order is the same on every run
	host.Register(&hooked{on: "work", start: func() {
		over := make(chan struct{})
		go func() {
			defer close(over)
			path, err := a.saveTree(r, id, treeAt(5))
			during <- saved{path: path, err: err}
		}()
		for !waitsOnLock("sync.RWMutex.RLock", "(*Registry).Writing") {
			select {
			case <-over:
				return
			default:
			}
			runtime.Gosched()
		}
	}})
	host.Register(treeFolders{})
	t.Cleanup(func() { host.Close() })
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
	session, err := store.Create(ctx, &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	id = session.GetId()
	first, err := a.saveTree(r, id, treeAt(4))
	if err != nil {
		t.Fatal(err)
	}
	if folder, _ := a.treesDir("default", id); filepath.Dir(first) != folder {
		t.Fatalf("the tree saved on default went to %s, outside %s", first, folder)
	}
	if err := store.Move(ctx, id, "work"); err != nil {
		t.Fatal(err)
	}
	got := <-during
	if got.err != nil {
		t.Fatal(got.err)
	}
	folder, _ := a.treesDir("work", id)
	if filepath.Dir(got.path) != folder {
		t.Fatalf("the tree saved during the move went to %s, outside %s", got.path, folder)
	}
	want := []string{id + "/" + filepath.Base(first), id + "/" + filepath.Base(got.path), id + "/" + treesIndex}
	slices.Sort(want)
	if kept := keptFiles(t, treesRoot(cfg, "work")); !slices.Equal(kept, want) {
		t.Fatalf("the spawn trees on work are %v, want %v", kept, want)
	}
	if lines := indexLines(t, folder); lines != 2 {
		t.Fatalf("the index on work lists %d trees, want both", lines)
	}
	if kept := keptFiles(t, treesRoot(cfg, "default")); len(kept) != 0 {
		t.Fatalf("the profile that the session left keeps the spawn trees %v", kept)
	}
}
