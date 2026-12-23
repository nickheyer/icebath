package skills

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// shippedTree is a seeded source holding a newer demo skill, a new skill in a new category, and a new category description.
func shippedTree() fstest.MapFS {
	return fstest.MapFS{
		"demo/SKILL.md":            {Data: []byte("---\nname: demo\ndescription: v2\n---\nUpdated body.\n")},
		"group/fresh/SKILL.md":     {Data: []byte("---\nname: fresh\ndescription: new\n---\nFresh body.\n")},
		"group/fresh/docs/note.md": {Data: []byte("A note.\n")},
		"cat/DESCRIPTION.md":       {Data: []byte("A category.\n")},
	}
}

// shippedPlans returns the copies a sync of tree plans in s: updating the demo skill installed with origin, copying fresh, and
// describing cat.
func shippedPlans(s *Scope, tree fstest.MapFS, origin string) []planned {
	return []planned{
		{p: packaged{name: "demo", dir: "demo", tree: tree}, dest: filepath.Join(s.Dir(), "demo"), digest: treeHash(tree, "demo", false),
			origin: origin},
		{p: packaged{name: "fresh", dir: "group/fresh", tree: tree}, dest: filepath.Join(s.Dir(), "group", "fresh"),
			digest: treeHash(tree, "group/fresh", false)},
		{dest: filepath.Join(s.Dir(), "cat", "DESCRIPTION.md"), files: tree, file: "cat/DESCRIPTION.md"},
	}
}

// TestLandTakesEveryCopyOutWhenTheBatchFails verifies a batch that cannot reach the disk leaves the skills folder as it was: the update
// is put back from its backup, the new skill and the folders made for it are removed, the description is not left, the manifest is
// untouched, and the list of copies stays for mend, which then finds nothing to change.
func TestLandTakesEveryCopyOutWhenTheBatchFails(t *testing.T) {
	s := testScope(t)
	const before = "---\nname: demo\ndescription: v1\n---\nOriginal body.\n"
	demo := filepath.Join(s.Dir(), "demo")
	putText(t, filepath.Join(demo, "SKILL.md"), before)
	origin := dirHash(demo)
	manifest := map[string]string{"demo": origin}
	// A canceled context fails the batch's first flush, after every copy is staged and the update's backup set aside.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tidy, err := s.land(ctx, &Synced{}, manifest, shippedPlans(s, shippedTree(), origin))
	if !errors.Is(err, context.Canceled) || tidy {
		t.Fatalf("land with a canceled context = %t, %v, want the cancellation", tidy, err)
	}
	if got := fileText(t, filepath.Join(demo, "SKILL.md")); got != before {
		t.Errorf("demo after the failed batch = %q, want %q", got, before)
	}
	for _, gone := range []string{backupOf(demo), filepath.Join(s.Dir(), "group"), filepath.Join(s.Dir(), "cat")} {
		if fsx.Lexists(gone) {
			t.Errorf("%s was left behind by the failed batch", gone)
		}
	}
	if len(manifest) != 1 || manifest["demo"] != origin {
		t.Errorf("manifest after the failed batch = %v, want only the origin of demo", manifest)
	}
	if !fsx.Lexists(s.copyingPath()) {
		t.Fatal("the list of copies was removed although the batch failed")
	}
	if _, err := s.mend(); err != nil {
		t.Fatalf("mend after the failed batch: %v", err)
	}
	if got := fileText(t, filepath.Join(demo, "SKILL.md")); got != before || fsx.Lexists(s.copyingPath()) {
		t.Errorf("mend left demo as %q and the list on the disk: %t", got, fsx.Lexists(s.copyingPath()))
	}
}

