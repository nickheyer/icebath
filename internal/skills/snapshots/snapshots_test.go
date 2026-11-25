package snapshots

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Moment the snapshots of these cases are taken at
var noon = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

// Writes the files of a tree, slash separated paths to their text
func plant(t *testing.T, tree string, files map[string]string) {
	t.Helper()
	for rel, text := range files {
		p := filepath.Join(tree, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The files of a tree as text, everything snapshots leave out included
func everything(t *testing.T, tree string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(tree, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(tree, p)
			data, _ := os.ReadFile(p)
			out[filepath.ToSlash(rel)] = string(data)
		}
		return nil
	})
	return out
}

func text(files map[string][]byte) map[string]string {
	out := map[string]string{}
	for p, data := range files {
		out[p] = string(data)
	}
	return out
}

// A skills tree: two skills, the usage records, and what snapshots leave out
func tree(t *testing.T) string {
	dir := filepath.Join(t.TempDir(), "skills")
	plant(t, dir, map[string]string{
		"devops/deploy/SKILL.md":              "---\nname: deploy\n---\nship it\n",
		"devops/deploy/scripts/run.sh":        "echo run\n",
		"devops/deploy/node_modules/lib/x.js": "module",
		"notes/SKILL.md":                      "---\nname: notes\n---\nold line\n",
		".usage.json":                         `{"notes":{"use_count":2}}`,
		".archive/old/SKILL.md":               "archived",
		".hub/lock.json":                      "{}",
		".locks/a.lock":                       "",
		".curator_ledger.jsonl":               "{}\n",
	})
	return dir
}

// What a snapshot of the tree above holds
var held = map[string]string{
	"devops/deploy/SKILL.md":       "---\nname: deploy\n---\nship it\n",
	"devops/deploy/scripts/run.sh": "echo run\n",
	"notes/SKILL.md":               "---\nname: notes\n---\nold line\n",
	".usage.json":                  `{"notes":{"use_count":2}}`,
}

func TestASnapshotTaken(t *testing.T) {
	skills := tree(t)
	store := Store{Dir: filepath.Join(filepath.Dir(skills), ".curator_backups")}
	snap, err := store.Take(skills, "Before curator run abc", "abc", noon)
	if err != nil {
		t.Fatal(err)
	}
	if snap.ID != "2026-11-30T12-00-00Z" || snap.SkillFiles != 2 || snap.Archive != Archive || snap.Run != "abc" || snap.Bytes <= 0 ||
		!snap.Created.Equal(noon) || snap.Dir != filepath.Join(store.Dir, snap.ID) {
		t.Fatalf("snapshot %+v", snap)
	}
	data, err := os.ReadFile(filepath.Join(snap.Dir, Manifest))
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"id": snap.ID, "reason": "Before curator run abc", "archive": "skills.tar.gz", "skill_files": 2.0} {
		if manifest[key] != want {
			t.Errorf("manifest %s is %v, want %v: %s", key, manifest[key], want, data)
		}
	}
	for _, key := range []string{"created_at", "archive_bytes"} {
		if _, ok := manifest[key]; !ok {
			t.Errorf("the manifest lacks alpha's %q", key)
		}
	}
	files, err := Files(snap)
	if err != nil || !maps.Equal(text(files), held) {
		t.Fatalf("held %v, %v", slices.Sorted(maps.Keys(files)), err)
	}
	again, err := store.Take(skills, "again", "", noon)
	if err != nil || again.ID != "2026-11-30T12-00-00Z-01" {
		t.Fatalf("a second in the same second %+v, %v", again, err)
	}
	if got, err := store.Get(snap.ID); err != nil || got.Reason != snap.Reason || got.Run != "abc" {
		t.Fatalf("read back %+v, %v", got, err)
	}
	if _, err := store.Take(filepath.Join(t.TempDir(), "none"), "x", "", noon); !errors.Is(err, ErrNoTree) {
		t.Fatalf("a tree that is not there: %v", err)
	}
	if _, err := store.Get("../" + snap.ID); !errors.Is(err, ErrGone) {
		t.Fatalf("a name that leaves the folder reads %v", err)
	}
}

