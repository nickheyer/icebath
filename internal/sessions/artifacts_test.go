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

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// layout returns the upstream file layout in dir: the transcript pair, the snapshot and the numbered request dumps
func layout(dir string) Artifacts {
	return Artifacts{Dir: dir, Files: []Filename{{After: ".json"}, {After: ".jsonl"}, {Before: "session_", After: ".json"}},
		Runs: []Filename{{Before: "request_dump_", After: ".json"}}}
}

// seed writes each file into dir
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

// remaining returns the sorted names of the files in dir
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

// bases returns the file names of the paths
func bases(paths []string) []string {
	var names []string
	for _, path := range paths {
		names = append(names, filepath.Base(path))
	}
	return names
}

// An id with *, ? or [ in it matches only its own files, never the files that a pattern would match
func TestArtifactsMatchIDsLiterally(t *testing.T) {
	run := Filename{Before: "request_dump_", After: ".json"}
	for _, id := range []string{"plain", "a[bc]", "a*", "a?"} {
		ids := map[string]bool{id: true}
		if !run.has("request_dump_"+id+"_1.json", ids) {
			t.Fatalf("%q does not own its dump", id)
		}
		for _, neighbor := range []string{"request_dump_ab_1.json", "request_dump_ac_1.json", id + ".keep", "request_dump_" + id + ".json"} {
			if run.has(neighbor, ids) {
				t.Fatalf("%s is taken for the id %q", neighbor, id)
			}
		}
	}
	// Windows refuses * and ? in a file name, so files for those two ids can exist only on the other systems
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
			t.Fatalf("removing the %q files left %v, want %v", id, got, neighbors)
		}
	}
}

// A session's paths are its fixed names whether the files exist or not, then its existing dumps, and a missing folder is a no-op
func TestArtifactsPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	seed(t, dir, "s1.json", "s1.jsonl", "request_dump_s1_1.json", "s1-decoy.json")
	files := layout(dir)
	want := []string{"s1.json", "s1.jsonl", "session_s1.json", "request_dump_s1_1.json"}
	if got := bases(files.Paths("s1")); !slices.Equal(got, want) {
		t.Fatalf("paths of s1 are %v, want %v", got, want)
	}
	for _, path := range files.Paths("s1") {
		if filepath.Dir(path) != dir {
			t.Fatalf("path %s is outside %s", path, dir)
		}
	}
	want = []string{"nothing.json", "nothing.jsonl", "session_nothing.json"}
	if got := bases(files.Paths("nothing")); !slices.Equal(got, want) {
		t.Fatalf("an absent session has the paths %v, want %v", got, want)
	}
	if got := files.Paths(""); got != nil {
		t.Fatalf("an empty id names %v", got)
	}
	files.Remove([]string{"s1", "nothing", "s1", ""})
	if got := remaining(t, dir); !slices.Equal(got, []string{"s1-decoy.json"}) {
		t.Fatalf("removing s1 and an absent session left %v", got)
	}
	missing := layout(filepath.Join(dir, "missing"))
	missing.Remove([]string{"s1"})
	if _, err := os.Stat(missing.Dir); !os.IsNotExist(err) {
		t.Fatalf("removing from a missing folder made it, or failed to tell: %v", err)
	}
	if got := bases(missing.Paths("s1")); !slices.Equal(got, []string{"s1.json", "s1.jsonl", "session_s1.json"}) {
		t.Fatalf("paths in a missing folder are %v", got)
	}
	files.Remove(nil)
}

// An id with an underscore belongs to a dump at every underscore, the way the upstream matcher splits it, and the text after the id may be
// empty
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
			t.Fatalf("%s for the id %q is %v, want %v", tc.name, tc.id, got, tc.owned)
		}
	}
	dir := t.TempDir()
	seed(t, dir, "request_dump_a_b_1.json", "request_dump_a_2.json", "request_dump_b_1.json")
	layout(dir).Remove([]string{"a_b"})
	if got := remaining(t, dir); !slices.Equal(got, []string{"request_dump_a_2.json", "request_dump_b_1.json"}) {
		t.Fatalf("removing a_b left %v", got)
	}
	layout(dir).Remove([]string{"a"})
	if got := remaining(t, dir); !slices.Equal(got, []string{"request_dump_b_1.json"}) {
		t.Fatalf("removing a left %v", got)
	}
}

