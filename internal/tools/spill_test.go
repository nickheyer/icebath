package tools

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// spillStore is an in-memory Archives mock with optional synchronization hooks for concurrency tests.
type spillStore struct {
	mu         sync.Mutex
	referenced map[string]bool
	retired    map[string]string
	// Simulated errors for SpillReferences and RetiredSpill.
	unreadable, lost error
	// Keys passed to ForgetSpill in call order.
	forgotten []string
	// Call counters for RetiredSpill and SpillReferences.
	retiredReads, referenceReads int
	reads                        chan struct{}
	hold                         chan struct{}
}

func (s *spillStore) SpillReferences(ctx context.Context) (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.referenceReads++
	if s.unreadable != nil {
		return nil, s.unreadable
	}
	return maps.Clone(s.referenced), nil
}

func (s *spillStore) RetiredSpill(ctx context.Context) (map[string]string, error) {
	s.mu.Lock()
	s.retiredReads++
	reads, hold := s.reads, s.hold
	s.hold = nil
	s.mu.Unlock()
	if reads != nil {
		reads <- struct{}{}
	}
	if hold != nil {
		<-hold
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lost != nil {
		return nil, s.lost
	}
	return maps.Clone(s.retired), nil
}

func (s *spillStore) ForgetSpill(ctx context.Context, keys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		delete(s.retired, key)
	}
	s.forgotten = append(s.forgotten, keys...)
	return nil
}

// spillSettings creates a Config pointing to a temporary directory for the default profile.
func spillSettings(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	return config.New(dir).In("default")
}

// spillPath returns the full path of a spillover file inside profile's SpillDir.
func spillPath(cfg *config.Config, profile, name string) string {
	return filepath.Join(cfg.ProfileDir(profile), filepath.FromSlash(SpillDir), name)
}

