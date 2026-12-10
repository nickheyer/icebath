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

// keptTree returns a finished spawn tree containing one subagent.
func keptTree() *agentv1.SpawnTree {
	return &agentv1.SpawnTree{Subagents: []*agentv1.Subagent{{Kind: "complete", Id: "child-1"}}}
}

// keptFiles returns all files below root, sorted and relative to root with forward slashes.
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

// TestTreesDir verifies session spawn-tree directory resolution and invalid ID rejection.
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
			t.Errorf("treesDir(%q) = %q, expected rejection", id, dir)
		}
	}
}

// TestTreeFoldersLayout verifies the artifact layout registered for deleting/pruning session spawn-tree folders.
func TestTreeFoldersLayout(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	a := &Agent{config: cfg}
	layouts := treeFolders{}.Leaves(cfg.In("work"))
	if len(layouts) != 1 {
		t.Fatalf("got %d spawn tree folder layouts, want 1", len(layouts))
	}
	layout := layouts[0]
	if root := filepath.Join(cfg.ProfileDir("work"), "spawn-trees"); layout.Dir != root || len(layout.Files) != 0 || len(layout.Runs) != 0 {
		t.Fatalf("layout = %+v, want folders only under %s", layout, root)
	}
	if got := (treeFolders{}).Stores(); len(got) != 0 {
		t.Fatalf("spawn tree folders declared unexpected stores %v", got)
	}
	for _, id := range []string{"20261208_120000_abcdef", "a..b", "", ".", "..", "../x", "a/b"} {
		var want []string
		if dir, ok := a.treesDir("work", id); ok {
			want = []string{dir}
		}
		if got := layout.Paths(id); !slices.Equal(got, want) {
			t.Errorf("layout.Paths(%q) = %v, want %v", id, got, want)
		}
	}
}

// TestDeletedRemovesTrees checks that session delete/prune removes its spawn trees while archives,
// other profiles, and other sessions remain intact, and invalid session IDs are rejected.
func TestDeletedRemovesTrees(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(treeFolders{})
	// Without a registered store, saveTree writes under the run's profile.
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
			t.Fatalf("tree for %s saved at %s, outside %s", id, path, folder)
		}
		want = append(want, "spawn-trees/"+id+"/"+filepath.Base(path), "spawn-trees/"+id+"/"+treesIndex)
	}
	for _, id := range []string{"../x", "a/b", "..", ".", ""} {
		if path, err := a.saveTree(r, id, keptTree()); connect.CodeOf(err) != connect.CodeInvalidArgument || path != "" {
			t.Errorf("saveTree(%q) = %q, %v; want InvalidArgument", id, path, err)
		}
	}
	profile := cfg.ProfileDir("work")
	slices.Sort(want)
	if got := keptFiles(t, profile); !slices.Equal(got, want) {
		t.Fatalf("saved trees = %v, want %v", got, want)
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
		t.Fatal("archive or delete in another profile removed s1 trees")
	}
	host.Deleted(ctx, settings, []string{"s1"}, "delete", "s1")
	folder, _ := a.treesDir("work", "s1")
	if _, err := os.Lstat(folder); !errors.Is(err, fs.ErrNotExist) || listed("s1") != 0 {
		t.Fatalf("delete of s1 left folder %s: %v", folder, err)
	}
	if listed("s2") != 1 {
		t.Fatal("delete of s1 removed s2 trees")
	}
	host.Deleted(ctx, settings, []string{"s2"}, "prune", "")
	if got := keptFiles(t, profile); len(got) != 0 || listed("s2") != 0 {
		t.Fatalf("prune of s2 left files %v", got)
	}
}

// placed is a mock store tracking session profiles across moves. looked runs once inside the next Get after reading the profile.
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

// move simulates a store profile move while synchronizing artifact transfers via host.Moving().
func (p *placed) move(host *sessions.Sessions, cfg *config.Config, id, profile string) {
	defer host.Moving()()
	p.mu.Lock()
	was := p.profiles[id]
	p.profiles[id] = profile
	p.mu.Unlock()
	host.Moved(cfg.In(was), cfg.In(profile), []string{id})
}

// placedAgent creates an agent, mock store, and run initially on the "default" profile before any store move updates the run.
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

// treeAt returns a spawn tree timestamped at minute so each tree uses a distinct file.
func treeAt(minute int) *agentv1.SpawnTree {
	tree := keptTree()
	tree.Finished = timestamppb.New(time.Date(2026, time.December, 8, 12, minute, 0, 0, time.UTC))
	return tree
}

// waitsOnLock reports whether any goroutine is blocked in state (e.g. "sync.RWMutex.Lock") inside frame (e.g. "(*Registry).Moving").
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