// Removing forty sessions whose ids hold underscores takes their files and their dumps, whose stamps hold underscores too, and keeps the
// files of forty sessions whose ids differ only in their last part. The upstream case also counts one folder read for the batch, which
// Remove makes by calling runs once with every id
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
		t.Fatalf("removing forty sessions left %d entries, want the %d of the other sessions: %v", len(got), len(want), got)
	}
}

// A folder that has the name of a session file or a run file is not that file, so a delete and a move leave it in place, empty or not,
// the way an unlink fails on a folder. A file and a link with a session file name go, and the place the link leads to keeps its files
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
		t.Fatalf("removing s1 and s2 left %v, want %v", got, want)
	}
	if got := remaining(t, filepath.Join(dir, "session_s2.json")); !slices.Equal(got, []string{"inside.json"}) {
		t.Fatalf("the folder with the name of a session file keeps %v", got)
	}
	if got := remaining(t, outside); !slices.Equal(got, []string{"kept.json"}) {
		t.Fatalf("the folder that the link leads to keeps %v", got)
	}
	layout(dir).MoveTo(other, []string{"s3"})
	if got := remaining(t, other); !slices.Equal(got, []string{"request_dump_s3_1.json", "s3.json"}) {
		t.Fatalf("moving s3 took %v, want its files alone", got)
	}
	want = []string{"request_dump_s1_2.json", "request_dump_s3_2.json", "s1.jsonl", "s3.jsonl", "session_s2.json"}
	if got := remaining(t, dir); !slices.Equal(got, want) {
		t.Fatalf("moving s3 left %v, want %v", got, want)
	}
}

// A session id with a separator or a parent step in it never reaches a file outside the folder
func TestArtifactsStayInFolder(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "inner")
	seed(t, root, "x.json", "x.jsonl")
	seed(t, filepath.Join(dir, "sub"), "y.json")
	files := layout(dir)
	for _, id := range []string{"../x", "..", "sub/y", ".", "../inner/sub/y"} {
		for _, path := range files.Paths(id) {
			if filepath.Dir(path) != dir {
				t.Fatalf("the id %q names %s, outside %s", id, path, dir)
			}
		}
		files.Remove([]string{id})
	}
	if got := remaining(t, root); !slices.Equal(got, []string{"inner", "x.json", "x.jsonl"}) {
		t.Fatalf("files outside the folder went: %v", got)
	}
	if got := remaining(t, filepath.Join(dir, "sub")); !slices.Equal(got, []string{"y.json"}) {
		t.Fatalf("files in a folder below went: %v", got)
	}
}

// noLinkRight is ERROR_PRIVILEGE_NOT_HELD, the error Windows gives when the user lacks the right to make a symbolic link
const noLinkRight = syscall.Errno(1314)

// linkTo makes a symbolic link at name that leads to target and reports whether the system made it. Only Windows may refuse, and only
// when the user lacks the right to make links: any other failure fails the test
func linkTo(t *testing.T, target, name string) bool {
	t.Helper()
	err := os.Symlink(target, name)
	switch {
	case err == nil:
		return true
	case runtime.GOOS == "windows" && errors.Is(err, noLinkRight):
		t.Logf("Windows refused the link %s, because the user lacks the right to make links: %v", name, err)
		return false
	}
	t.Fatalf("making the link %s to %s failed: %v", name, target, err)
	return false
}

