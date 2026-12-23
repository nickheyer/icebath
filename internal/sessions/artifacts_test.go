package sessions

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// layout returns the standard session file layout (transcripts, snapshot, and request dumps).
func layout(dir string) Artifacts {
	return Artifacts{Dir: dir, Files: []Filename{{After: ".json"}, {After: ".jsonl"}, {Before: "session_", After: ".json"}},
		Runs: []Filename{{Before: "request_dump_", After: ".json"}}}
}

// seed writes marker files into dir using each filename as its contents.
func seed(t *testing.T, dir string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// remaining returns sorted entry names in dir.
func remaining(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

// bases returns filepath.Base for each path.
func bases(paths []string) []string {
	var names []string
	for _, path := range paths {
		names = append(names, filepath.Base(path))
	}
	return names
}

// TestArtifactsMatchIDsLiterally verifies glob metacharacters in session IDs match literally.
func TestArtifactsMatchIDsLiterally(t *testing.T) {
	run := Filename{Before: "request_dump_", After: ".json"}
	for _, id := range []string{"plain", "a[bc]", "a*", "a?"} {
		ids := map[string]bool{id: true}
		if !run.has("request_dump_"+id+"_1.json", ids) {
			t.Fatalf("%q did not match its dump", id)
		}
		for _, neighbor := range []string{"request_dump_ab_1.json", "request_dump_ac_1.json", id + ".keep", "request_dump_" + id + ".json"} {
			if run.has(neighbor, ids) {
				t.Fatalf("%s falsely matched ID %q", neighbor, id)
			}
		}
	}
	// Windows disallows * and ? in filenames.
	ids := []string{"plain", "a[bc]"}
	if runtime.GOOS != "windows" {
		ids = append(ids, "a*", "a?")
	}
	for _, id := range ids {
		dir := t.TempDir()
		owned := []string{id + ".json", id + ".jsonl", "session_" + id + ".json", "request_dump_" + id + "_1.json"}
		neighbors := []string{"request_dump_ab_1.json", "request_dump_ac_1.json", id + ".keep"}
		seed(t, dir, append(owned, neighbors...)...)
		layout(dir).Remove([]string{id})
		slices.Sort(neighbors)
		if got := remaining(t, dir); !slices.Equal(got, neighbors) {
			t.Fatalf("Remove(%q) left %v, want %v", id, got, neighbors)
		}
	}
}

// TestArtifactsPaths verifies Paths order, missing directories, and Remove cleanup.
func TestArtifactsPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	seed(t, dir, "s1.json", "s1.jsonl", "request_dump_s1_1.json", "s1-decoy.json")
	files := layout(dir)
	want := []string{"s1.json", "s1.jsonl", "session_s1.json", "request_dump_s1_1.json"}
	if got := bases(files.Paths("s1")); !slices.Equal(got, want) {
		t.Fatalf("Paths(s1) = %v, want %v", got, want)
	}
	for _, path := range files.Paths("s1") {
		if filepath.Dir(path) != dir {
			t.Fatalf("path %s escapes %s", path, dir)
		}
	}
	want = []string{"nothing.json", "nothing.jsonl", "session_nothing.json"}
	if got := bases(files.Paths("nothing")); !slices.Equal(got, want) {
		t.Fatalf("Paths(nothing) = %v, want %v", got, want)
	}
	if got := files.Paths(""); got != nil {
		t.Fatalf("Paths(\"\") = %v, want nil", got)
	}
	files.Remove([]string{"s1", "nothing", "s1", ""})
	if got := remaining(t, dir); !slices.Equal(got, []string{"s1-decoy.json"}) {
		t.Fatalf("Remove left %v, want [s1-decoy.json]", got)
	}
	missing := layout(filepath.Join(dir, "missing"))
	missing.Remove([]string{"s1"})
	if _, err := os.Stat(missing.Dir); !os.IsNotExist(err) {
		t.Fatalf("Remove on missing dir created it or failed stat: %v", err)
	}
	if got := bases(missing.Paths("s1")); !slices.Equal(got, []string{"s1.json", "s1.jsonl", "session_s1.json"}) {
		t.Fatalf("Paths in missing dir = %v", got)
	}
	files.Remove(nil)
}

// TestArtifactsUnderscoreIDs verifies run matching for IDs containing underscores.
func TestArtifactsUnderscoreIDs(t *testing.T) {
	run := Filename{Before: "request_dump_", After: ".json"}
	for _, tc := range []struct {
		name, id string
		owned    bool
	}{
		{"request_dump_a_b_1.json", "a", true},
		{"request_dump_a_b_1.json", "a_b", true},
		{"request_dump_a_b_1.json", "b", false},
		{"request_dump_a_b_1.json", "a_b_1", false},
		{"request_dump_a_.json", "a", true},
		{"request_dump_a.json", "a", false},
		{"request_dump_.json", "", false},
		{"other_a_1.json", "a", false},
		{"request_dump_a_1.jsonl", "a", false},
	} {
		if got := run.has(tc.name, map[string]bool{tc.id: true}); got != tc.owned {
			t.Fatalf("has(%s, %q) = %v, want %v", tc.name, tc.id, got, tc.owned)
		}
	}
	dir := t.TempDir()
	seed(t, dir, "request_dump_a_b_1.json", "request_dump_a_2.json", "request_dump_b_1.json")
	layout(dir).Remove([]string{"a_b"})
	if got := remaining(t, dir); !slices.Equal(got, []string{"request_dump_a_2.json", "request_dump_b_1.json"}) {
		t.Fatalf("Remove(a_b) left %v", got)
	}
	layout(dir).Remove([]string{"a"})
	if got := remaining(t, dir); !slices.Equal(got, []string{"request_dump_b_1.json"}) {
		t.Fatalf("Remove(a) left %v", got)
	}
}

// TestArtifactsRemoveManyIDs verifies batch removal with underscored IDs and timestamps.
func TestArtifactsRemoveManyIDs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	var removed, stays, want []string
	for i := range 40 {
		removed = append(removed, "cron_job"+strconv.Itoa(i)+"_20261130_0800")
		stays = append(stays, "cron_job"+strconv.Itoa(i)+"_20261130_0900")
	}
	for _, id := range slices.Concat(removed, stays) {
		seed(t, dir, id+".jsonl", "request_dump_"+id+"_20261130_080001_000001.json")
	}
	for _, id := range stays {
		want = append(want, id+".jsonl", "request_dump_"+id+"_20261130_080001_000001.json")
	}
	slices.Sort(want)
	layout(dir).Remove(removed)
	if got := remaining(t, dir); !slices.Equal(got, want) {
		t.Fatalf("removing 40 sessions left %d entries, want %d: %v", len(got), len(want), got)
	}
}