// spillWrite creates a spillover file with timestamp at.
func spillWrite(t *testing.T, cfg *config.Config, profile, name string, at time.Time) {
	t.Helper()
	path := spillPath(cfg, profile, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// spillThere reports whether name exists inside profile's SpillDir.
func spillThere(cfg *config.Config, profile, name string) bool {
	_, err := os.Lstat(spillPath(cfg, profile, name))
	return err == nil
}

// TestSpillNamesReadEveryPointerForm verifies SpillNames parsing across POSIX, home-relative, Windows,
// JSON-escaped, and wrapper-block paths while ignoring non-spillover paths and traversal entries.
func TestSpillNamesReadEveryPointerForm(t *testing.T) {
	saved := spillFile("call 7/x")
	block := spilledBlock("start", true, 20000, "/home/u/.icebath/profiles/default/cache/spillover/"+saved)
	got := SpillNames(
		"Saved to /home/u/.icebath/profiles/default/cache/spillover/out-1.txt",
		"see ~/.icebath/profiles/default/cache/spillover/out-2.txt",
		`full text in C:\Users\u\.icebath\cache\spillover\out-3.txt`,
		`{"text": "C:\\Users\\u\\cache\\spillover\\out-4.txt"}`,
		"/tmp/icebath-results/sandbox.txt, cache/terminal-output/out-9.log and the word spillover alone",
		"spillover/a.txt then spillover/b.log.",
		"spillover/a.txt again, with spillover/.. and spillover/. ignored",
		"/home/agent/cache/spillover/inside.txt",
		block,
	)
	want := []string{"out-1.txt", "out-2.txt", "out-3.txt", "out-4.txt", "a.txt", "b.log.", "inside.txt", saved}
	if !slices.Equal(got, want) {
		t.Fatalf("SpillNames() = %v, want %v", got, want)
	}
	if got := SpillNames("", "nothing here"); len(got) != 0 {
		t.Fatalf("SpillNames() without pointers = %v", got)
	}
}

// TestCollectSpillRemovesWhatNoMessageNames verifies CollectSpill deletes unreferenced retired spillover files
// across profiles while preserving referenced files, directories, non-profile folders, and store errors.
func TestCollectSpillRemovesWhatNoMessageNames(t *testing.T) {
	cfg := spillSettings(t)
	ctx := t.Context()
	old := time.Now().Add(-time.Hour)
	files := []struct{ profile, name string }{{"default", "gone.txt"}, {"default", "kept.txt"}, {"work", "moved.txt"}, {"work", "kept.txt"}}
	for _, file := range files {
		spillWrite(t, cfg, file.profile, file.name, old)
	}
	if err := os.MkdirAll(spillPath(cfg, "default", "folder.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Non-profile sibling directories and files outside SpillDir must remain untouched.
	stranger := filepath.Join(filepath.Dir(cfg.ProfileDir("default")), "Not A Profile", filepath.FromSlash(SpillDir), "gone.txt")
	outside := filepath.Join(cfg.ProfileDir("default"), "cache", "keep-me")
	for _, path := range []string{stranger, outside} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	retired := map[string]string{"cache/spillover/gone.txt": "gone.txt", "cache/spillover/kept.txt": "kept.txt",
		"cache/spillover/moved.txt": "moved.txt", "cache/spillover/absent.txt": "absent.txt", "cache/spillover/folder.d": "folder.d",
		"cache/spillover/odd": "", "cache/spillover/climb": "../keep-me", "cache/spillover/up": "..", "cache/spillover/KEPT.TXT": "KEPT.TXT"}
	store := &spillStore{retired: maps.Clone(retired), referenced: map[string]bool{"kept.txt": true}, unreadable: errors.New("unreadable")}
	every := func(what string) {
		t.Helper()
		for _, file := range files {
			if !spillThere(cfg, file.profile, file.name) {
				t.Fatalf("%s: %s/%s unexpectedly deleted", what, file.profile, file.name)
			}
		}
		if !maps.Equal(store.retired, retired) || len(store.forgotten) != 0 {
			t.Fatalf("%s: retired=%v forgotten=%v, want untouched", what, store.retired, store.forgotten)
		}
	}

	CollectSpill(ctx, cfg, store)
	every("unreadable references")
	store.unreadable, store.lost = nil, errors.New("lost")
	CollectSpill(ctx, cfg, store)
	every("unreadable retired list")
	if store.referenceReads != 1 {
		t.Fatalf("referenceReads = %d, want 1", store.referenceReads)
	}

	store.lost = nil
	CollectSpill(ctx, cfg, store)
	for _, file := range []struct {
		profile, name string
		there         bool
	}{
		{"default", "gone.txt", false}, {"work", "moved.txt", false}, {"default", "kept.txt", true}, {"work", "kept.txt", true},
		{"default", "folder.d", true},
	} {
		if spillThere(cfg, file.profile, file.name) != file.there {
			t.Fatalf("%s/%s exists = %v, want %v", file.profile, file.name, !file.there, file.there)
		}
	}
	for _, path := range []string{stranger, outside} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("CollectSpill removed external file %s: %v", path, err)
		}
	}
	if len(store.retired) != 0 || !slices.Equal(store.forgotten, slices.Sorted(maps.Keys(retired))) {
		t.Fatalf("retired=%v forgotten=%v, want all keys forgotten in order", store.retired, store.forgotten)
	}

	reads := store.referenceReads
	CollectSpill(ctx, cfg, store)
	if store.referenceReads != reads {
		t.Fatal("CollectSpill read references despite empty retired map")
	}
}

// TestCollectSpillFindsTheProfiles verifies CollectSpill aborts without an active profile and forgets entries
// when the profiles directory does not exist yet.
func TestCollectSpillFindsTheProfiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	store := &spillStore{retired: map[string]string{"cache/spillover/x.txt": "x.txt"}}
	CollectSpill(t.Context(), config.New(dir), store)
	if len(store.retired) != 1 || store.referenceReads != 0 {
		t.Fatalf("without profile: retired=%v referenceReads=%d", store.retired, store.referenceReads)
	}
	CollectSpill(t.Context(), config.New(dir).In("default"), store)
	if len(store.retired) != 0 || !slices.Equal(store.forgotten, []string{"cache/spillover/x.txt"}) {
		t.Fatalf("without profiles dir: retired=%v forgotten=%v", store.retired, store.forgotten)
	}
}

// TestCollectorRunsOneCollectionAtATime verifies Collector serializes passes, coalesces queued triggers,
// and stops after Close or context cancellation.
func TestCollectorRunsOneCollectionAtATime(t *testing.T) {
	cfg := spillSettings(t)
	hold := make(chan struct{})
	store := &spillStore{reads: make(chan struct{}, 4), hold: hold}
	var collector Collector
	ctx := t.Context()
	collector.Collect(ctx, cfg, store)
	<-store.reads
	collector.Collect(ctx, cfg, store)
	collector.Collect(ctx, cfg, store)
	close(hold)
	<-store.reads
	if err := collector.Close(); err != nil {
		t.Fatal(err)
	}
	collector.Collect(ctx, cfg, store)
	if err := collector.Close(); err != nil {
		t.Fatal(err)
	}
	if store.retiredReads != 2 {
		t.Fatalf("retiredReads = %d, want 2", store.retiredReads)
	}

	ended, cancel := context.WithCancel(ctx)
	cancel()
	var late Collector
	late.Collect(ended, cfg, store)
	if err := late.Close(); err != nil {
		t.Fatal(err)
	}
	if store.retiredReads != 2 {
		t.Fatalf("canceled collector triggered %d reads, want 2", store.retiredReads)
	}
}

// TestSweepRemovesOldResultsNoMessageNames verifies Sweep deletes expired unreferenced regular files
// while preserving referenced (case-insensitive), recent, and directory entries.
func TestSweepRemovesOldResultsNoMessageNames(t *testing.T) {
	cfg := spillSettings(t)
	ctx := t.Context()
	store := &spillStore{unreadable: errors.New("unreadable"), referenced: map[string]bool{"named.txt": true, "other.txt": true}}
	if n := Sweep(ctx, cfg, 0, store); n != 0 || store.referenceReads != 0 {
		t.Fatalf("missing dir: removed=%d referenceReads=%d", n, store.referenceReads)
	}
	old, young := time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour)
	spillWrite(t, cfg, "default", "young.txt", young)
	if n := Sweep(ctx, cfg, 0, store); n != 0 || store.referenceReads != 0 {
		t.Fatalf("no expired files: removed=%d referenceReads=%d", n, store.referenceReads)
	}
	spillWrite(t, cfg, "default", "old.txt", old)
	spillWrite(t, cfg, "default", "named.txt", old)
	spillWrite(t, cfg, "default", "Other.txt", old)
	if err := os.MkdirAll(spillPath(cfg, "default", "folder.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(spillPath(cfg, "default", "folder.d"), old, old); err != nil {
		t.Fatal(err)
	}
	if n := Sweep(ctx, cfg, 72*time.Hour, store); n != 0 || store.referenceReads != 0 {
		t.Fatalf("longer retention: removed=%d referenceReads=%d", n, store.referenceReads)
	}
	if n := Sweep(ctx, cfg, 0, store); n != 0 || !spillThere(cfg, "default", "old.txt") {
		t.Fatalf("unreadable references: removed=%d", n)
	}
	store.unreadable = nil
	if n := Sweep(ctx, cfg, time.Hour, store); n != 1 {
		t.Fatalf("Sweep() = %d, want 1", n)
	}
	for name, there := range map[string]bool{"old.txt": false, "named.txt": true, "Other.txt": true, "young.txt": true, "folder.d": true} {
		if spillThere(cfg, "default", name) != there {
			t.Fatalf("%s exists = %v, want %v", name, !there, there)
		}
	}
	if store.referenceReads != 2 {
		t.Fatalf("referenceReads = %d, want 2", store.referenceReads)
	}
}

// TestSpillWritesUnderTheNameItsBlockGives verifies that Spill writes to a path extractable by SpillNames.
func TestSpillWritesUnderTheNameItsBlockGives(t *testing.T) {
	cfg := spillSettings(t)
	content := strings.Repeat("line of output\n", 200)
	block := Spill(&Env{Config: cfg}, content, "terminal", "call:42/x", 100, 50)
	path, _, _, ok := Saved(block)
	if !ok {
		t.Fatalf("Spill() returned inline block: %q", block)
	}
	names := SpillNames(block)
	if len(names) != 1 || filepath.Join(filepath.Dir(path), names[0]) != path || !spillThere(cfg, "default", names[0]) {
		t.Fatalf("SpillNames() = %v, want basename of %s", names, path)
	}
}