// A layout with a folder for each session removes the session folder with everything in it, and keeps the folders for other sessions,
// the files beside the folders and everything outside Dir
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
		t.Fatalf("paths of s1 are %v", got)
	}
	if got := trees.Paths("absent"); !slices.Equal(got, []string{filepath.Join(dir, "absent")}) {
		t.Fatalf("an absent session has the paths %v", got)
	}
	separator := string(filepath.Separator)
	hostile := []string{"../s2", "..", ".", "", "s1/deep", "/s1", ".." + separator + "s2", "s1" + separator + "deep"}
	for _, id := range hostile {
		if got := trees.Paths(id); len(got) != 0 {
			t.Fatalf("the id %q names %v", id, got)
		}
	}
	trees.Remove(append([]string{"s1", "absent"}, hostile...))
	if got := remaining(t, dir); !slices.Equal(got, []string{"s1.d", "s1.json", "s2"}) {
		t.Fatalf("removing s1 left %v in the folder", got)
	}
	if got := remaining(t, filepath.Join(dir, "s2")); !slices.Equal(got, []string{"20261208T120000.json"}) {
		t.Fatalf("removing s1 took files of s2, which keeps %v", got)
	}
	if got := remaining(t, root); !slices.Equal(got, []string{"s2", "trees"}) {
		t.Fatalf("removing s1 changed the folder above Dir, which keeps %v", got)
	}
	if got := remaining(t, filepath.Join(root, "s2")); !slices.Equal(got, []string{"outside.json"}) {
		t.Fatalf("the folder s2 outside Dir keeps %v", got)
	}
	trees.Remove([]string{"s2"})
	if got := remaining(t, dir); !slices.Equal(got, []string{"s1.d", "s1.json"}) {
		t.Fatalf("removing s2 left %v in the folder", got)
	}
	missing := Artifacts{Dir: filepath.Join(root, "missing"), Folders: []Filename{{}}}
	missing.Remove([]string{"s1"})
	if _, err := os.Stat(missing.Dir); !os.IsNotExist(err) {
		t.Fatalf("removing from a missing folder made it, or failed to tell: %v", err)
	}
}

// A session's paths are its fixed files, then its folders, then its existing run files, and a delete removes all of them
func TestArtifactsFolderOrder(t *testing.T) {
	dir := t.TempDir()
	seed(t, filepath.Join(dir, "trees-s3"), "a.json")
	seed(t, filepath.Join(dir, "s3"), "b.json")
	seed(t, dir, "s3.json", "dump_s3_1.json", "dump_s4_1.json")
	mixed := Artifacts{Dir: dir, Files: []Filename{{After: ".json"}}, Folders: []Filename{{Before: "trees-"}, {}},
		Runs: []Filename{{Before: "dump_", After: ".json"}}}
	want := []string{"s3.json", "trees-s3", "s3", "dump_s3_1.json"}
	if got := bases(mixed.Paths("s3")); !slices.Equal(got, want) {
		t.Fatalf("paths of s3 are %v, want %v", got, want)
	}
	mixed.Remove([]string{"s3"})
	if got := remaining(t, dir); !slices.Equal(got, []string{"dump_s4_1.json"}) {
		t.Fatalf("removing s3 left %v", got)
	}
}

// A symbolic link in place of a session folder goes as a link, and so does each link inside the folder, while the place each link leads
// to keeps all its files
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
		t.Fatalf("removing s1 and s2 left %v", got)
	}
	if got := walked(t, outside); !slices.Equal(got, []string{"inner/kept.json", "kept.json"}) {
		t.Fatalf("the folder that the links lead to keeps %v", got)
	}
}

// A name is one entry inside its folder only when it is not the folder itself, has no separator and no parent step, and on Windows does
// not end in a dot or a space, which Windows drops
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
			t.Errorf("single(%q) is %v, want %v", c.name, got, c.want)
		}
	}
}

// lines leaves one file for each session in its folder, the way a plugin that keeps a file beside each session declares it
type lines struct{ dir string }

func (lines) Stores() map[string]Store { return nil }

func (l lines) Leaves(*config.Config) []Artifacts {
	return []Artifacts{{Dir: l.dir, Files: []Filename{{After: ".jsonl"}}}}
}