// TestArtifactsKeepFoldersWithFileNames verifies Remove and MoveTo ignore directories matching file templates and preserve symlink targets.
func TestArtifactsKeepFoldersWithFileNames(t *testing.T) {
	root := t.TempDir()
	dir, other := filepath.Join(root, "sessions"), filepath.Join(root, "moved")
	outside := filepath.Join(root, "outside")
	seed(t, outside, "kept.json")
	seed(t, dir, "s1.json", "request_dump_s1_1.json", "s3.json", "request_dump_s3_1.json")
	for _, name := range []string{"s1.jsonl", "request_dump_s1_2.json", "s3.jsonl", "request_dump_s3_2.json"} {
		seed(t, filepath.Join(dir, name))
	}
	seed(t, filepath.Join(dir, "session_s2.json"), "inside.json")
	linkTo(t, outside, filepath.Join(dir, "session_s1.json"))
	layout(dir).Remove([]string{"s1", "s2"})
	want := []string{"request_dump_s1_2.json", "request_dump_s3_1.json", "request_dump_s3_2.json", "s1.jsonl", "s3.json", "s3.jsonl",
		"session_s2.json"}
	if got := remaining(t, dir); !slices.Equal(got, want) {
		t.Fatalf("Remove(s1, s2) left %v, want %v", got, want)
	}
	if got := remaining(t, filepath.Join(dir, "session_s2.json")); !slices.Equal(got, []string{"inside.json"}) {
		t.Fatalf("directory matching file template lost contents: %v", got)
	}
	if got := remaining(t, outside); !slices.Equal(got, []string{"kept.json"}) {
		t.Fatalf("symlink target directory modified: %v", got)
	}
	layout(dir).MoveTo(other, []string{"s3"})
	if got := remaining(t, other); !slices.Equal(got, []string{"request_dump_s3_1.json", "s3.json"}) {
		t.Fatalf("MoveTo(s3) moved %v, want only regular files", got)
	}
	want = []string{"request_dump_s1_2.json", "request_dump_s3_2.json", "s1.jsonl", "s3.jsonl", "session_s2.json"}
	if got := remaining(t, dir); !slices.Equal(got, want) {
		t.Fatalf("MoveTo(s3) left %v, want %v", got, want)
	}
}

// TestArtifactsStayInFolder verifies path-traversal IDs cannot escape Dir.
func TestArtifactsStayInFolder(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "inner")
	seed(t, root, "x.json", "x.jsonl")
	seed(t, filepath.Join(dir, "sub"), "y.json")
	files := layout(dir)
	for _, id := range []string{"../x", "..", "sub/y", ".", "../inner/sub/y"} {
		for _, path := range files.Paths(id) {
			if filepath.Dir(path) != dir {
				t.Fatalf("Paths(%q) returned %s outside %s", id, path, dir)
			}
		}
		files.Remove([]string{id})
	}
	if got := remaining(t, root); !slices.Equal(got, []string{"inner", "x.json", "x.jsonl"}) {
		t.Fatalf("files outside Dir were removed: %v", got)
	}
	if got := remaining(t, filepath.Join(dir, "sub")); !slices.Equal(got, []string{"y.json"}) {
		t.Fatalf("files in subdirectory were removed: %v", got)
	}
}

// noLinkRight is Windows ERROR_PRIVILEGE_NOT_HELD for symlink creation.
const noLinkRight = syscall.Errno(1314)

// linkTo creates a symlink at name pointing to target, skipping only on Windows privilege errors.
func linkTo(t *testing.T, target, name string) bool {
	t.Helper()
	err := os.Symlink(target, name)
	switch {
	case err == nil:
		return true
	case runtime.GOOS == "windows" && errors.Is(err, noLinkRight):
		t.Logf("Windows skipped symlink %s (missing symlink privilege): %v", name, err)
		return false
	}
	t.Fatalf("Symlink(%s, %s) failed: %v", target, name, err)
	return false
}

