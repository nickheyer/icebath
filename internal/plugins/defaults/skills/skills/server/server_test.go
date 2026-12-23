package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
)

// bundling returns the skills service over the test's own settings folder, with the skill notes in its profile and no slash command
// names that built-in commands use.
func bundling(t *testing.T) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	skillset := &skills.Registry{}
	folder := filepath.Join(skillset.Scope(cfg, "").Dir(), "notes")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte("---\nname: notes\ndescription: Keeps test notes.\n---\nBody.\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	none := func(*config.Config) skills.Taken { return func(string) bool { return false } }
	return &service{config: cfg, skills: skillset, taken: none, verbs: NewVerbs(nil, nil)}
}

// listed returns the bundles the service lists, failing the test when it cannot.
func listed(t *testing.T, s *service) []*skillsv1.Bundle {
	t.Helper()
	response, err := s.Bundles(context.Background(), &skillsv1.BundlesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetBundles()
}

// slugs returns the slash commands of bundles.
func slugs(bundles []*skillsv1.Bundle) []string {
	var out []string
	for _, b := range bundles {
		out = append(out, b.GetSlug())
	}
	return out
}

// TestSaveBundleRenamesInOneCall verifies that SaveBundle with rename_from moves a bundle to its new name and removes the old bundle in
// the same call, keeping what the bundle loads when the rename has an empty skill list.
func TestSaveBundleRenamesInOneCall(t *testing.T) {
	s := bundling(t)
	ctx := context.Background()
	if _, err := s.SaveBundle(ctx, &skillsv1.SaveBundleRequest{Name: "review", Skills: []string{"notes"}, Description: "Read the notes",
		Instruction: "Be brief."}); err != nil {
		t.Fatal(err)
	}
	renamed, err := s.SaveBundle(ctx, &skillsv1.SaveBundleRequest{Name: "Code Check", RenameFrom: "review"})
	if err != nil {
		t.Fatalf("SaveBundle renaming review to Code Check: %v", err)
	}
	b := renamed.GetBundle()
	if b.GetSlug() != "code-check" || b.GetName() != "Code Check" || !slices.Equal(b.GetSkills(), []string{"notes"}) ||
		b.GetDescription() != "Read the notes" || b.GetInstruction() != "Be brief." {
		t.Errorf("renamed bundle = %v, want code-check with what review loaded", b)
	}
	if got := slugs(listed(t, s)); !slices.Equal(got, []string{"code-check"}) {
		t.Errorf("bundles after the rename = %v, want only code-check", got)
	}
}

// TestSaveBundleRefusesACommandAThirdBundleHolds verifies that SaveBundle refuses a rename to a name with a slash command a third bundle
// already has with ALREADY_EXISTS, leaving every bundle unchanged, and answers a rename from a missing bundle with NOT_FOUND.
func TestSaveBundleRefusesACommandAThirdBundleHolds(t *testing.T) {
	s := bundling(t)
	ctx := context.Background()
	for _, name := range []string{"review", "triage"} {
		if _, err := s.SaveBundle(ctx, &skillsv1.SaveBundleRequest{Name: name, Skills: []string{"notes"}}); err != nil {
			t.Fatal(err)
		}
	}
	before := listed(t, s)
	_, err := s.SaveBundle(ctx, &skillsv1.SaveBundleRequest{Name: "Triage", RenameFrom: "review"})
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("rename onto /triage = %v, want ALREADY_EXISTS", err)
	}
	after := listed(t, s)
	if !slices.EqualFunc(before, after, func(a, b *skillsv1.Bundle) bool { return proto.Equal(a, b) }) {
		t.Errorf("a refused rename changed the bundles from %v to %v", before, after)
	}
	_, err = s.SaveBundle(ctx, &skillsv1.SaveBundleRequest{Name: "other", Skills: []string{"notes"}, RenameFrom: "nothing-here"})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("renaming a missing bundle = %v, want NOT_FOUND", err)
	}
	if got := slugs(listed(t, s)); !slices.Equal(got, []string{"review", "triage"}) {
		t.Errorf("bundles after renaming a missing bundle = %v, want review and triage", got)
	}
	if _, err := s.DeleteBundle(ctx, &skillsv1.DeleteBundleRequest{Name: "nothing-here"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("deleting a missing bundle = %v, want NOT_FOUND", err)
	}
	if _, err := s.SaveBundle(ctx, &skillsv1.SaveBundleRequest{Name: "empty"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("saving a bundle with no skills = %v, want INVALID_ARGUMENT", err)
	}
}

// TestABundleSaysWhenASkillHoldsItsCommand verifies that a bundle with the same slash command as a skill carries a note naming that
// skill.
func TestABundleSaysWhenASkillHoldsItsCommand(t *testing.T) {
	s := bundling(t)
	saved, err := s.SaveBundle(context.Background(), &skillsv1.SaveBundleRequest{Name: "Notes", Skills: []string{"notes"}})
	if err != nil {
		t.Fatal(err)
	}
	if note := saved.GetBundle().GetCommandNote(); note != "Slash command /notes conflicts with the skill notes" {
		t.Errorf("the command note on bundle Notes = %q, want it to mention the skill notes", note)
	}
}
