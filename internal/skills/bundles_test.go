package skills

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// savedBundle saves a bundle through s and fails the test when it cannot.
func savedBundle(t *testing.T, s *Scope, save Saving) Bundle {
	t.Helper()
	b, err := s.SaveBundle(context.Background(), save)
	if err != nil {
		t.Fatalf("SaveBundle(%+v): %v", save, err)
	}
	return b
}

// bundleTexts returns the content of each file in the bundles folder of s by file name, leaving out the lock file.
func bundleTexts(t *testing.T, s *Scope) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(s.BundlesDir())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, entry := range entries {
		if entry.Name() == ".bundles.lock" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.BundlesDir(), entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = string(data)
	}
	return out
}

// TestRenamingABundleMovesItInOneStep verifies that a save with From writes the bundle under its new slash command and removes the
// old bundle in the same call, keeping the old bundle's skills, description and instruction when the rename has an empty skill list.
func TestRenamingABundleMovesItInOneStep(t *testing.T) {
	s := testScope(t)
	old := savedBundle(t, s, Saving{Name: "review", Skills: []string{"code-review", "security"}, Description: "Review a change",
		Instruction: "Be strict."})
	renamed := savedBundle(t, s, Saving{Name: "Code Check", From: "review"})
	if renamed.Slug != "code-check" || renamed.Name != "Code Check" || !slices.Equal(renamed.Skills, old.Skills) ||
		renamed.Description != "Review a change" || renamed.Instruction != "Be strict." {
		t.Fatalf("renamed bundle = %+v, want code-check with the skills, description and instruction of %+v", renamed, old)
	}
	if fsx.Exists(old.Path) {
		t.Errorf("the old bundle file %s is still there after the rename", old.Path)
	}
	bundles, err := s.Bundles()
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(bundles)); !slices.Equal(got, []string{"code-check"}) {
		t.Errorf("bundles after the rename = %v, want only code-check", got)
	}
	// A rename that gives skills saves them in the same step.
	again := savedBundle(t, s, Saving{Name: "triage", Skills: []string{"debugging"}, From: "code-check"})
	if again.Slug != "triage" || !slices.Equal(again.Skills, []string{"debugging"}) || again.Description != plainDescription(1) {
		t.Errorf("rename with skills = %+v, want triage loading debugging with the plain description", again)
	}
	if _, ok, _ := s.Bundle("code-check"); ok {
		t.Error("code-check is still a bundle after it was renamed to triage")
	}
}

// TestARenameKeepsItsFileWhenTheCommandStays verifies that renaming a bundle to a name with the same slash command rewrites its own
// file instead of refusing the name as taken.
func TestARenameKeepsItsFileWhenTheCommandStays(t *testing.T) {
	s := testScope(t)
	old := savedBundle(t, s, Saving{Name: "review", Skills: []string{"code-review"}})
	renamed := savedBundle(t, s, Saving{Name: "Review", From: "review"})
	if renamed.Path != old.Path || renamed.Name != "Review" || renamed.Slug != "review" {
		t.Fatalf("renamed bundle = %+v, want Review in %s", renamed, old.Path)
	}
	if got := bundleTexts(t, s); len(got) != 1 {
		t.Errorf("bundles folder holds %v, want one file", slices.Sorted(maps.Keys(got)))
	}
}

// TestARenameOntoAnotherBundlesCommandChangesNothing verifies that a rename to a name with a slash command a third bundle already has
// is refused as already existing and leaves every bundle file unchanged, and that with Overwrite the rename replaces the third bundle
// and removes the renamed bundle.
func TestARenameOntoAnotherBundlesCommandChangesNothing(t *testing.T) {
	s := testScope(t)
	old := savedBundle(t, s, Saving{Name: "review", Skills: []string{"code-review"}})
	third := savedBundle(t, s, Saving{Name: "Ship It", Skills: []string{"release"}})
	before := bundleTexts(t, s)
	_, err := s.SaveBundle(context.Background(), Saving{Name: "ship_it", From: "review"})
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("rename onto /ship-it = %v, want an error that is fs.ErrExist", err)
	}
	if after := bundleTexts(t, s); !maps.Equal(after, before) {
		t.Errorf("a refused rename changed the bundles folder from %v to %v", before, after)
	}
	replaced := savedBundle(t, s, Saving{Name: "ship_it", From: "review", Overwrite: true})
	if replaced.Path != third.Path || !slices.Equal(replaced.Skills, old.Skills) || fsx.Exists(old.Path) {
		t.Errorf("rename with overwrite = %+v, old file kept %v, want %s to load code-review and review gone", replaced,
			fsx.Exists(old.Path), third.Path)
	}
}

// TestRenamingAMissingBundleIsNotFound verifies that a rename from a bundle that does not exist fails as fs.ErrNotExist and saves
// nothing.
func TestRenamingAMissingBundleIsNotFound(t *testing.T) {
	s := testScope(t)
	savedBundle(t, s, Saving{Name: "review", Skills: []string{"code-review"}})
	before := bundleTexts(t, s)
	_, err := s.SaveBundle(context.Background(), Saving{Name: "triage", Skills: []string{"debugging"}, From: "nothing-here"})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("rename from a missing bundle = %v, want an error that is fs.ErrNotExist", err)
	}
	if after := bundleTexts(t, s); !maps.Equal(after, before) {
		t.Errorf("a rename from a missing bundle changed the bundles folder from %v to %v", before, after)
	}
}

// TestSavingATakenNameNeedsOverwrite verifies that a new bundle with a slash command another bundle already has is refused as already
// existing unless Overwrite is set, and that deleting a bundle by its slash command removes its file and then reports it missing.
func TestSavingATakenNameNeedsOverwrite(t *testing.T) {
	s := testScope(t)
	first := savedBundle(t, s, Saving{Name: "review", Skills: []string{"code-review"}})
	if _, err := s.SaveBundle(context.Background(), Saving{Name: "Review", Skills: []string{"security"}}); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("saving a taken name = %v, want an error that is fs.ErrExist", err)
	}
	replaced := savedBundle(t, s, Saving{Name: "Review", Skills: []string{"security"}, Overwrite: true})
	if replaced.Path != first.Path || !slices.Equal(replaced.Skills, []string{"security"}) {
		t.Errorf("overwrite = %+v, want %s to load security", replaced, first.Path)
	}
	path, err := s.DeleteBundle(context.Background(), "REVIEW")
	if err != nil || path != first.Path || fsx.Exists(first.Path) {
		t.Fatalf("DeleteBundle = %q, %v, file kept %v, want %s removed", path, err, fsx.Exists(first.Path), first.Path)
	}
	if _, err := s.DeleteBundle(context.Background(), "review"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("deleting a deleted bundle = %v, want an error that is fs.ErrNotExist", err)
	}
}