// A delete removes the files that its sessions left, the set-aside messages and every registrant's files alike, and an archive keeps
// them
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
			t.Fatalf("Divert kept %s in %s, and the layout lists %v", id, path, got)
		}
		diverts = append(diverts, path)
		seed(t, top, id+".jsonl")
		seed(t, inner, id+".jsonl")
	}
	if got := len(nested.Leaves(cfg)); got != 3 {
		t.Fatalf("a nested registry finds %d layouts, want the set-aside files and both registrants", got)
	}
	ctx := context.Background()
	nested.Deleted(ctx, cfg, []string{"s1"}, archived, "s1")
	for _, path := range []string{diverts[0], filepath.Join(top, "s1.jsonl"), filepath.Join(inner, "s1.jsonl")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("an archive removed %s: %v", path, err)
		}
	}
	nested.Deleted(ctx, cfg, []string{"s1", ""}, "delete", "s1")
	for _, path := range []string{diverts[0], filepath.Join(top, "s1.jsonl"), filepath.Join(inner, "s1.jsonl")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("a delete left %s: %v", path, err)
		}
	}
	for _, path := range []string{diverts[1], filepath.Join(top, "s2.jsonl"), filepath.Join(inner, "s2.jsonl")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("a delete of s1 removed %s: %v", path, err)
		}
	}
	host.Deleted(ctx, cfg, nil, "prune", "")
	host.Deleted(ctx, cfg, []string{"s2"}, "prune", "")
	for _, path := range []string{diverts[1], filepath.Join(top, "s2.jsonl"), filepath.Join(inner, "s2.jsonl")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("a prune left %s: %v", path, err)
		}
	}
}

// textOf returns the text in the file at path
func textOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// absent fails unless no entry has the name path
func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s is still there: %v", path, err)
	}
}

// A move takes every file, folder and run file for the sessions to the new folder under the same names and makes that folder. It keeps
// the entries for other sessions, never writes over an entry that the new folder already has, and never reaches outside the folder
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
	// The new folder already has a file and a folder for s3 with their own text
	seed(t, filepath.Join(to, "s3"))
	for _, name := range []string{"s3.jsonl", filepath.Join("s3", "tree.json")} {
		if err := os.WriteFile(filepath.Join(to, name), []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	separator := string(filepath.Separator)
	files.MoveTo(to, []string{"s1", "s3", "", "s1", "absent", "../x", "..", ".", "/x", ".." + separator + "x"})
	if got := remaining(t, from); !slices.Equal(got, []string{"dump_s2_1.json", "s2.jsonl", "s3", "s3.jsonl"}) {
		t.Fatalf("the old folder keeps %v", got)
	}
	got := walked(t, to)
	slices.Sort(got)
	want := []string{"dump_s1_1.json", "dump_s1_2.json", "s1.jsonl", "s1/deep/inner.json", "s1/tree.json", "s3.jsonl", "s3/tree.json"}
	if !slices.Equal(got, want) {
		t.Fatalf("the new folder has %v, want %v", got, want)
	}
	for name, text := range map[string]string{"s1.jsonl": "s1.jsonl", "dump_s1_2.json": "dump_s1_2.json", filepath.Join("s1", "tree.json"): "tree.json",
		filepath.Join("s1", "deep", "inner.json"): "inner.json", "s3.jsonl": "theirs", filepath.Join("s3", "tree.json"): "theirs"} {
		if got := textOf(t, filepath.Join(to, name)); got != text {
			t.Fatalf("%s in the new folder has %q, want %q", name, got, text)
		}
	}
	if textOf(t, filepath.Join(from, "s3.jsonl")) != "s3.jsonl" || textOf(t, filepath.Join(from, "s3", "tree.json")) != "tree.json" {
		t.Fatal("the entries for s3 that the new folder already had changed the old entries")
	}
	if got := remaining(t, root); !slices.Equal(got, []string{"a", "b", "x", "x.jsonl"}) {
		t.Fatalf("a move reached outside the folder, which keeps %v", got)
	}
	if got := walked(t, filepath.Join(root, "x")); !slices.Equal(got, []string{"outside.json"}) {
		t.Fatalf("the folder x outside the old folder keeps %v", got)
	}
	// A move into the same folder, a move for sessions without entries and a move from a missing folder change nothing. The folder c is
	// never made
	files.MoveTo(from+separator, []string{"s2"})
	files.MoveTo(filepath.Join(root, "c"), []string{"absent"})
	files.MoveTo(filepath.Join(root, "c"), nil)
	missing := Artifacts{Dir: filepath.Join(root, "missing"), Files: []Filename{{After: ".jsonl"}}, Folders: []Filename{{}}}
	missing.MoveTo(filepath.Join(root, "c"), []string{"s1"})
	if got := remaining(t, from); !slices.Equal(got, []string{"dump_s2_1.json", "s2.jsonl", "s3", "s3.jsonl"}) {
		t.Fatalf("a move into the same folder changed it, which keeps %v", got)
	}
	absent(t, filepath.Join(root, "c"))
	absent(t, missing.Dir)
}

// A link moves as a link with the same text, in place of a session folder, in place of a session file and inside a session folder, and
// the place each link leads to keeps all its files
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
		t.Fatalf("the old folder keeps %v", got)
	}
	for name, target := range map[string]string{"s2": outside, "s3.jsonl": filepath.Join(outside, "kept.json"), filepath.Join("s1", "out"): outside} {
		path := filepath.Join(to, name)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("%s in the new folder is not a link: %v", name, err)
		}
		if text, err := os.Readlink(path); err != nil || text != target {
			t.Fatalf("the link %s leads to %q, want %q: %v", name, text, target, err)
		}
	}
	if textOf(t, filepath.Join(to, "s1", "tree.json")) != "tree.json" {
		t.Fatal("the folder s1 lost its tree")
	}
	if got := walked(t, outside); !slices.Equal(got, []string{"inner/kept.json", "kept.json"}) {
		t.Fatalf("the folder that the links lead to keeps %v", got)
	}
}

