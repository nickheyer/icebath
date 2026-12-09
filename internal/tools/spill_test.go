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

	"github.com/nickheyer/icebath/v2/internal/config"
)

// spillStore is a session store of the three verbs of the collection over maps. reads, when set, hears of every read of the candidates,
// and hold, when set, keeps the first read of them waiting until it is closed
type spillStore struct {
	mu         sync.Mutex
	referenced map[string]bool
	retired    map[string]string
	// unreadable fails the reads of the names the messages point at, and lost the reads of the candidates
	unreadable, lost error
	// forgotten has the keys that ForgetSpill took, in order
	forgotten []string
	// retiredReads and referenceReads count the reads of the candidates and of the names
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

// spillSettings returns the settings of the default profile in a new settings folder
func spillSettings(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	return config.New(dir).In("default")
}

// spillPath returns the path of the saved result with the name in the folder of saved results of the profile
func spillPath(cfg *config.Config, profile, name string) string {
	return filepath.Join(cfg.ProfileDir(profile), filepath.FromSlash(SpillDir), name)
}

// spillWrite writes a saved result with the name in the folder of saved results of the profile, last changed at the time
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

// spillThere reports whether the profile's folder of saved results holds something under the name
func spillThere(cfg *config.Config, profile, name string) bool {
	_, err := os.Lstat(spillPath(cfg, profile, name))
	return err == nil
}

// The names are read from every form a pointer at a saved result takes: a host path, a path under the home folder, a Windows path as it is
// and escaped inside JSON text, a sandbox's view of the folder and the block that stands in for a saved result, two names in one text with
// the full stop the name rule keeps, each name once in the order it first appears. A pointer at a sandbox's own folder or at a command's
// output, the bare folder word and a name that would step out of the folder name nothing (upstream session_rules/media.py
// retirement_candidates_in_text and the pointer forms of test_spillover_retirement_contract.py)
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
		"spillover/a.txt again, spillover/.. and spillover/. name no other file",
		"/home/agent/cache/spillover/inside.txt",
		block,
	)
	want := []string{"out-1.txt", "out-2.txt", "out-3.txt", "out-4.txt", "a.txt", "b.log.", "inside.txt", saved}
	if !slices.Equal(got, want) {
		t.Fatalf("SpillNames() = %v, want %v", got, want)
	}
	if got := SpillNames("", "nothing here"); len(got) != 0 {
		t.Fatalf("SpillNames() of texts without a pointer = %v", got)
	}
}

// A collection removes the saved results that removed sessions pointed at and no message names, from the folder of every profile, such
// as the folder a session wrote to before it moved to another profile, and forgets their candidates. A result a message still names, in
// any letter case, stays in every folder and its candidate is forgotten, and so is a candidate that names nothing to remove: a result
// gone already, something there that is not a file, and a name no saved result can have, which removes nothing outside the folders. While
// the names the messages point at or the candidates can't be read every file and candidate stays, and a collection with no candidate
// reads no name (upstream test_session_retention.py test_collect_retired_spillover_unlinks_unreferenced_archives)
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
	// A folder that is no profile, beside the profiles, is never looked in, and a file beside the folder of saved results is never one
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
				t.Fatalf("%s: %s of %s is gone", what, file.name, file.profile)
			}
		}
		if !maps.Equal(store.retired, retired) || len(store.forgotten) != 0 {
			t.Fatalf("%s: the candidates are %v and %v went, want every one kept", what, store.retired, store.forgotten)
		}
	}

	CollectSpill(ctx, cfg, store)
	every("names that can't be read")
	store.unreadable, store.lost = nil, errors.New("lost")
	CollectSpill(ctx, cfg, store)
	every("candidates that can't be read")
	if store.referenceReads != 1 {
		t.Fatalf("the collections read the names %d times, want once", store.referenceReads)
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
			t.Fatalf("after the collection %s of %s is there: %v, want %v", file.name, file.profile, !file.there, file.there)
		}
	}
	for _, path := range []string{stranger, outside} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("the collection removed %s, which is in no folder of saved results: %v", path, err)
		}
	}
	if len(store.retired) != 0 || !slices.Equal(store.forgotten, slices.Sorted(maps.Keys(retired))) {
		t.Fatalf("the collection left %v and forgot %v, want every candidate forgotten in key order", store.retired, store.forgotten)
	}

	reads := store.referenceReads
	CollectSpill(ctx, cfg, store)
	if store.referenceReads != reads {
		t.Fatal("a collection with no candidate read the names the messages point at")
	}
}