func TestASnapshotComparedWithTheTree(t *testing.T) {
	skills := tree(t)
	store := Store{Dir: filepath.Join(filepath.Dir(skills), ".curator_backups")}
	snap, err := store.Take(skills, "before", "", noon)
	if err != nil {
		t.Fatal(err)
	}
	plant(t, skills, map[string]string{"notes/SKILL.md": "---\nname: notes\n---\nnew line\n", "fresh/SKILL.md": "made\n"})
	os.Remove(filepath.Join(skills, "devops", "deploy", "scripts", "run.sh"))
	before, err := Files(snap)
	if err != nil {
		t.Fatal(err)
	}
	after, err := TreeFiles(skills)
	if err != nil {
		t.Fatal(err)
	}
	changes := Compare(before, after)
	var said []string
	for _, c := range changes {
		said = append(said, c.Kind+" "+c.Path)
	}
	if !slices.Equal(said, []string{"removed devops/deploy/scripts/run.sh", "added fresh/SKILL.md", "changed notes/SKILL.md"}) {
		t.Fatalf("changes %v", said)
	}
	if d := changes[2].Diff; !strings.Contains(d, "-old line") || !strings.Contains(d, "+new line") || !strings.Contains(d, "notes/SKILL.md") {
		t.Fatalf("diff %q", d)
	}
	if len(Compare(before, before)) != 0 {
		t.Fatal("a copy differs from itself")
	}
}

func TestASnapshotRestored(t *testing.T) {
	skills := tree(t)
	store := Store{Dir: filepath.Join(filepath.Dir(skills), ".curator_backups")}
	snap, err := store.Take(skills, "before", "", noon)
	if err != nil {
		t.Fatal(err)
	}
	plant(t, skills, map[string]string{"notes/SKILL.md": "changed", "fresh/SKILL.md": "made\n", ".archive/notes/SKILL.md": "archived since"})
	os.RemoveAll(filepath.Join(skills, "devops", "deploy", "scripts"))
	// One skill: its folder as the snapshot holds it, the rest of the tree as it is
	if err := store.Restore(snap, skills, "notes"); err != nil {
		t.Fatal(err)
	}
	now := everything(t, skills)
	if now["notes/SKILL.md"] != held["notes/SKILL.md"] || now["fresh/SKILL.md"] != "made\n" || now["devops/deploy/scripts/run.sh"] != "" {
		t.Fatalf("after one skill: %v", now)
	}
	if err := store.Restore(snap, skills, "nothing/here"); !errors.Is(err, ErrNoFolder) {
		t.Fatalf("a folder the snapshot does not hold: %v", err)
	}
	if err := store.Restore(snap, skills, "../outside"); !errors.Is(err, ErrNoFolder) {
		t.Fatalf("a folder outside the tree: %v", err)
	}
	// A skill made since: the snapshot had none there, so putting it back takes it out
	if err := store.Restore(snap, skills, "fresh"); err != nil {
		t.Fatal(err)
	}
	if _, made := everything(t, skills)["fresh/SKILL.md"]; made {
		t.Fatal("a skill made since the snapshot stayed")
	}
	plant(t, skills, map[string]string{"fresh/SKILL.md": "made\n"})
	// The whole tree: as the snapshot holds it, what snapshots leave out untouched, a tool's own folder kept where its skill still is
	if err := store.Restore(snap, skills, ""); err != nil {
		t.Fatal(err)
	}
	now = everything(t, skills)
	want := maps.Clone(held)
	maps.Copy(want, map[string]string{"devops/deploy/node_modules/lib/x.js": "module", ".archive/old/SKILL.md": "archived",
		".archive/notes/SKILL.md": "archived since", ".hub/lock.json": "{}", ".locks/a.lock": "", ".curator_ledger.jsonl": "{}\n"})
	if !maps.Equal(now, want) {
		t.Fatalf("after the whole tree:\n%v\nwant\n%v", now, want)
	}
	if entries, _ := os.ReadDir(store.Dir); len(entries) != 1 {
		t.Fatalf("a restore left %d entries beside the snapshot", len(entries))
	}
}

func TestASnapshotThatEscapesIsRefused(t *testing.T) {
	skills := tree(t)
	store := Store{Dir: filepath.Join(filepath.Dir(skills), ".curator_backups")}
	snap, err := store.Take(skills, "before", "", noon)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(snap.Dir, Archive))
	if err != nil {
		t.Fatal(err)
	}
	zipped := gzip.NewWriter(f)
	w := tar.NewWriter(zipped)
	w.WriteHeader(&tar.Header{Name: "../evil", Mode: 0o644, Typeflag: tar.TypeReg, Size: 4})
	w.Write([]byte("evil"))
	w.Close()
	zipped.Close()
	f.Close()
	before := everything(t, skills)
	if err := store.Restore(snap, skills, ""); err == nil {
		t.Fatal("a member outside the tree was put back")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(skills), "evil")); err == nil || !maps.Equal(everything(t, skills), before) {
		t.Fatal("the tree changed under a refused restore")
	}
}