// A move to another volume copies a folder with its files, its folders and its links, keeps the permissions, the modification times and
// the link texts, and then removes the original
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
		t.Fatal("the folder did not move")
	}
	absent(t, from)
	if got := walked(t, target); !slices.Equal(got, want) {
		t.Fatalf("the copy has %v, want %v", got, want)
	}
	if textOf(t, filepath.Join(target, "first.json")) != "first.json" || textOf(t, filepath.Join(target, "deep", "second.json")) != "second.json" {
		t.Fatal("the copied files lost their text")
	}
	twin, err := os.Lstat(filepath.Join(target, "first.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !twin.ModTime().Equal(stamp) {
		t.Fatalf("the copied file was changed at %s, want %s", twin.ModTime(), stamp)
	}
	if runtime.GOOS != "windows" && twin.Mode().Perm() != 0o640 {
		t.Fatalf("the copied file has the permissions %v, want 0640", twin.Mode().Perm())
	}
	folder, err := os.Lstat(filepath.Join(target, "deep"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && folder.Mode().Perm() != 0o750 {
		t.Fatalf("the copied folder has the permissions %v, want 0750", folder.Mode().Perm())
	}
	if len(want) == 3 {
		if text, err := os.Readlink(filepath.Join(target, "link")); err != nil || text != "first.json" {
			t.Fatalf("the copied link leads to %q: %v", text, err)
		}
	}
}

// A move to another volume never writes over an entry that is already there, removes every copy when the entry changed while it was
// copied, and leaves the entry where it was in both cases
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
		t.Fatal("the folder moved onto a folder that was already there")
	}
	if got := walked(t, target); !slices.Equal(got, []string{"theirs.json"}) {
		t.Fatalf("the folder that was there has %v", got)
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
		t.Fatal("the file moved onto a file that was already there")
	}
	// A copy that matches the entry counts as unchanged until a write changes the entry, and then every copy goes
	fresh := filepath.Join(root, "c", "s1")
	seed(t, filepath.Join(root, "c"))
	var made []copied
	if err := copyEntry(from, fresh, info, &made); err != nil {
		t.Fatal(err)
	}
	if len(made) != 3 || slices.ContainsFunc(made, copied.changed) {
		t.Fatalf("a fresh copy of %d entries counts as changed", len(made))
	}
	tree := filepath.Join(from, "deep", "tree.json")
	if err := os.WriteFile(tree, []byte("a longer tree"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(made, copied.changed) {
		t.Fatal("a write to a copied file does not count as a change")
	}
	undo(made)
	absent(t, fresh)
	if textOf(t, tree) != "a longer tree" {
		t.Fatal("removing the copies changed the entry")
	}
}

// profiled leaves a file and a folder for each session in a folder on the profile that has the session, the way the shell output files
// and the spawn tree folders do
type profiled struct{ name string }

func (profiled) Stores() map[string]Store { return nil }

func (p profiled) Leaves(cfg *config.Config) []Artifacts {
	return []Artifacts{{Dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), p.name), Files: []Filename{{After: ".jsonl"}}, Folders: []Filename{{}}}}
}