// TestArtifactsFolders verifies recursive deletion of session directories while preserving neighbors and parent entries.
func TestArtifactsFolders(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "trees")
	seed(t, filepath.Join(dir, "s1"), "20261208T120000.json", "_index.jsonl")
	seed(t, filepath.Join(dir, "s1", "deep"), "kept.json")
	seed(t, filepath.Join(dir, "s2"), "20261208T120000.json")
	seed(t, filepath.Join(dir, "s1.d"), "other.json")
	seed(t, dir, "s1.json")
	seed(t, filepath.Join(root, "s2"), "outside.json")
	trees := Artifacts{Dir: dir, Folders: []Filename{{}}}
	if got := trees.Paths("s1"); !slices.Equal(got, []string{filepath.Join(dir, "s1")}) {
		t.Fatalf("Paths(s1) = %v", got)
	}
	if got := trees.Paths("absent"); !slices.Equal(got, []string{filepath.Join(dir, "absent")}) {
		t.Fatalf("Paths(absent) = %v", got)
	}
	separator := string(filepath.Separator)
	hostile := []string{"../s2", "..", ".", "", "s1/deep", "/s1", ".." + separator + "s2", "s1" + separator + "deep"}
	for _, id := range hostile {
		if got := trees.Paths(id); len(got) != 0 {
			t.Fatalf("Paths(%q) = %v, want empty", id, got)
		}
	}
	trees.Remove(append([]string{"s1", "absent"}, hostile...))
	if got := remaining(t, dir); !slices.Equal(got, []string{"s1.d", "s1.json", "s2"}) {
		t.Fatalf("Remove(s1) left %v", got)
	}
	if got := remaining(t, filepath.Join(dir, "s2")); !slices.Equal(got, []string{"20261208T120000.json"}) {
		t.Fatalf("Remove(s1) modified s2: %v", got)
	}
	if got := remaining(t, root); !slices.Equal(got, []string{"s2", "trees"}) {
		t.Fatalf("Remove(s1) modified parent dir: %v", got)
	}
	if got := remaining(t, filepath.Join(root, "s2")); !slices.Equal(got, []string{"outside.json"}) {
		t.Fatalf("outside s2 modified: %v", got)
	}
	trees.Remove([]string{"s2"})
	if got := remaining(t, dir); !slices.Equal(got, []string{"s1.d", "s1.json"}) {
		t.Fatalf("Remove(s2) left %v", got)
	}
	missing := Artifacts{Dir: filepath.Join(root, "missing"), Folders: []Filename{{}}}
	missing.Remove([]string{"s1"})
	if _, err := os.Stat(missing.Dir); !os.IsNotExist(err) {
		t.Fatalf("Remove on missing dir created it or failed stat: %v", err)
	}
}

// TestArtifactsFolderOrder verifies Paths ordering: fixed files, folders, then run files.
func TestArtifactsFolderOrder(t *testing.T) {
	dir := t.TempDir()
	seed(t, filepath.Join(dir, "trees-s3"), "a.json")
	seed(t, filepath.Join(dir, "s3"), "b.json")
	seed(t, dir, "s3.json", "dump_s3_1.json", "dump_s4_1.json")
	mixed := Artifacts{Dir: dir, Files: []Filename{{After: ".json"}}, Folders: []Filename{{Before: "trees-"}, {}},
		Runs: []Filename{{Before: "dump_", After: ".json"}}}
	want := []string{"s3.json", "trees-s3", "s3", "dump_s3_1.json"}
	if got := bases(mixed.Paths("s3")); !slices.Equal(got, want) {
		t.Fatalf("Paths(s3) = %v, want %v", got, want)
	}
	mixed.Remove([]string{"s3"})
	if got := remaining(t, dir); !slices.Equal(got, []string{"dump_s4_1.json"}) {
		t.Fatalf("Remove(s3) left %v", got)
	}
}

// TestArtifactsFolderLinks verifies symlinked session directories and nested symlinks are unlinked without touching targets.
func TestArtifactsFolderLinks(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "trees")
	outside := filepath.Join(root, "outside")
	seed(t, filepath.Join(outside, "inner"), "kept.json")
	seed(t, outside, "kept.json")
	seed(t, filepath.Join(dir, "s1"), "20261208T120000.json")
	if !linkTo(t, outside, filepath.Join(dir, "s2")) || !linkTo(t, outside, filepath.Join(dir, "s1", "out")) ||
		!linkTo(t, filepath.Join(outside, "kept.json"), filepath.Join(dir, "s1", "kept.json")) {
		return
	}
	trees := Artifacts{Dir: dir, Folders: []Filename{{}}}
	trees.Remove([]string{"s1", "s2"})
	if got := remaining(t, dir); len(got) != 0 {
		t.Fatalf("Remove(s1, s2) left %v", got)
	}
	if got := walked(t, outside); !slices.Equal(got, []string{"inner/kept.json", "kept.json"}) {
		t.Fatalf("symlink target modified: %v", got)
	}
}