// Without a profile to find the folders of the profiles from, every candidate stays, and with no folder of profiles there is no file
// to remove, so every candidate is forgotten
func TestCollectSpillFindsTheProfiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	store := &spillStore{retired: map[string]string{"cache/spillover/x.txt": "x.txt"}}
	CollectSpill(t.Context(), config.New(dir), store)
	if len(store.retired) != 1 || store.referenceReads != 0 {
		t.Fatalf("a collection without a profile left %v after %d reads of the names", store.retired, store.referenceReads)
	}
	CollectSpill(t.Context(), config.New(dir).In("default"), store)
	if len(store.retired) != 0 || !slices.Equal(store.forgotten, []string{"cache/spillover/x.txt"}) {
		t.Fatalf("a collection without the folder of profiles left %v and forgot %v", store.retired, store.forgotten)
	}
}

// A collector runs one collection at a time: the removals that commit while one runs ask for one more run after it, however many they
// are, and after Close, or once its context ended, a removal starts none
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
		t.Fatalf("the collector read the candidates %d times, want 2", store.retiredReads)
	}

	ended, cancel := context.WithCancel(ctx)
	cancel()
	var late Collector
	late.Collect(ended, cfg, store)
	if err := late.Close(); err != nil {
		t.Fatal(err)
	}
	if store.retiredReads != 2 {
		t.Fatalf("a collector whose context ended read the candidates, %d reads", store.retiredReads)
	}
}

// The sweep removes the profile's saved results older than a day, or than the retention when it is longer, that no message names, and
// keeps a result a message names in any letter case, a younger one and anything there that is not a file. The names are read once and
// only when a result is old enough, and while they can't be read every result stays (upstream tools/results.py cleanup_spillover_cache)
func TestSweepRemovesOldResultsNoMessageNames(t *testing.T) {
	cfg := spillSettings(t)
	ctx := t.Context()
	store := &spillStore{unreadable: errors.New("unreadable"), referenced: map[string]bool{"named.txt": true, "other.txt": true}}
	if n := Sweep(ctx, cfg, 0, store); n != 0 || store.referenceReads != 0 {
		t.Fatalf("a sweep of a missing folder removed %d and read the names %d times", n, store.referenceReads)
	}
	old, young := time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour)
	spillWrite(t, cfg, "default", "young.txt", young)
	if n := Sweep(ctx, cfg, 0, store); n != 0 || store.referenceReads != 0 {
		t.Fatalf("a sweep with no old result removed %d and read the names %d times", n, store.referenceReads)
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
		t.Fatalf("a sweep under a longer retention removed %d and read the names %d times", n, store.referenceReads)
	}
	if n := Sweep(ctx, cfg, 0, store); n != 0 || !spillThere(cfg, "default", "old.txt") {
		t.Fatalf("a sweep whose names can't be read removed %d", n)
	}
	store.unreadable = nil
	if n := Sweep(ctx, cfg, time.Hour, store); n != 1 {
		t.Fatalf("Sweep() removed %d, want 1", n)
	}
	for name, there := range map[string]bool{"old.txt": false, "named.txt": true, "Other.txt": true, "young.txt": true, "folder.d": true} {
		if spillThere(cfg, "default", name) != there {
			t.Fatalf("after the sweep %s is there: %v, want %v", name, !there, there)
		}
	}
	if store.referenceReads != 2 {
		t.Fatalf("the sweeps read the names %d times, want 2", store.referenceReads)
	}
}

// A saved result is written under the name SpillNames reads back from the block that stands in for it, so the sweep and the collection
// find the file that a message names
func TestSpillWritesUnderTheNameItsBlockGives(t *testing.T) {
	cfg := spillSettings(t)
	content := strings.Repeat("line of output\n", 200)
	block := Spill(&Env{Config: cfg}, content, "terminal", "call:42/x", 100, 50)
	path, _, _, ok := Saved(block)
	if !ok {
		t.Fatalf("Spill() kept the result in full: %q", block)
	}
	names := SpillNames(block)
	if len(names) != 1 || filepath.Join(filepath.Dir(path), names[0]) != path || !spillThere(cfg, "default", names[0]) {
		t.Fatalf("SpillNames() of the block = %v, want the name of %s", names, path)
	}
}