// uneven declares two layouts on the profile a and one layout on every other profile
type uneven struct{}

func (uneven) Stores() map[string]Store { return nil }

func (uneven) Leaves(cfg *config.Config) []Artifacts {
	layouts := []Artifacts{{Dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "first"), Files: []Filename{{After: ".jsonl"}}}}
	if cfg.Profile() == "a" {
		layouts = append(layouts, Artifacts{Dir: filepath.Join(cfg.ProfileDir("a"), "second"), Files: []Filename{{After: ".jsonl"}}})
	}
	return layouts
}

// A move between profiles takes each session folder to the new profile, keeps both files when the new profile has a file with the same
// name, keeps the files for other sessions, and pairs the layouts within each registrant. A later delete on the new profile removes what
// moved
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
		t.Fatalf("the old profile keeps %v", got)
	}
	if got := remaining(t, keptB); !slices.Equal(got, []string{"s1", "s1.jsonl"}) {
		t.Fatalf("the new profile keeps %v", got)
	}
	if textOf(t, filepath.Join(keptA, "s1.jsonl")) != "s1.jsonl" || textOf(t, filepath.Join(keptB, "s1.jsonl")) != "theirs" ||
		textOf(t, filepath.Join(keptB, "s1", "tree.json")) != "tree.json" {
		t.Fatal("a move changed the text in a file")
	}
	if got := remaining(t, filepath.Join(cfg.ProfileDir("b"), "first")); !slices.Equal(got, []string{"s1.jsonl"}) {
		t.Fatalf("the first layout on the new profile keeps %v", got)
	}
	if got := remaining(t, filepath.Join(cfg.ProfileDir("a"), "first")); len(got) != 0 {
		t.Fatalf("the first layout on the old profile keeps %v", got)
	}
	// The second layout has no pair on the new profile, so its file stays
	if got := remaining(t, filepath.Join(cfg.ProfileDir("a"), "second")); !slices.Equal(got, []string{"s1.jsonl"}) {
		t.Fatalf("the second layout on the old profile keeps %v", got)
	}
	absent(t, filepath.Join(cfg.ProfileDir("b"), "second"))
	// Every profile shares the set-aside folder, so the set-aside messages stay where they are
	if _, err := os.Lstat(diverts); err != nil {
		t.Fatalf("the set-aside messages for s1 went: %v", err)
	}
	host.Deleted(context.Background(), cfg.In("b"), []string{"s1"}, "delete", "s1")
	if got := remaining(t, keptB); len(got) != 0 {
		t.Fatalf("a delete on the new profile left %v", got)
	}
	if got := remaining(t, keptA); !slices.Equal(got, []string{"s1.jsonl", "s2.jsonl"}) {
		t.Fatalf("a delete on the new profile changed the old profile, which keeps %v", got)
	}
	absent(t, diverts)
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

// A write holds a move back until the write lets go, and the move goes ahead then. The test lets go only once the move waits on the
// lock, and a move that went ahead reports before that, so nothing waits on a clock and the order is the same on every run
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
			t.Fatal("a move went ahead while a write held the files")
		default:
		}
		runtime.Gosched()
	}
	released.Store(true)
	release()
	if !<-moved {
		t.Fatal("a move went ahead while a write held the files")
	}
	// Once the move let go, a write starts at once
	host.Writing()()
}