// TestSingleNames verifies single rejects traversal names, separators, and Windows trailing dots/spaces.
func TestSingleNames(t *testing.T) {
	windows := runtime.GOOS == "windows"
	for _, c := range []struct {
		name string
		want bool
	}{
		{"s1", true},
		{"s1.json", true},
		{"..s1", true},
		{"a..b", true},
		{".", false},
		{"..", false},
		{"", false},
		{"a/b", false},
		{"/s1", false},
		{"s1.", !windows},
		{"s1 ", !windows},
		{"...", !windows},
	} {
		if got := single(c.name); got != c.want {
			t.Errorf("single(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// lines is a test Leaving registrant with one .jsonl file per session.
type lines struct{ dir string }

func (lines) Stores() map[string]Store { return nil }

func (l lines) Leaves(*config.Config) []Artifacts {
	return []Artifacts{{Dir: l.dir, Files: []Filename{{After: ".jsonl"}}}}
}

// TestDeletedRemovesSessionFiles verifies Deleted removes diverted and registrant files on delete/prune but not archive.
func TestDeletedRemovesSessionFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	top, inner := filepath.Join(dir, "top"), filepath.Join(dir, "inner")
	host.Register(lines{dir: top})
	nested.Register(lines{dir: inner})
	var diverts []string
	for _, id := range []string{"s1", "s2"} {
		path, err := Divert(cfg.Dir(), id, &sessionsv1.Message{Text: "kept for " + id})
		if err != nil {
			t.Fatal(err)
		}
		if got := diverted(cfg).Paths(id); !slices.Equal(got, []string{path}) {
			t.Fatalf("diverted.Paths(%s) = %v, want [%s]", id, got, path)
		}
		diverts = append(diverts, path)
		seed(t, top, id+".jsonl")
		seed(t, inner, id+".jsonl")
	}
	if got := len(nested.Leaves(cfg)); got != 3 {
		t.Fatalf("len(nested.Leaves) = %d, want 3", got)
	}
	ctx := context.Background()
	nested.Deleted(ctx, cfg, []string{"s1"}, archived, "s1")
	for _, path := range []string{diverts[0], filepath.Join(top, "s1.jsonl"), filepath.Join(inner, "s1.jsonl")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("archive removed %s: %v", path, err)
		}
	}
	nested.Deleted(ctx, cfg, []string{"s1", ""}, "delete", "s1")
	for _, path := range []string{diverts[0], filepath.Join(top, "s1.jsonl"), filepath.Join(inner, "s1.jsonl")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("delete left %s: %v", path, err)
		}
	}
	for _, path := range []string{diverts[1], filepath.Join(top, "s2.jsonl"), filepath.Join(inner, "s2.jsonl")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("delete(s1) removed %s: %v", path, err)
		}
	}
	host.Deleted(ctx, cfg, nil, "prune", "")
	host.Deleted(ctx, cfg, []string{"s2"}, "prune", "")
	for _, path := range []string{diverts[1], filepath.Join(top, "s2.jsonl"), filepath.Join(inner, "s2.jsonl")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("prune left %s: %v", path, err)
		}
	}
}

// textOf reads a file as a string.
func textOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// absent asserts path does not exist.
func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s still exists: %v", path, err)
	}
}