// indexLines returns the number of entries in the session's spawn-tree index file.
func indexLines(t *testing.T, folder string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(folder, treesIndex))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// TestSaveTreeFollowsMovedSession verifies that saveTree writes to the session's current store profile even if the run still holds the prior profile.
func TestSaveTreeFollowsMovedSession(t *testing.T) {
	a, r, host, store, cfg := placedAgent(t)
	first, err := a.saveTree(r, "s1", treeAt(1))
	if err != nil {
		t.Fatal(err)
	}
	if folder, _ := a.treesDir("default", "s1"); filepath.Dir(first) != folder {
		t.Fatalf("tree on default saved at %s, outside %s", first, folder)
	}
	store.move(host, cfg, "s1", "work")
	second, err := a.saveTree(r, "s1", treeAt(2))
	if err != nil {
		t.Fatal(err)
	}
	folder, _ := a.treesDir("work", "s1")
	if filepath.Dir(second) != folder {
		t.Fatalf("tree after move saved at %s, outside %s", second, folder)
	}
	want := []string{"s1/" + filepath.Base(first), "s1/" + filepath.Base(second), "s1/" + treesIndex}
	slices.Sort(want)
	if got := keptFiles(t, treesRoot(cfg, "work")); !slices.Equal(got, want) {
		t.Fatalf("spawn trees on work = %v, want %v", got, want)
	}
	if got := indexLines(t, folder); got != 2 {
		t.Fatalf("index on work has %d trees, want 2", got)
	}
	if got := keptFiles(t, treesRoot(cfg, "default")); len(got) != 0 {
		t.Fatalf("default profile still has spawn trees %v", got)
	}
	if trees, _ := a.treesOf(&run{profile: "work"}, "s1", false, 0); len(trees) != 2 {
		t.Fatalf("session listed %d trees on work, want 2", len(trees))
	}
}

// TestMoveWaitsForSaveTree verifies that an in-flight move waits for saveTree to finish before transferring artifacts to the target profile.
func TestMoveWaitsForSaveTree(t *testing.T) {
	a, r, host, store, cfg := placedAgent(t)
	moved := make(chan struct{})
	// Start the move during saveTree right after resolving the session profile, waiting for the lock for deterministic ordering.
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
		t.Fatal("saveTree did not query session store for profile")
	}
	<-moved
	if folder, _ := a.treesDir("default", "s2"); filepath.Dir(path) != folder {
		t.Fatalf("tree written to %s while session was on default", path)
	}
	want := []string{"s2/" + filepath.Base(path), "s2/" + treesIndex}
	slices.Sort(want)
	if got := keptFiles(t, treesRoot(cfg, "work")); !slices.Equal(got, want) {
		t.Fatalf("spawn trees on work = %v, want %v", got, want)
	}
	if got := keptFiles(t, treesRoot(cfg, "default")); len(got) != 0 {
		t.Fatalf("default profile still has %v after move", got)
	}
}

// TestSaveTreeRefusesDeletedSession verifies that saveTree returns CodeNotFound for deleted sessions without creating directories.
func TestSaveTreeRefusesDeletedSession(t *testing.T) {
	a, r, _, _, cfg := placedAgent(t)
	if path, err := a.saveTree(r, "gone", keptTree()); connect.CodeOf(err) != connect.CodeNotFound || path != "" {
		t.Fatalf("saveTree(deleted) = %q, %v; want CodeNotFound", path, err)
	}
	for _, profile := range []string{"default", "work"} {
		if _, err := os.Lstat(filepath.Join(cfg.ProfileDir(profile), "spawn-trees")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("rejected saveTree created spawn-trees dir on %s: %v", profile, err)
		}
	}
}

// hooked is a no-op Sessions artifact provider that invokes start once when queried for profile on during a move.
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

// TestSaveTreeWaitsForMove verifies over SQLite that a saveTree called mid-move waits for artifact transfer to complete before writing to the target profile.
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
	// Keep run.profile stale ("default") to verify store lookup determines the final target profile.
	r := &run{profile: "default"}
	var id string
	type saved struct {
		path string
		err  error
	}
	during := make(chan saved, 1)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	// Start saveTree mid-move and wait for it to block on the registry lock before letting the move proceed.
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
		t.Fatalf("initial tree saved at %s, outside %s", first, folder)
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
		t.Fatalf("mid-move tree saved at %s, outside %s", got.path, folder)
	}
	want := []string{id + "/" + filepath.Base(first), id + "/" + filepath.Base(got.path), id + "/" + treesIndex}
	slices.Sort(want)
	if kept := keptFiles(t, treesRoot(cfg, "work")); !slices.Equal(kept, want) {
		t.Fatalf("spawn trees on work = %v, want %v", kept, want)
	}
	if lines := indexLines(t, folder); lines != 2 {
		t.Fatalf("index on work has %d trees, want 2", lines)
	}
	if kept := keptFiles(t, treesRoot(cfg, "default")); len(kept) != 0 {
		t.Fatalf("default profile still has spawn trees %v", kept)
	}
}