// A move and a write through a registry nested in the host take the host lock, so a move through one registry and a write through the
// other never run at once, and writes share the lock
func TestMovingIsOneLock(t *testing.T) {
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	done := nested.Moving()
	if host.moving.TryRLock() {
		t.Fatal("a write through the host could start while a move through the nested registry held the files")
	}
	if !nested.moving.TryLock() {
		t.Fatal("a move through the nested registry took the nested lock instead of the host lock")
	}
	nested.moving.Unlock()
	done()
	release := host.Writing()
	other := nested.Writing()
	if host.moving.TryLock() {
		t.Fatal("a move could start while writes through the host and the nested registry held the files")
	}
	if !nested.moving.TryLock() {
		t.Fatal("a write through the nested registry took the nested lock instead of the host lock")
	}
	nested.moving.Unlock()
	release()
	if host.moving.TryLock() {
		t.Fatal("a move could start while a write through the nested registry still held the files")
	}
	other()
	if !host.moving.TryLock() {
		t.Fatal("the files stayed held after every write let go")
	}
	host.moving.Unlock()
	done = host.Moving()
	if host.moving.TryRLock() {
		t.Fatal("a write could start while a move through the host held the files")
	}
	done()
}

// probe leaves the files that lines leaves, and records for each call to Leaves whether a write could take the files hold at that point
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

// filesIn returns settings in a new settings folder, and the folder
func filesIn(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	return cfg, dir
}

// A delete through a nested registry removes the files while it holds them alone, so no write can start meanwhile, and an archive asks
// for no layout at all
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
		t.Fatalf("an archive asked for the layouts %d times", len(free))
	}
	nested.Deleted(ctx, cfg, []string{"s1"}, "delete", "s1")
	if !slices.Equal(free, []bool{false}) {
		t.Fatalf("a write could take the files hold while the delete removed the files: %v", free)
	}
	absent(t, filepath.Join(top, "s1.jsonl"))
	// The delete let go of the files
	host.Writing()()
}

// A delete waits for a write that holds the files, and then removes the file that the write left for the deleted session. The test lets
// go only once the delete waits on the lock, and a delete that went ahead reports before that, so nothing waits on a clock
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
			t.Fatal("a delete removed the files while a write held them")
		default:
		}
		runtime.Gosched()
	}
	// The write lands its file under its hold, after the delete committed
	seed(t, top, "s1.jsonl", "s2.jsonl")
	release()
	<-deleted
	absent(t, filepath.Join(top, "s1.jsonl"))
	if got := remaining(t, top); !slices.Equal(got, []string{"s2.jsonl"}) {
		t.Fatalf("the delete of s1 left %v", got)
	}
}

// clearing is a store and its registrant. Its Clear removes the sessions it keeps through the registry that keeps it, the way a store
// does once a profile delete commits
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

// A profile delete removes the files of the sessions it cleared, the set-aside messages in the folder that every profile shares among
// them. Without a hold it holds the files alone while it removes them. Under the hold of an act it removes them inside that hold and never
// waits for it, which a second hold on the lock would do forever, and a hold that ended never passes for the one that holds the files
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
		t.Fatalf("a write could take the files hold while a profile delete removed the files: %v", free)
	}
	if got := remaining(t, top); !slices.Equal(got, []string{"s3.jsonl"}) {
		t.Fatalf("a profile delete left %v", got)
	}
	absent(t, divert)
	seed(t, top, "s1.jsonl")
	release := host.Freeze([]string{"a", "b"})
	if host.moving.TryRLock() {
		t.Fatal("a write could start while an act held the files")
	}
	cleared := make(chan error, 1)
	go func() { cleared <- host.Delete("a") }()
	for waiting := true; waiting; {
		select {
		case err = <-cleared:
			waiting = false
		default:
			if waitsOnLock("sync.RWMutex.Lock", "(*Registry).Cleared") {
				t.Fatal("a profile delete under the hold of its act waited for that hold")
			}
			runtime.Gosched()
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(free, []bool{false, false}) {
		t.Fatalf("the files hold of the act was not held while the profile delete removed the files: %v", free)
	}
	if got := remaining(t, top); !slices.Equal(got, []string{"s3.jsonl"}) {
		t.Fatalf("a profile delete under the hold left %v", got)
	}
	// A hold that ended passes for nothing: a delete that carries it holds the files alone, after the write that holds them now
	stale := host.frozen.Load()
	release()
	if host.frozen.Load() != nil {
		t.Fatal("the hold of the act stayed after its release")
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
			t.Fatal("a delete with a hold that ended went ahead while a write held the files")
		default:
		}
		runtime.Gosched()
	}
	writing()
	<-removed
	if got := remaining(t, top); len(got) != 0 {
		t.Fatalf("the delete of s3 left %v", got)
	}
}