// TestArtifactsMoveTo verifies MoveTo transfers artifacts, skips collisions, and rejects traversal IDs.
func TestArtifactsMoveTo(t *testing.T) {
	root := t.TempDir()
	from, to := filepath.Join(root, "a"), filepath.Join(root, "b")
	files := Artifacts{Dir: from, Files: []Filename{{After: ".jsonl"}}, Folders: []Filename{{}}, Runs: []Filename{{Before: "dump_", After: ".json"}}}
	seed(t, from, "s1.jsonl", "dump_s1_1.json", "dump_s1_2.json", "s2.jsonl", "dump_s2_1.json", "s3.jsonl")
	seed(t, filepath.Join(from, "s1"), "tree.json")
	seed(t, filepath.Join(from, "s1", "deep"), "inner.json")
	seed(t, filepath.Join(from, "s3"), "tree.json")
	seed(t, root, "x.jsonl")
	seed(t, filepath.Join(root, "x"), "outside.json")
	// Pre-populate destination with colliding s3 file and directory.
	seed(t, filepath.Join(to, "s3"))
	for _, name := range []string{"s3.jsonl", filepath.Join("s3", "tree.json")} {
		if err := os.WriteFile(filepath.Join(to, name), []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	separator := string(filepath.Separator)
	files.MoveTo(to, []string{"s1", "s3", "", "s1", "absent", "../x", "..", ".", "/x", ".." + separator + "x"})
	if got := remaining(t, from); !slices.Equal(got, []string{"dump_s2_1.json", "s2.jsonl", "s3", "s3.jsonl"}) {
		t.Fatalf("from kept %v", got)
	}
	got := walked(t, to)
	slices.Sort(got)
	want := []string{"dump_s1_1.json", "dump_s1_2.json", "s1.jsonl", "s1/deep/inner.json", "s1/tree.json", "s3.jsonl", "s3/tree.json"}
	if !slices.Equal(got, want) {
		t.Fatalf("to = %v, want %v", got, want)
	}
	for name, text := range map[string]string{"s1.jsonl": "s1.jsonl", "dump_s1_2.json": "dump_s1_2.json", filepath.Join("s1", "tree.json"): "tree.json",
		filepath.Join("s1", "deep", "inner.json"): "inner.json", "s3.jsonl": "theirs", filepath.Join("s3", "tree.json"): "theirs"} {
		if got := textOf(t, filepath.Join(to, name)); got != text {
			t.Fatalf("%s content = %q, want %q", name, got, text)
		}
	}
	if textOf(t, filepath.Join(from, "s3.jsonl")) != "s3.jsonl" || textOf(t, filepath.Join(from, "s3", "tree.json")) != "tree.json" {
		t.Fatal("colliding move modified source entries")
	}
	if got := remaining(t, root); !slices.Equal(got, []string{"a", "b", "x", "x.jsonl"}) {
		t.Fatalf("MoveTo escaped Dir: root = %v", got)
	}
	if got := walked(t, filepath.Join(root, "x")); !slices.Equal(got, []string{"outside.json"}) {
		t.Fatalf("outside folder x modified: %v", got)
	}
	// Same-dir, absent-session, and missing-dir moves are no-ops and do not create dir c.
	files.MoveTo(from+separator, []string{"s2"})
	files.MoveTo(filepath.Join(root, "c"), []string{"absent"})
	files.MoveTo(filepath.Join(root, "c"), nil)
	missing := Artifacts{Dir: filepath.Join(root, "missing"), Files: []Filename{{After: ".jsonl"}}, Folders: []Filename{{}}}
	missing.MoveTo(filepath.Join(root, "c"), []string{"s1"})
	if got := remaining(t, from); !slices.Equal(got, []string{"dump_s2_1.json", "s2.jsonl", "s3", "s3.jsonl"}) {
		t.Fatalf("no-op MoveTo modified source: %v", got)
	}
	absent(t, filepath.Join(root, "c"))
	absent(t, missing.Dir)
}

// TestArtifactsMoveLinks verifies symlinks move as symlinks without modifying targets.
func TestArtifactsMoveLinks(t *testing.T) {
	root := t.TempDir()
	from, to := filepath.Join(root, "a"), filepath.Join(root, "b")
	outside := filepath.Join(root, "outside")
	seed(t, filepath.Join(outside, "inner"), "kept.json")
	seed(t, outside, "kept.json")
	seed(t, filepath.Join(from, "s1"), "tree.json")
	if !linkTo(t, outside, filepath.Join(from, "s2")) || !linkTo(t, filepath.Join(outside, "kept.json"), filepath.Join(from, "s3.jsonl")) ||
		!linkTo(t, outside, filepath.Join(from, "s1", "out")) {
		return
	}
	links := Artifacts{Dir: from, Files: []Filename{{After: ".jsonl"}}, Folders: []Filename{{}}}
	links.MoveTo(to, []string{"s1", "s2", "s3"})
	if got := remaining(t, from); len(got) != 0 {
		t.Fatalf("from kept %v", got)
	}
	for name, target := range map[string]string{"s2": outside, "s3.jsonl": filepath.Join(outside, "kept.json"), filepath.Join("s1", "out"): outside} {
		path := filepath.Join(to, name)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("%s is not a symlink: %v", name, err)
		}
		if text, err := os.Readlink(path); err != nil || text != target {
			t.Fatalf("Readlink(%s) = %q, want %q: %v", name, text, target, err)
		}
	}
	if textOf(t, filepath.Join(to, "s1", "tree.json")) != "tree.json" {
		t.Fatal("s1 lost tree.json")
	}
	if got := walked(t, outside); !slices.Equal(got, []string{"inner/kept.json", "kept.json"}) {
		t.Fatalf("symlink target modified: %v", got)
	}
}

// TestMoveAcross verifies cross-volume directory copies preserve files, permissions, timestamps, and symlinks.
func TestMoveAcross(t *testing.T) {
	root := t.TempDir()
	from, target := filepath.Join(root, "a", "s1"), filepath.Join(root, "b", "s1")
	seed(t, from, "first.json")
	seed(t, filepath.Join(from, "deep"), "second.json")
	seed(t, filepath.Join(root, "b"))
	stamp := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	first := filepath.Join(from, "first.json")
	if err := os.Chmod(first, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(first, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(from, "deep"), 0o750); err != nil {
		t.Fatal(err)
	}
	want := []string{"deep/second.json", "first.json"}
	if linkTo(t, "first.json", filepath.Join(from, "link")) {
		want = append(want, "link")
	}
	info, err := os.Lstat(from)
	if err != nil {
		t.Fatal(err)
	}
	if !moveAcross(from, target, info) {
		t.Fatal("moveAcross failed")
	}
	absent(t, from)
	if got := walked(t, target); !slices.Equal(got, want) {
		t.Fatalf("target = %v, want %v", got, want)
	}
	if textOf(t, filepath.Join(target, "first.json")) != "first.json" || textOf(t, filepath.Join(target, "deep", "second.json")) != "second.json" {
		t.Fatal("copied file content mismatch")
	}
	twin, err := os.Lstat(filepath.Join(target, "first.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !twin.ModTime().Equal(stamp) {
		t.Fatalf("copied ModTime = %s, want %s", twin.ModTime(), stamp)
	}
	if runtime.GOOS != "windows" && twin.Mode().Perm() != 0o640 {
		t.Fatalf("copied file mode = %v, want 0640", twin.Mode().Perm())
	}
	folder, err := os.Lstat(filepath.Join(target, "deep"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && folder.Mode().Perm() != 0o750 {
		t.Fatalf("copied dir mode = %v, want 0750", folder.Mode().Perm())
	}
	if len(want) == 3 {
		if text, err := os.Readlink(filepath.Join(target, "link")); err != nil || text != "first.json" {
			t.Fatalf("copied symlink target = %q: %v", text, err)
		}
	}
}

// TestMoveAcrossLeavesEntry verifies cross-volume moves refuse overwrites and roll back if the source changes mid-copy.
func TestMoveAcrossLeavesEntry(t *testing.T) {
	root := t.TempDir()
	from, target := filepath.Join(root, "a", "s1"), filepath.Join(root, "b", "s1")
	seed(t, filepath.Join(from, "deep"), "tree.json")
	seed(t, target, "theirs.json")
	info, err := os.Lstat(from)
	if err != nil {
		t.Fatal(err)
	}
	if moveAcross(from, target, info) {
		t.Fatal("moveAcross overwrote existing target directory")
	}
	if got := walked(t, target); !slices.Equal(got, []string{"theirs.json"}) {
		t.Fatalf("target modified: %v", got)
	}
	file := filepath.Join(root, "a", "s1.jsonl")
	seed(t, filepath.Join(root, "a"), "s1.jsonl")
	seed(t, filepath.Join(root, "b"), "s1.jsonl")
	if err := os.WriteFile(filepath.Join(root, "b", "s1.jsonl"), []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileInfo, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if moveAcross(file, filepath.Join(root, "b", "s1.jsonl"), fileInfo) || textOf(t, filepath.Join(root, "b", "s1.jsonl")) != "theirs" ||
		textOf(t, file) != "s1.jsonl" {
		t.Fatal("moveAcross overwrote existing target file")
	}
	// Fresh copy counts as unchanged until the source file is modified.
	fresh := filepath.Join(root, "c", "s1")
	seed(t, filepath.Join(root, "c"))
	var made []copied
	if err := copyEntry(from, fresh, info, &made); err != nil {
		t.Fatal(err)
	}
	if len(made) != 3 || slices.ContainsFunc(made, copied.changed) {
		t.Fatalf("fresh copy of %d entries reported changed", len(made))
	}
	tree := filepath.Join(from, "deep", "tree.json")
	if err := os.WriteFile(tree, []byte("a longer tree"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(made, copied.changed) {
		t.Fatal("modified source file not detected by copied.changed")
	}
	undo(made)
	absent(t, fresh)
	if textOf(t, tree) != "a longer tree" {
		t.Fatal("undo modified source file")
	}
}

// profiled is a test Leaving registrant storing artifacts inside profile directories.
type profiled struct{ name string }

func (profiled) Stores() map[string]Store { return nil }

func (p profiled) Leaves(cfg *config.Config) []Artifacts {
	return []Artifacts{{Dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), p.name), Files: []Filename{{After: ".jsonl"}}, Folders: []Filename{{}}}}
}

// uneven declares two layouts on profile "a" and one on other profiles.
type uneven struct{}

func (uneven) Stores() map[string]Store { return nil }

func (uneven) Leaves(cfg *config.Config) []Artifacts {
	layouts := []Artifacts{{Dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "first"), Files: []Filename{{After: ".jsonl"}}}}
	if cfg.Profile() == "a" {
		layouts = append(layouts, Artifacts{Dir: filepath.Join(cfg.ProfileDir("a"), "second"), Files: []Filename{{After: ".jsonl"}}})
	}
	return layouts
}

// TestRegistryMoved verifies Registry.Moved transfers profile artifacts, preserves shared set-aside files, and pairs uneven layouts.
func TestRegistryMoved(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := &Sessions{}
	nested := &Registry{}
	host.Register(uneven{})
	host.Register(nested)
	nested.Register(profiled{name: "kept"})
	keptA, keptB := filepath.Join(cfg.ProfileDir("a"), "kept"), filepath.Join(cfg.ProfileDir("b"), "kept")
	seed(t, keptA, "s1.jsonl", "s2.jsonl")
	seed(t, filepath.Join(keptA, "s1"), "tree.json")
	seed(t, keptB)
	if err := os.WriteFile(filepath.Join(keptB, "s1.jsonl"), []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	seed(t, filepath.Join(cfg.ProfileDir("a"), "first"), "s1.jsonl")
	seed(t, filepath.Join(cfg.ProfileDir("a"), "second"), "s1.jsonl")
	diverts, err := Divert(cfg.Dir(), "s1", &sessionsv1.Message{Text: "kept for s1"})
	if err != nil {
		t.Fatal(err)
	}
	nested.Moved(cfg.In("a"), cfg.In("b"), []string{"s1", ""})
	if got := remaining(t, keptA); !slices.Equal(got, []string{"s1.jsonl", "s2.jsonl"}) {
		t.Fatalf("profile a kept %v", got)
	}
	if got := remaining(t, keptB); !slices.Equal(got, []string{"s1", "s1.jsonl"}) {
		t.Fatalf("profile b kept %v", got)
	}
	if textOf(t, filepath.Join(keptA, "s1.jsonl")) != "s1.jsonl" || textOf(t, filepath.Join(keptB, "s1.jsonl")) != "theirs" ||
		textOf(t, filepath.Join(keptB, "s1", "tree.json")) != "tree.json" {
		t.Fatal("Moved corrupted file contents")
	}
	if got := remaining(t, filepath.Join(cfg.ProfileDir("b"), "first")); !slices.Equal(got, []string{"s1.jsonl"}) {
		t.Fatalf("profile b first layout = %v", got)
	}
	if got := remaining(t, filepath.Join(cfg.ProfileDir("a"), "first")); len(got) != 0 {
		t.Fatalf("profile a first layout = %v", got)
	}
	// Second layout has no counterpart on profile b, so its file stays on profile a.
	if got := remaining(t, filepath.Join(cfg.ProfileDir("a"), "second")); !slices.Equal(got, []string{"s1.jsonl"}) {
		t.Fatalf("profile a second layout = %v", got)
	}
	absent(t, filepath.Join(cfg.ProfileDir("b"), "second"))
	// Set-aside files are shared across profiles and remain untouched during moves.
	if _, err := os.Lstat(diverts); err != nil {
		t.Fatalf("set-aside file missing after move: %v", err)
	}
	host.Deleted(context.Background(), cfg.In("b"), []string{"s1"}, "delete", "s1")
	if got := remaining(t, keptB); len(got) != 0 {
		t.Fatalf("delete on profile b left %v", got)
	}
	if got := remaining(t, keptA); !slices.Equal(got, []string{"s1.jsonl", "s2.jsonl"}) {
		t.Fatalf("delete on profile b affected profile a: %v", got)
	}
	absent(t, diverts)
}

// waitsOnLock reports whether any goroutine is blocked in state inside frame.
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

// TestWritingHoldsMoving verifies Moving blocks until active Writing locks are released.
func TestWritingHoldsMoving(t *testing.T) {
	host := &Sessions{}
	release := host.Writing()
	var released atomic.Bool
	moved := make(chan bool, 1)
	go func() {
		done := host.Moving()
		moved <- released.Load()
		done()
	}()
	for !waitsOnLock("sync.RWMutex.Lock", "(*Registry).Moving") {
		select {
		case <-moved:
			t.Fatal("Moving proceeded while Writing lock was held")
		default:
		}
		runtime.Gosched()
	}
	released.Store(true)
	release()
	if !<-moved {
		t.Fatal("Moving proceeded while Writing lock was held")
	}
	// Writing can reacquire immediately after Moving releases.
	host.Writing()()
}

// TestMovingIsOneLock verifies nested registries share the host registry's lock.
func TestMovingIsOneLock(t *testing.T) {
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	done := nested.Moving()
	if host.moving.TryRLock() {
		t.Fatal("host Writing succeeded while nested Moving held the lock")
	}
	if !nested.moving.TryLock() {
		t.Fatal("nested Moving used nested mutex instead of host mutex")
	}
	nested.moving.Unlock()
	done()
	release := host.Writing()
	other := nested.Writing()
	if host.moving.TryLock() {
		t.Fatal("Moving succeeded while Writing locks were held")
	}
	if !nested.moving.TryLock() {
		t.Fatal("nested Writing used nested mutex instead of host mutex")
	}
	nested.moving.Unlock()
	release()
	if host.moving.TryLock() {
		t.Fatal("Moving succeeded while nested Writing lock was still held")
	}
	other()
	if !host.moving.TryLock() {
		t.Fatal("lock remained held after all Writing locks released")
	}
	host.moving.Unlock()
	done = host.Moving()
	if host.moving.TryRLock() {
		t.Fatal("Writing succeeded while host Moving held the lock")
	}
	done()
}

// probe records whether Writing could acquire the lock during Leaves.
type probe struct {
	lines
	host *Sessions
	free *[]bool
}

func (p probe) Leaves(cfg *config.Config) []Artifacts {
	free := p.host.moving.TryRLock()
	if free {
		p.host.moving.RUnlock()
	}
	*p.free = append(*p.free, free)
	return p.lines.Leaves(cfg)
}

// filesIn creates an isolated config.Config in a temp directory.
func filesIn(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	return cfg, dir
}

// TestDeletedHoldsTheFilesAlone verifies Deleted acquires an exclusive lock on delete and skips Leaves on archive.
func TestDeletedHoldsTheFilesAlone(t *testing.T) {
	cfg, dir := filesIn(t)
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	var free []bool
	top := filepath.Join(dir, "lines")
	nested.Register(probe{lines: lines{dir: top}, host: host, free: &free})
	seed(t, top, "s1.jsonl")
	ctx := context.Background()
	nested.Deleted(ctx, cfg, []string{"s1"}, archived, "s1")
	if len(free) != 0 {
		t.Fatalf("archive called Leaves %d times, want 0", len(free))
	}
	nested.Deleted(ctx, cfg, []string{"s1"}, "delete", "s1")
	if !slices.Equal(free, []bool{false}) {
		t.Fatalf("Writing lock was free during Deleted: %v", free)
	}
	absent(t, filepath.Join(top, "s1.jsonl"))
	// Lock is released after Deleted returns.
	host.Writing()()
}

// TestDeletedWaitsForWriting verifies Deleted waits for active Writing locks before removing files.
func TestDeletedWaitsForWriting(t *testing.T) {
	cfg, dir := filesIn(t)
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	top := filepath.Join(dir, "lines")
	nested.Register(lines{dir: top})
	release := host.Writing()
	deleted := make(chan struct{})
	go func() {
		nested.Deleted(context.Background(), cfg, []string{"s1"}, "delete", "s1")
		close(deleted)
	}()
	for !waitsOnLock("sync.RWMutex.Lock", "(*Registry).Deleted") {
		select {
		case <-deleted:
			t.Fatal("Deleted removed files while Writing lock was held")
		default:
		}
		runtime.Gosched()
	}
	// Simulate writer landing files under its Writing lock after DB delete committed.
	seed(t, top, "s1.jsonl", "s2.jsonl")
	release()
	<-deleted
	absent(t, filepath.Join(top, "s1.jsonl"))
	if got := remaining(t, top); !slices.Equal(got, []string{"s2.jsonl"}) {
		t.Fatalf("Deleted(s1) left %v", got)
	}
}

// clearing is a test Store with Clear notifying its nested Registry.
type clearing struct {
	Store
	name     string
	registry *Registry
	cfg      *config.Config
	ids      []string
}

func (c *clearing) Stores() map[string]Store { return map[string]Store{c.name: c} }

func (c *clearing) Clear(ctx context.Context, profile string) error {
	c.registry.Cleared(ctx, c.cfg.In(profile), c.ids)
	return nil
}

// TestClearedFollowsTheFreeze verifies Cleared acquires the lock normally and reuses active Freeze locks without deadlocking.
func TestClearedFollowsTheFreeze(t *testing.T) {
	cfg, dir := filesIn(t)
	host := New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	nested := &Registry{}
	host.Register(nested)
	var free []bool
	top := filepath.Join(dir, "lines")
	nested.Register(probe{lines: lines{dir: top}, host: host, free: &free})
	host.Register(&clearing{name: cfg.GetString(sessionsconfig.Store), registry: nested, cfg: cfg, ids: []string{"s1", "s2", ""}})
	divert, err := Divert(cfg.Dir(), "s1", &sessionsv1.Message{Text: "kept for s1"})
	if err != nil {
		t.Fatal(err)
	}
	seed(t, top, "s1.jsonl", "s2.jsonl", "s3.jsonl")
	if err := host.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(free, []bool{false}) {
		t.Fatalf("Writing lock was free during profile delete: %v", free)
	}
	if got := remaining(t, top); !slices.Equal(got, []string{"s3.jsonl"}) {
		t.Fatalf("profile delete left %v", got)
	}
	absent(t, divert)
	seed(t, top, "s1.jsonl")
	release := host.Freeze([]string{"a", "b"})
	if host.moving.TryRLock() {
		t.Fatal("Writing succeeded while Freeze lock was held")
	}
	cleared := make(chan error, 1)
	go func() { cleared <- host.Delete("a") }()
	for waiting := true; waiting; {
		select {
		case err = <-cleared:
			waiting = false
		default:
			if waitsOnLock("sync.RWMutex.Lock", "(*Registry).Cleared") {
				t.Fatal("Cleared deadlocked waiting for active Freeze lock")
			}
			runtime.Gosched()
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(free, []bool{false, false}) {
		t.Fatalf("Freeze lock was not held during Cleared: %v", free)
	}
	if got := remaining(t, top); !slices.Equal(got, []string{"s3.jsonl"}) {
		t.Fatalf("profile delete under Freeze left %v", got)
	}
	// Expired Freeze token must not bypass the lock.
	stale := host.frozen.Load()
	release()
	if host.frozen.Load() != nil {
		t.Fatal("Freeze token remained set after release")
	}
	writing := host.Writing()
	removed := make(chan struct{})
	go func() {
		nested.Cleared(context.WithValue(context.Background(), frozenKey{}, stale), cfg.In("a"), []string{"s3"})
		close(removed)
	}()
	for !waitsOnLock("sync.RWMutex.Lock", "(*Registry).Cleared") {
		select {
		case <-removed:
			t.Fatal("Cleared bypassed lock with released Freeze token")
		default:
		}
		runtime.Gosched()
	}
	writing()
	<-removed
	if got := remaining(t, top); len(got) != 0 {
		t.Fatalf("delete of s3 left %v", got)
	}
}

// TestOnDeletedRunsAfterRemovals verifies OnDeleted callbacks run on the host after delete, prune, or clear commits.
func TestOnDeletedRunsAfterRemovals(t *testing.T) {
	cfg, dir := filesIn(t)
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	top := filepath.Join(dir, "lines")
	nested.Register(lines{dir: top})
	var heard []string
	nested.OnDeleted(func(on *config.Config) {
		heard = append(heard, on.Profile())
		// Removals below delete s1, s2, and s3 sequentially.
		if _, err := os.Stat(filepath.Join(top, "s"+strconv.Itoa(len(heard))+".jsonl")); err != nil {
			t.Errorf("artifact removed before OnDeleted ran for %s: %v", on.Profile(), err)
		}
	})
	if len(host.deleting) != 1 || len(nested.deleting) != 0 {
		t.Fatalf("host/nested OnDeleted counts = %d/%d, want 1/0", len(host.deleting), len(nested.deleting))
	}
	seed(t, top, "s1.jsonl", "s2.jsonl", "s3.jsonl")
	ctx := context.Background()
	nested.Deleted(ctx, cfg.In("a"), []string{"s1"}, archived, "s1")
	nested.Deleted(ctx, cfg.In("a"), nil, "delete", "")
	host.Deleted(ctx, cfg.In("a"), []string{""}, "prune", "")
	nested.Cleared(ctx, cfg.In("a"), []string{""})
	if len(heard) != 0 {
		t.Fatalf("OnDeleted ran for archive or empty IDs: %v", heard)
	}
	nested.Deleted(ctx, cfg.In("a"), []string{"s1", ""}, "delete", "s1")
	host.Deleted(ctx, cfg.In("b"), []string{"s2"}, "prune", "")
	nested.Cleared(ctx, cfg.In("c"), []string{"s3", "s3"})
	if !slices.Equal(heard, []string{"a", "b", "c"}) {
		t.Fatalf("OnDeleted profiles = %v, want [a b c]", heard)
	}
	if got := remaining(t, top); len(got) != 0 {
		t.Fatalf("removals left %v", got)
	}
}

// TestOnMovedRunsAfterTheFilesFollow verifies OnMoved callbacks receive sorted deduplicated IDs after artifacts move.
func TestOnMovedRunsAfterTheFilesFollow(t *testing.T) {
	cfg, _ := filesIn(t)
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	nested.Register(profiled{name: "kept"})
	type move struct {
		from, to string
		ids      []string
	}
	var heard []move
	nested.OnMoved(func(from, to string, ids []string) {
		heard = append(heard, move{from: from, to: to, ids: ids})
		for _, id := range ids {
			if _, err := os.Stat(filepath.Join(cfg.ProfileDir(to), "kept", id+".jsonl")); err != nil {
				t.Errorf("artifact for %s missing in %s before OnMoved ran: %v", id, to, err)
			}
		}
	})
	if len(host.moves) != 1 || len(nested.moves) != 0 {
		t.Fatalf("host/nested OnMoved counts = %d/%d, want 1/0", len(host.moves), len(nested.moves))
	}
	seed(t, filepath.Join(cfg.ProfileDir("a"), "kept"), "s1.jsonl", "s2.jsonl")
	nested.Moved(cfg.In("a"), cfg.In("b"), nil)
	host.Moved(cfg.In("a"), cfg.In("b"), []string{""})
	if len(heard) != 0 {
		t.Fatalf("OnMoved ran for empty IDs: %+v", heard)
	}
	nested.Moved(cfg.In("a"), cfg.In("b"), []string{"s2", "", "s1", "s2"})
	host.Moved(cfg.In("b"), cfg.In("c"), []string{"s1"})
	want := []move{{from: "a", to: "b", ids: []string{"s1", "s2"}}, {from: "b", to: "c", ids: []string{"s1"}}}
	if !slices.EqualFunc(heard, want, func(got, want move) bool {
		return got.from == want.from && got.to == want.to && slices.Equal(got.ids, want.ids)
	}) {
		t.Fatalf("OnMoved calls = %+v, want %+v", heard, want)
	}
	if got := remaining(t, filepath.Join(cfg.ProfileDir("b"), "kept")); !slices.Equal(got, []string{"s2.jsonl"}) {
		t.Fatalf("profile b kept %v", got)
	}
}