func TestAMemberBelowALinkIsRefused(t *testing.T) {
	skills := tree(t)
	store := Store{Dir: filepath.Join(filepath.Dir(skills), ".curator_backups")}
	snap, err := store.Take(skills, "before", "", noon)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(snap.Dir, Archive))
	if err != nil {
		t.Fatal(err)
	}
	zipped := gzip.NewWriter(f)
	w := tar.NewWriter(zipped)
	w.WriteHeader(&tar.Header{Name: "out", Linkname: filepath.Dir(skills), Mode: 0o777, Typeflag: tar.TypeSymlink})
	w.WriteHeader(&tar.Header{Name: "out/evil", Mode: 0o644, Typeflag: tar.TypeReg, Size: 4})
	w.Write([]byte("evil"))
	w.Close()
	zipped.Close()
	f.Close()
	before := everything(t, skills)
	if err := store.Restore(snap, skills, ""); err == nil {
		t.Fatal("a member below a link was put back")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(skills), "evil")); err == nil || !maps.Equal(everything(t, skills), before) {
		t.Fatal("the tree changed under a refused restore")
	}
}

func TestLinksAndWhatSnapshotsLeaveOutComeBack(t *testing.T) {
	skills := tree(t)
	plant(t, skills, map[string]string{"devops/deploy/.locks/held.lock": "held"})
	link := filepath.Join(skills, "devops", "deploy", "run")
	if err := os.Symlink(filepath.Join("scripts", "run.sh"), link); err != nil {
		t.Skip("links can't be made here: ", err)
	}
	store := Store{Dir: filepath.Join(filepath.Dir(skills), ".curator_backups")}
	snap, err := store.Take(skills, "before", "", noon)
	if err != nil {
		t.Fatal(err)
	}
	if files, err := Files(snap); err != nil || !maps.Equal(text(files), held) {
		t.Fatalf("held %v, %v: a link or a lock read as a file", slices.Sorted(maps.Keys(files)), err)
	}
	for _, folder := range []string{"devops/deploy", ""} {
		os.Remove(link)
		if err := store.Restore(snap, skills, folder); err != nil {
			t.Fatalf("restoring %q: %v", folder, err)
		}
		if target, err := os.Readlink(link); err != nil || target != filepath.Join("scripts", "run.sh") {
			t.Fatalf("restoring %q, the link reads %q, %v", folder, target, err)
		}
		now := everything(t, skills)
		if now["devops/deploy/.locks/held.lock"] != "held" || now["devops/deploy/node_modules/lib/x.js"] != "module" {
			t.Fatalf("restoring %q lost what snapshots leave out: %v", folder, now)
		}
	}
	if entries, _ := os.ReadDir(store.Dir); len(entries) != 1 {
		t.Fatalf("the restores left %d entries beside the snapshot", len(entries))
	}
}

func TestSnapshotsPruned(t *testing.T) {
	skills := tree(t)
	store := Store{Dir: filepath.Join(filepath.Dir(skills), ".curator_backups")}
	var ids []string
	for i := range 4 {
		snap, err := store.Take(skills, "run", "", noon.Add(time.Duration(i)*24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, snap.ID)
	}
	os.MkdirAll(filepath.Join(store.Dir, "blobs"), 0o700)
	os.MkdirAll(filepath.Join(store.Dir, stagingPrefix+"left"), 0o700)
	listed, err := store.List()
	if err != nil || len(listed) != 4 || listed[0].ID != ids[3] || listed[3].ID != ids[0] {
		t.Fatalf("listed %v, %v", listed, err)
	}
	removed, err := store.Prune(2, 0, noon, map[string]bool{ids[0]: true})
	if err != nil || !slices.Equal(removed, []string{ids[1]}) {
		t.Fatalf("pruned %v, %v: the protected one kept", removed, err)
	}
	if !fileExists(filepath.Join(store.Dir, "blobs")) || fileExists(filepath.Join(store.Dir, stagingPrefix+"left")) {
		t.Fatal("pruning took the blobs or left a staging folder")
	}
	removed, err = store.Prune(10, 36*time.Hour, noon.Add(4*24*time.Hour), nil)
	if err != nil || !slices.Equal(removed, []string{ids[0], ids[2]}) {
		t.Fatalf("pruned by age %v, %v", removed, err)
	}
	removed, _ = store.Prune(1, time.Hour, noon.Add(30*24*time.Hour), nil)
	if listed, _ := store.List(); len(removed) != 0 || len(listed) != 1 || listed[0].ID != ids[3] {
		t.Fatalf("the newest is not kept whatever its age: removed %v", removed)
	}
	if err := store.Remove(ids[3]); err != nil || fileExists(filepath.Join(store.Dir, ids[3])) {
		t.Fatalf("remove %v", err)
	}
	if err := store.Remove(ids[3]); !errors.Is(err, ErrGone) {
		t.Fatalf("removed twice: %v", err)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
