package fsx

import (
	"os"
	"path/filepath"
	"testing"
)

// Verify a dangling link outside a folder that names a new file inside it is covered by the folder, since a create through the link makes
// that file, while one naming a file elsewhere is not, and that Target follows a chain of links and a relative link from the folder the
// link is in.
func TestCoversADanglingLinkIntoAFolder(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "skills", "ops", "locked-skill")
	other := filepath.Join(dir, "other")
	outside := filepath.Join(dir, "tmp")
	for _, folder := range []string{root, other, outside} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	into, elsewhere := filepath.Join(outside, "d"), filepath.Join(outside, "e")
	if err := os.Symlink(filepath.Join(root, "new.md"), into); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(filepath.Join(other, "new.md"), elsewhere); err != nil {
		t.Fatal(err)
	}
	chained := filepath.Join(outside, "c")
	if err := os.Symlink("d", chained); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		want bool
	}{
		{into, true},
		{chained, true},
		{elsewhere, false},
		{filepath.Join(outside, "plain.md"), false},
	} {
		if got := Covers(c.path, root); got != c.want {
			t.Errorf("Covers(%s, %s) = %v, want %v", c.path, root, got, c.want)
		}
	}
	if got, want := Target(chained), filepath.Join(Resolved(root), "new.md"); got != want {
		t.Errorf("Target(%s) = %s, want %s", chained, got, want)
	}
	if got, want := Target(filepath.Join(outside, "plain.md")), filepath.Join(Resolved(outside), "plain.md"); got != want {
		t.Errorf("Target of a plain new file = %s, want %s", got, want)
	}
}

// Verify ".." after a link climbs from the link's target, as the kernel does, so a path through a link into the skills folder followed by
// ".." names the skills folder's own files.
func TestTargetClimbsFromALinksTarget(t *testing.T) {
	dir := t.TempDir()
	skills := filepath.Join(dir, "skills")
	if err := os.MkdirAll(filepath.Join(skills, "ops"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "o")
	if err := os.Symlink(filepath.Join(skills, "ops"), link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	sep := string(filepath.Separator)
	climbed := link + sep + ".." + sep + ".usage.json"
	if got, want := Target(climbed), filepath.Join(Resolved(skills), ".usage.json"); got != want {
		t.Errorf("Target(%s) = %s, want %s", climbed, got, want)
	}
	if !Covers(climbed, filepath.Join(skills, ".usage.json")) {
		t.Errorf("%s is not covered by the record it reaches", climbed)
	}
}

// Verify a placed path answers exactly what Covers answers, for the paths of the folder table and for each path against a placed root
// reused across them.
func TestPlaceAnswersWhatCoversAnswers(t *testing.T) {
	dir := t.TempDir()
	skills := filepath.Join(dir, "skills")
	root := filepath.Join(skills, "ops", "locked-skill")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(skills, ".usage.json")
	sep := string(filepath.Separator)
	paths := []string{root, filepath.Join(root, "SKILL.md"), filepath.Join(skills, "ops", "LOCKED-SKILL", "x"), skills + sep + "ops" + sep + "missing" +
		sep + ".." + sep + "locked-skill", root + sep + ".." + sep + "free-skill", filepath.Join(skills, ".USAGE.json"), record,
		filepath.Join(skills, "ops", "locked-skill-2"), filepath.Join(skills, "ops"), skills, "", filepath.VolumeName(dir) + sep}
	for _, base := range []string{root, record, skills, ""} {
		placed := Place(base)
		for _, path := range paths {
			if got, want := Place(path).In(placed), Covers(path, base); got != want {
				t.Errorf("Place(%q).In(Place(%q)) = %v, Covers = %v", path, base, got, want)
			}
		}
	}
}

// Verify Inspect reports a file's type, size and identity without following a final link, and that a hard link shares the identity and
// raises the link count.
func TestInspectReadsAnEntryWithoutFollowingALink(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.md")
	if err := os.WriteFile(file, []byte("body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	node, err := Inspect(file)
	if err != nil {
		t.Fatal(err)
	}
	if !node.Mode.IsRegular() || node.Size != 5 || node.Written == 0 {
		t.Errorf("Inspect(file) = %+v", node)
	}
	folder, err := Inspect(dir)
	if err != nil || !folder.Mode.IsDir() {
		t.Errorf("Inspect(dir) = %+v, %v", folder, err)
	}
	if _, err := Inspect(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
		t.Errorf("Inspect of a missing entry returned %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err == nil {
		if linked, err := Inspect(link); err != nil || linked.Mode&os.ModeSymlink == 0 {
			t.Errorf("Inspect(link) = %+v, %v, want the link itself", linked, err)
		}
	}
	hard := filepath.Join(dir, "hard.md")
	if err := os.Link(file, hard); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	first, err := Inspect(file)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Inspect(hard)
	if err != nil {
		t.Fatal(err)
	}
	if first.Inode != 0 && (!first.Same(second) || first.Links != 2) {
		t.Errorf("a hard link reads as %+v beside %+v, want one file with two links", second, first)
	}
	if first.Inode != 0 && first.Same(folder) {
		t.Error("a file and its folder read as one file")
	}
}