// TestTakingOutPlacedCopiesRestoresTheFolder verifies taking out copies whose files all reached their places, newest first as land
// does, puts the previous copy back over the new one, removes the new skill and description, and removes the folders made for them.
func TestTakingOutPlacedCopiesRestoresTheFolder(t *testing.T) {
	s := testScope(t)
	demo := filepath.Join(s.Dir(), "demo")
	putText(t, filepath.Join(backupOf(demo), "SKILL.md"), "old\n")
	putText(t, filepath.Join(demo, "SKILL.md"), "new\n")
	putText(t, filepath.Join(demo, "extra.md"), "added by the new copy\n")
	group := filepath.Join(s.Dir(), "group")
	fresh := filepath.Join(group, "fresh")
	putText(t, filepath.Join(fresh, "SKILL.md"), "fresh\n")
	category := filepath.Join(s.Dir(), "cat")
	description := filepath.Join(category, "DESCRIPTION.md")
	putText(t, description, "A category.\n")
	landings := []stagedCopy{
		{planned: planned{dest: demo}, aside: backupOf(demo)},
		{planned: planned{dest: fresh}, own: true, made: []string{group}},
		{planned: planned{dest: description, file: "cat/DESCRIPTION.md"}, made: []string{category}},
	}

	for _, l := range slices.Backward(landings) {
		if err := s.takeOut(l); err != nil {
			t.Fatalf("takeOut(%s) = %v", l.dest, err)
		}
	}
	if got := fileText(t, filepath.Join(demo, "SKILL.md")); got != "old\n" {
		t.Errorf("demo after taking the update out = %q, want the previous copy", got)
	}
	for _, gone := range []string{filepath.Join(demo, "extra.md"), backupOf(demo), group, category} {
		if fsx.Lexists(gone) {
			t.Errorf("%s was left behind", gone)
		}
	}
}

// TestLandKeepsAnEarlierListAndSparesADescriptionInPlace verifies land keeps the copies an earlier round of the sync left on the list,
// adds its own, lands a new skill, and leaves a description that appeared after it was planned as it is and off the list.
func TestLandKeepsAnEarlierListAndSparesADescriptionInPlace(t *testing.T) {
	s := testScope(t)
	description := filepath.Join(s.Dir(), "cat", "DESCRIPTION.md")
	putText(t, description, "Mine.\n")
	if err := s.startCopying([]copying{{Kind: copyingSkill, Name: "stuck", Path: "stuck", Digest: "digest-a"}}); err != nil {
		t.Fatal(err)
	}
	tree := shippedTree()
	manifest := map[string]string{}
	result := &Synced{}

	tidy, err := s.land(context.Background(), result, manifest, shippedPlans(s, tree, "")[1:])
	if err != nil || !tidy {
		t.Fatalf("land = %t, %v, want a tidy landing", tidy, err)
	}
	if got := fileText(t, description); got != "Mine.\n" {
		t.Errorf("description in place = %q, want it left as it was", got)
	}
	if got := fileText(t, filepath.Join(s.Dir(), "group", "fresh", "docs", "note.md")); got != "A note.\n" {
		t.Errorf("fresh note = %q", got)
	}
	if manifest["fresh"] != treeHash(tree, "group/fresh", false) || !slices.Equal(result.Copied, []string{"fresh"}) {
		t.Errorf("manifest %v and copied %v after landing fresh", manifest, result.Copied)
	}
	var paths []string
	for _, c := range s.copies() {
		paths = append(paths, c.Path)
	}
	if !slices.Equal(paths, []string{"stuck", "group/fresh"}) {
		t.Errorf("list of copies = %v, want the earlier round's entry and fresh", paths)
	}
}

// TestLandTakesOutACopyThatCannotBeStaged verifies a new skill whose files cannot be read is reported and removed with the folder made
// for it, while the landing stays tidy.
func TestLandTakesOutACopyThatCannotBeStaged(t *testing.T) {
	s := testScope(t)
	if err := os.MkdirAll(s.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	result := &Synced{}
	plans := []planned{{p: packaged{name: "ghost", dir: "nowhere/ghost", tree: shippedTree()}, dest: filepath.Join(s.Dir(), "nowhere", "ghost"),
		digest: "digest-b"}}

	tidy, err := s.land(context.Background(), result, map[string]string{}, plans)
	if err != nil || !tidy {
		t.Fatalf("land = %t, %v, want a tidy landing", tidy, err)
	}
	if fsx.Lexists(filepath.Join(s.Dir(), "nowhere")) {
		t.Error("the folder made for the failed copy was left behind")
	}
	if len(result.Problems) != 1 || !strings.Contains(result.Problems[0], "ghost could not be copied") || len(result.Copied) != 0 {
		t.Errorf("problems %v and copied %v, want the failed copy reported", result.Problems, result.Copied)
	}
}