// A function given to OnDeleted through a nested registry lands in the host registry and runs once for each delete, prune or profile
// delete that removed sessions, with the settings it was given and before the files of the removed sessions go. An archive, which only
// hides sessions, and a removal with no ids never run it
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
		// The removals below remove s1, s2 and s3 in that order, one each
		if _, err := os.Stat(filepath.Join(top, "s"+strconv.Itoa(len(heard))+".jsonl")); err != nil {
			t.Errorf("the files of the removed session went before the function for %s ran: %v", on.Profile(), err)
		}
	})
	if len(host.deleting) != 1 || len(nested.deleting) != 0 {
		t.Fatalf("the host registry keeps %d functions and the nested registry %d, want 1 and 0", len(host.deleting), len(nested.deleting))
	}
	seed(t, top, "s1.jsonl", "s2.jsonl", "s3.jsonl")
	ctx := context.Background()
	nested.Deleted(ctx, cfg.In("a"), []string{"s1"}, archived, "s1")
	nested.Deleted(ctx, cfg.In("a"), nil, "delete", "")
	host.Deleted(ctx, cfg.In("a"), []string{""}, "prune", "")
	nested.Cleared(ctx, cfg.In("a"), []string{""})
	if len(heard) != 0 {
		t.Fatalf("an archive or a removal with no ids ran the function for %v", heard)
	}
	nested.Deleted(ctx, cfg.In("a"), []string{"s1", ""}, "delete", "s1")
	host.Deleted(ctx, cfg.In("b"), []string{"s2"}, "prune", "")
	nested.Cleared(ctx, cfg.In("c"), []string{"s3", "s3"})
	if !slices.Equal(heard, []string{"a", "b", "c"}) {
		t.Fatalf("the function ran for the profiles %v, want a, b and c once each", heard)
	}
	if got := remaining(t, top); len(got) != 0 {
		t.Fatalf("the removals left %v", got)
	}
}

// A function given to OnMoved through a nested registry lands in the host registry and runs once for each move that carried sessions to
// another profile, after their files followed, with the two profiles and the moved ids, each once and sorted. A move with no ids never runs
// it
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
				t.Errorf("the file of %s was not on the profile %s when the function ran: %v", id, to, err)
			}
		}
	})
	if len(host.moves) != 1 || len(nested.moves) != 0 {
		t.Fatalf("the host registry keeps %d functions and the nested registry %d, want 1 and 0", len(host.moves), len(nested.moves))
	}
	seed(t, filepath.Join(cfg.ProfileDir("a"), "kept"), "s1.jsonl", "s2.jsonl")
	nested.Moved(cfg.In("a"), cfg.In("b"), nil)
	host.Moved(cfg.In("a"), cfg.In("b"), []string{""})
	if len(heard) != 0 {
		t.Fatalf("a move with no ids ran the function for %+v", heard)
	}
	nested.Moved(cfg.In("a"), cfg.In("b"), []string{"s2", "", "s1", "s2"})
	host.Moved(cfg.In("b"), cfg.In("c"), []string{"s1"})
	want := []move{{from: "a", to: "b", ids: []string{"s1", "s2"}}, {from: "b", to: "c", ids: []string{"s1"}}}
	if !slices.EqualFunc(heard, want, func(got, want move) bool {
		return got.from == want.from && got.to == want.to && slices.Equal(got.ids, want.ids)
	}) {
		t.Fatalf("the function heard %+v, want %+v", heard, want)
	}
	if got := remaining(t, filepath.Join(cfg.ProfileDir("b"), "kept")); !slices.Equal(got, []string{"s2.jsonl"}) {
		t.Fatalf("after both moves the profile b keeps %v", got)
	}
}
