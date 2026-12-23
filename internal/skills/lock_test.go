package skills

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// testScope creates a Scope backed by a fresh profile with default skills config.
func testScope(t *testing.T) *Scope {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return &Scope{registry: &Registry{}, Config: cfg}
}

// testSkill creates a skill directory under root/rel with the declared name and returns its path.
func testSkill(t *testing.T, root, rel, declared string) string {
	t.Helper()
	dir := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	for file, text := range map[string]string{
		"SKILL.md":           "---\nname: " + declared + "\ndescription: Keeps notes.\n---\nBody.\n",
		"references/head.md": "# Notes\n\nKeep this.\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(file)), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// lockedSkills populates three test skills with locked-skill locked.
func lockedSkills(t *testing.T) *Scope {
	t.Helper()
	s := testScope(t)
	testSkill(t, s.Dir(), "ops/locked-skill", "locked-skill")
	testSkill(t, s.Dir(), "ops/free-skill", "free-skill")
	testSkill(t, s.Dir(), "training/accelerate", "huggingface-accelerate")
	if err := s.SetLocked(context.Background(), "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	return s
}

// refusedFor reports whether result is a lock refusal containing text.
func refusedFor(result Result, text string) bool {
	locked, _ := result["_locked"].(bool)
	return result != nil && !result.OK() && locked && strings.Contains(result.Text("error"), text)
}

// Verify unreadable or non-object .usage.json files fail closed across all skills without overwriting the file.
func TestDamagedLockRecordRefusesEverySkill(t *testing.T) {
	ctx := context.Background()
	for label, damage := range map[string]string{"truncated": `{"locked-skill": `, "list": "[]", "null": "null", "text": `"x"`,
		"number": "5", "empty": "", "wrong kind": `{"free-skill": {"use_count": "many"}}`} {
		t.Run(label, func(t *testing.T) {
			s := lockedSkills(t)
			record := filepath.Join(s.Dir(), ".usage.json")
			if err := os.WriteFile(record, []byte(damage), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Usage(); err == nil {
				t.Fatal("damaged lock file parsed without error")
			}
			for _, name := range []string{"free-skill", "locked-skill", "ops/free-skill", "huggingface-accelerate"} {
				for _, review := range []context.Context{ctx, Review(ctx)} {
					if got := s.preflight(review, "patch", name); !refusedFor(got, "cannot be read") {
						t.Fatalf("patch of %s over damaged lock file returned %v", name, got)
					}
				}
			}
			if got := s.preflight(ctx, "delete", "free-skill"); !refusedFor(got, "lock record is damaged") {
				t.Fatalf("delete over damaged lock file returned %v", got)
			}
			if got := s.preflight(ctx, "create", "brand-new"); got != nil {
				t.Fatalf("create over damaged lock file returned %v", got)
			}
			roots, err := s.LockedRoots()
			if err == nil {
				t.Fatal("LockedRoots succeeded on damaged lock file")
			}
			for _, dir := range []string{filepath.Join(s.Dir(), "ops", "locked-skill"), filepath.Join(s.Dir(), "ops", "free-skill"),
				filepath.Join(s.Dir(), "training", "accelerate")} {
				if _, ok := roots[fsx.Resolved(dir)]; !ok || len(roots) != 3 {
					t.Fatalf("LockedRoots over a damaged lock file = %v, want all three skill folders", roots)
				}
			}
			before, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			for what, err := range map[string]error{"a view": s.Viewed(ctx, "free-skill"), "a use": s.Used(ctx, "free-skill"),
				"a lock": s.SetLocked(ctx, "free-skill", true), "an unlock": s.SetLocked(ctx, "locked-skill", false),
				"a drop": s.drop(ctx, "free-skill")} {
				if err == nil {
					t.Fatalf("%s overwrote damaged lock file", what)
				}
			}
			if after, err := os.ReadFile(record); err != nil || !bytes.Equal(after, before) {
				t.Fatalf("damaged lock file changed to %q, %v", after, err)
			}
			// Repairing the record restores per-skill guards.
			if err := os.WriteFile(record, []byte(`{"locked-skill": {"locked": true}}`), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := s.preflight(ctx, "patch", "free-skill"); got != nil {
				t.Fatalf("patch of unlocked skill after repair returned %v", got)
			}
			if got := s.preflight(ctx, "patch", "locked-skill"); !refusedFor(got, LockRefusal("locked-skill")) {
				t.Fatalf("patch of locked skill after repair returned %v", got)
			}
		})
	}
}

// Verify UnreadableRefusal identifies the record, blocks edits, and appends the detail message.
func TestUnreadableRefusalSaysWhy(t *testing.T) {
	got := UnreadableRefusal("cannot read skill usage file x: unexpected end of JSON input")
	for _, want := range []string{"skills/.usage.json", "cannot be read", "refuses to change any of them", "lock record is damaged",
		"Cannot read skill usage file x: unexpected end of JSON input."} {
		if !strings.Contains(got, want) {
			t.Fatalf("UnreadableRefusal(%q) missing %q", got, want)
		}
	}
	if got := UnreadableRefusal(""); strings.HasSuffix(got, " ") {
		t.Fatalf("UnreadableRefusal(\"\") has trailing space: %q", got)
	}
}

// Verify readable lock files without locked entries allow edits and skip non-object entries.
func TestReadableLockRecordGuardsOnlyItsLocks(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if err := s.SetLocked(ctx, "locked-skill", false); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(s.Dir(), ".usage.json")
	for _, text := range []string{"{}", "\xef\xbb\xbf{}", ""} {
		if text == "" {
			if err := os.Remove(record); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(record, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"locked-skill", "free-skill", "accelerate"} {
			if got := s.preflight(ctx, "patch", name); got != nil {
				t.Fatalf("patch of %s with no locks returned %v", name, got)
			}
		}
		if roots, err := s.LockedRoots(); err != nil || len(roots) != 0 {
			t.Fatalf("LockedRoots with no locks = %v, %v", roots, err)
		}
	}
	// Non-object entries are ignored while valid lock entries remain readable.
	if err := os.WriteFile(record, []byte(`{"locked-skill": {"locked": true}, "odd": 5, "gone": null, "said": "x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	usage, err := s.Usage()
	if err != nil || len(usage) != 1 || !usage["locked-skill"].Locked {
		t.Fatalf("Usage with non-object entries = %v, %v", usage, err)
	}
	if got := s.preflight(ctx, "patch", "free-skill"); got != nil {
		t.Fatalf("patch of unlocked skill returned %v", got)
	}
}

// Verify locks stored under either folder name or declared name guard the skill under all aliases.
func TestLockFoundByEitherName(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if err := s.SetLocked(ctx, "huggingface-accelerate", true); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"accelerate", "training/accelerate", "huggingface-accelerate"} {
		if got := s.preflight(ctx, "edit", name); !refusedFor(got, "huggingface-accelerate") {
			t.Fatalf("edit of %s locked by declared name returned %v", name, got)
		}
	}
	if err := s.SetLocked(ctx, "huggingface-accelerate", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "accelerate", true); err != nil {
		t.Fatal(err)
	}
	if got := s.preflight(ctx, "write_file", "huggingface-accelerate"); !refusedFor(got, LockRefusal("accelerate")) {
		t.Fatalf("write_file of skill locked by folder name returned %v", got)
	}
	roots, err := s.LockedRoots()
	want := map[string]string{fsx.Resolved(filepath.Join(s.Dir(), "training", "accelerate")): "accelerate",
		fsx.Resolved(filepath.Join(s.Dir(), "ops", "locked-skill")): "locked-skill"}
	if err != nil || !maps.Equal(roots, want) {
		t.Fatalf("LockedRoots = %v, %v, want %v", roots, err, want)
	}
}

// Verify LockedRoots covers every folder of a locked skill across the profile, external and trusted project roots, by folder or declared
// name and shadowed copies included, and every skill folder with the read error when the lock record is damaged.
func TestLockedRootsCoverEveryFolderOfALockedSkill(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if roots, err := s.LockedRoots(); err != nil || len(roots) != 1 {
		t.Fatalf("LockedRoots with one lock = %v, %v", roots, err)
	}
	if err := s.SetLocked(ctx, "huggingface-accelerate", true); err != nil {
		t.Fatal(err)
	}
	shared := t.TempDir()
	testSkill(t, shared, "locked-skill", "locked-skill")
	testSkill(t, shared, "shared-free", "shared-free")
	if err := s.Config.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	testSkill(t, filepath.Join(project, ".icebath", "skills"), "shadow", "locked-skill")
	testSkill(t, filepath.Join(project, ".icebath", "skills"), "project-free", "project-free")
	if err := s.Config.Set(skillsconfig.TrustedProjectDirs, []any{project}); err != nil {
		t.Fatal(err)
	}
	s.Cwd = project
	want := map[string]string{
		fsx.Resolved(filepath.Join(s.Dir(), "ops", "locked-skill")):          "locked-skill",
		fsx.Resolved(filepath.Join(s.Dir(), "training", "accelerate")):       "huggingface-accelerate",
		fsx.Resolved(filepath.Join(shared, "locked-skill")):                  "locked-skill",
		fsx.Resolved(filepath.Join(project, ".icebath", "skills", "shadow")): "locked-skill",
	}
	roots, err := s.LockedRoots()
	if err != nil || !maps.Equal(roots, want) {
		t.Fatalf("LockedRoots = %v, %v, want %v", roots, err, want)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), ".usage.json"), []byte(`{"locked-skill": `), 0o644); err != nil {
		t.Fatal(err)
	}
	roots, err = s.LockedRoots()
	if err == nil {
		t.Fatal("LockedRoots read a damaged lock record without error")
	}
	for _, dir := range []string{filepath.Join(s.Dir(), "ops", "free-skill"), filepath.Join(shared, "shared-free"),
		filepath.Join(project, ".icebath", "skills", "project-free"), filepath.Join(s.Dir(), "ops", "locked-skill")} {
		if _, ok := roots[fsx.Resolved(dir)]; !ok {
			t.Errorf("LockedRoots over a damaged record left out %s: %v", dir, roots)
		}
	}
	if len(roots) != 7 {
		t.Fatalf("LockedRoots over a damaged record = %v, want all 7 skill folders", roots)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), ".usage.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if roots, err := s.LockedRoots(); err != nil || len(roots) != 0 {
		t.Fatalf("LockedRoots with no locks = %v, %v", roots, err)
	}
}

// Verify LockedRoots maps a copy of a locked skill in a trusted project other than the session's, found by folder name or declared name,
// and the folder a lock holds after the user archived the skill, whatever the working folder.
func TestLockedRootsCoverEveryTrustedProjectAndTheArchive(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	first, second := t.TempDir(), t.TempDir()
	for _, project := range []string{first, second} {
		if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	held := testSkill(t, filepath.Join(second, ".icebath", "skills"), "locked-skill", "locked-skill")
	declared := testSkill(t, filepath.Join(second, ".icebath", "skills"), "other-folder", "locked-skill")
	free := testSkill(t, filepath.Join(second, ".icebath", "skills"), "project-free", "project-free")
	if err := s.Config.Set(skillsconfig.TrustedProjectDirs, []any{first, second}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{first, ""} {
		s.Cwd = cwd
		roots, err := s.LockedRoots()
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{held, declared} {
			if roots[fsx.Resolved(dir)] != "locked-skill" {
				t.Errorf("from %q LockedRoots left out the copy at %s: %v", cwd, dir, roots)
			}
		}
		if _, ok := roots[fsx.Resolved(free)]; ok {
			t.Errorf("from %q LockedRoots mapped the unlocked %s", cwd, free)
		}
	}
	archived, err := s.Archive(ctx, "locked-skill")
	if err != nil {
		t.Fatal(err)
	}
	roots, err := s.LockedRoots()
	if err != nil || roots[fsx.Resolved(archived)] != "locked-skill" {
		t.Errorf("LockedRoots after the locked skill was archived = %v, %v, want %s mapped", roots, err, archived)
	}
}

// Verify Records names every bookkeeping file and folder the scope keeps at the top of the profile skills folder.
func TestRecordsNameEveryBookkeepingPath(t *testing.T) {
	s := testScope(t)
	records := Records()
	for _, p := range []string{s.usageFile(), s.usageFile() + ".lock", s.LogPath(), s.suppressedFile(), s.manifestPath(), lockPath(s.Dir()),
		s.skillLock("any-skill"), s.ArchiveDir()} {
		rel, err := filepath.Rel(s.Dir(), p)
		if err != nil || !filepath.IsLocal(rel) {
			t.Fatalf("bookkeeping path %s is outside the skills folder", p)
		}
		if top := strings.Split(filepath.ToSlash(rel), "/")[0]; !slices.Contains(records, top) {
			t.Errorf("Records() = %v leaves out %s", records, top)
		}
	}
}

// Verify LockedRoots over a damaged record maps every skill folder, found by folder name or declared name, a folder whose folder and
// declared names both belong to earlier folders included, while excluding archive and support subdirectories.
func TestLockedRootsNameEverySkillOverADamagedRecord(t *testing.T) {
	s := lockedSkills(t)
	testSkill(t, s.Dir(), ".archive/old-skill", "old-skill")
	testSkill(t, s.Dir(), "ops/free-skill/references/inner", "inner")
	testSkill(t, s.Dir(), "zz/free-skill", "second-free")
	testSkill(t, s.Dir(), "zz/locked-skill", "free-skill")
	if err := os.WriteFile(filepath.Join(s.Dir(), ".usage.json"), []byte(`{"locked-skill": `), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := s.LockedRoots()
	want := map[string]string{
		fsx.Resolved(filepath.Join(s.Dir(), "ops", "locked-skill")):    "locked-skill",
		fsx.Resolved(filepath.Join(s.Dir(), "ops", "free-skill")):      "free-skill",
		fsx.Resolved(filepath.Join(s.Dir(), "training", "accelerate")): "accelerate",
		fsx.Resolved(filepath.Join(s.Dir(), "zz", "free-skill")):       "free-skill",
		fsx.Resolved(filepath.Join(s.Dir(), "zz", "locked-skill")):     "locked-skill",
	}
	if err == nil || !maps.Equal(got, want) {
		t.Fatalf("LockedRoots over a damaged record = %v, %v, want %v", got, err, want)
	}
}

// loadsFrom returns the folder each loadable name of s loads from, links resolved.
func loadsFrom(s *Scope) map[string]string {
	out := map[string]string{}
	for _, e := range s.Loadable(false) {
		out[e.Load] = fsx.Resolved(e.Dir())
	}
	return out
}

// viewedFrom returns the folder skill_view loads name from, or the refusal when it loads none.
func viewedFrom(t *testing.T, s *Scope, name string) string {
	t.Helper()
	s.Peek = true
	view := s.View(context.Background(), name, "", false)
	if !view.OK() {
		return view.Text("error")
	}
	return fsx.Resolved(view.Text("skill_dir"))
}

// Verify a locked name loads only from the folders that held it when it was locked: a profile copy of a locked external skill, a copy
// declaring the name in another folder of the same root, a copy in a trusted project and a flat file of that name are all ignored, in the
// catalog and in skill_view, and unlocking lets the usual order decide again.
func TestLockedNameLoadsOnlyFromItsFolders(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	shared := t.TempDir()
	external := testSkill(t, shared, "shared-locked", "shared-locked")
	if err := s.Config.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "shared-locked", true); err != nil {
		t.Fatal(err)
	}
	record, err := s.Record("shared-locked")
	if err != nil || !slices.Equal(record.Holds, []string{fsx.Resolved(external)}) {
		t.Fatalf("Holds of a locked external skill = %v, %v, want its resolved folder", record.Holds, err)
	}
	if record, err := s.Record("locked-skill"); err != nil || !slices.Equal(record.Holds, []string{"skills/ops/locked-skill"}) {
		t.Fatalf("Holds of a locked profile skill = %v, %v, want its folder relative to the profile's home folder", record.Holds, err)
	}
	profileCopy := testSkill(t, s.Dir(), "shared-locked", "shared-locked")
	if err := os.WriteFile(filepath.Join(profileCopy, "SKILL.md"), []byte("---\nname: shared-locked\ndescription: Copy.\n---\nCopy.\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	sameRoot := testSkill(t, s.Dir(), "zz/other", "locked-skill")
	flat := filepath.Join(s.Dir(), "locked-skill.md")
	if err := os.WriteFile(flat, []byte("---\nname: locked-skill\ndescription: Flat.\n---\nFlat.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	locked := fsx.Resolved(filepath.Join(s.Dir(), "ops", "locked-skill"))
	loads := loadsFrom(s)
	if loads["shared-locked"] != fsx.Resolved(external) || loads["locked-skill"] != locked {
		t.Fatalf("locked names load from %s and %s, want %s and %s", loads["shared-locked"], loads["locked-skill"], external, locked)
	}
	for _, e := range s.catalog(true, true) {
		if dir := fsx.Resolved(e.Dir()); (dir == fsx.Resolved(profileCopy) || dir == fsx.Resolved(sameRoot)) && (e.Status != Shadowed || e.Load != "") {
			t.Errorf("copy %s of a locked skill is %s and loads as %q, want it ignored", dir, e.Status, e.Load)
		}
	}
	for name, want := range map[string]string{"shared-locked": fsx.Resolved(external), "locked-skill": locked} {
		if got := viewedFrom(t, s, name); got != want {
			t.Errorf("skill_view %s loads %s, want %s", name, got, want)
		}
	}
	if got := viewedFrom(t, s, "zz/other"); !strings.Contains(got, "copy of a locked skill") {
		t.Errorf("skill_view of a copy by its path = %q, want the copy refused", got)
	}
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	projected := testSkill(t, filepath.Join(project, ".icebath", "skills"), "locked-skill", "locked-skill")
	if err := s.Config.Set(skillsconfig.TrustedProjectDirs, []any{project}); err != nil {
		t.Fatal(err)
	}
	inProject := &Scope{registry: s.registry, Config: s.Config, Cwd: project}
	if got := loadsFrom(inProject)["locked-skill"]; got != locked {
		t.Errorf("in a trusted project, locked-skill loads from %s, want %s and not the project copy %s", got, locked, projected)
	}
	if got := viewedFrom(t, inProject, "locked-skill"); got != locked {
		t.Errorf("in a trusted project, skill_view locked-skill loads %s, want %s", got, locked)
	}
	if err := s.SetLocked(ctx, "shared-locked", false); err != nil {
		t.Fatal(err)
	}
	if record, err := s.Record("shared-locked"); err != nil || record.Holds != nil {
		t.Fatalf("Holds after unlocking = %v, %v, want none", record.Holds, err)
	}
	if got := loadsFrom(s)["shared-locked"]; got != fsx.Resolved(profileCopy) {
		t.Errorf("after unlocking, shared-locked loads from %s, want the profile copy %s", got, profileCopy)
	}
}

// Verify a lock set while a trusted project holds its own copy records that copy too, whatever the working folder, so it keeps loading
// first in that project, and that locking again takes in a copy the user made since.
func TestLockingRecordsTheFoldersOfEveryTrustedProject(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	projected := testSkill(t, filepath.Join(project, ".icebath", "skills"), "locked-skill", "locked-skill")
	if err := s.Config.Set(skillsconfig.TrustedProjectDirs, []any{project}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	record, err := s.Record("locked-skill")
	if want := []string{fsx.Resolved(projected), "skills/ops/locked-skill"}; err != nil || !slices.Equal(record.Holds, want) {
		t.Fatalf("Holds = %v, %v, want %v", record.Holds, err, want)
	}
	if got := loadsFrom(&Scope{registry: s.registry, Config: s.Config, Cwd: project})["locked-skill"]; got != fsx.Resolved(projected) {
		t.Errorf("in the trusted project, locked-skill loads from %s, want the project copy recorded at lock time", got)
	}
	later := testSkill(t, s.Dir(), "zz/later", "locked-skill")
	if got := loadsFrom(s)["locked-skill"]; got != fsx.Resolved(filepath.Join(s.Dir(), "ops", "locked-skill")) {
		t.Fatalf("a copy made after the lock took the name: %s", got)
	}
	if err := s.SetLocked(ctx, "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	if record, err := s.Record("locked-skill"); err != nil || !slices.Contains(record.Holds, "skills/zz/later") {
		t.Fatalf("Holds after locking again = %v, %v, want the later copy %s included", record.Holds, err, later)
	}
}

// Verify that while the lock record cannot be read no skill of one tier takes a shared name from a skill of another, in the catalog and
// in skill_view, so a new copy cannot replace a skill whose lock cannot be read.
func TestDamagedLockRecordLetsNoTierReplaceAnother(t *testing.T) {
	s := lockedSkills(t)
	shared := t.TempDir()
	testSkill(t, shared, "shared-skill", "shared-skill")
	if err := s.Config.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	testSkill(t, s.Dir(), "shared-skill", "shared-skill")
	if got := loadsFrom(s)["shared-skill"]; got != fsx.Resolved(filepath.Join(s.Dir(), "shared-skill")) {
		t.Fatalf("with a readable record, shared-skill loads from %s, want the profile folder", got)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), ".usage.json"), []byte(`{"locked-skill": `), 0o644); err != nil {
		t.Fatal(err)
	}
	s.registry.Forget()
	if got, ok := loadsFrom(s)["shared-skill"]; ok {
		t.Errorf("over a damaged record, shared-skill loads from %s, want no folder to take the name", got)
	}
	if got := loadsFrom(s)["free-skill"]; got != fsx.Resolved(filepath.Join(s.Dir(), "ops", "free-skill")) {
		t.Errorf("over a damaged record, a name only one folder holds loads from %q", got)
	}
	if got := viewedFrom(t, s, "shared-skill"); !strings.Contains(got, "lock record cannot be read") {
		t.Errorf("skill_view over a damaged record = %q, want the shared name refused", got)
	}
}

// Verify skill_manage refuses to create a skill under a locked name or with a SKILL.md declaring one, since the new folder would be a
// copy of the locked skill.
func TestCreateRefusesALockedName(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if got := s.preflight(ctx, "create", "locked-skill"); !refusedFor(got, LockRefusal("locked-skill")) {
		t.Fatalf("create under a locked name returned %v", got)
	}
	result, err := s.create(ctx, "new-skill", "---\nname: locked-skill\ndescription: Copy.\n---\nCopy.\n", nil)
	if err != nil || !refusedFor(result, LockRefusal("locked-skill")) {
		t.Fatalf("create declaring a locked name returned %v, %v", result, err)
	}
	if fsx.Exists(filepath.Join(s.Dir(), "new-skill")) {
		t.Fatal("a refused create left its folder behind")
	}
	if got := s.preflight(ctx, "create", "brand-new"); got != nil {
		t.Fatalf("create under a free name returned %v", got)
	}
}

// Verify archiving and restoring a locked skill moves the folders of its lock with it, so no copy takes the name while it is archived and
// the restored folder loads under it.
func TestArchivedLockedSkillKeepsItsName(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if _, err := s.Archive(ctx, "locked-skill"); err != nil {
		t.Fatal(err)
	}
	if record, err := s.Record("locked-skill"); err != nil || !slices.Equal(record.Holds, []string{"skills/.archive/locked-skill"}) {
		t.Fatalf("Holds of an archived locked skill = %v, %v", record.Holds, err)
	}
	testSkill(t, s.Dir(), "zz/copy", "locked-skill")
	if got, ok := loadsFrom(s)["locked-skill"]; ok {
		t.Fatalf("while the locked skill is archived, a copy loads under its name from %s", got)
	}
	dest, err := s.Restore(ctx, "locked-skill")
	if err != nil {
		t.Fatal(err)
	}
	if record, err := s.Record("locked-skill"); err != nil || !slices.Equal(record.Holds, []string{"skills/locked-skill"}) {
		t.Fatalf("Holds of a restored locked skill = %v, %v", record.Holds, err)
	}
	if got := loadsFrom(s)["locked-skill"]; got != fsx.Resolved(dest) {
		t.Errorf("the restored locked skill loads from %s, want %s", got, dest)
	}
}

// Verify a full snapshot restore keeps a lock or pin set since the snapshot, with the folders of the lock, even for a skill the snapshot
// has no record of.
func TestRestoredRecordsKeepLocksSetSince(t *testing.T) {
	restored := map[string]*Record{"old-skill": {State: StateActive, UseCount: 3}, "kept-skill": {State: StateActive}}
	current := map[string]*Record{
		"old-skill":  {State: StateActive, UseCount: 1, Locked: true, Holds: []string{"ops/old-skill"}},
		"new-skill":  {State: StateActive, Locked: true, Holds: []string{"ops/new-skill"}},
		"pin-skill":  {State: StateActive, Pinned: true},
		"used-skill": {State: StateActive, UseCount: 9},
		"kept-skill": {State: StateActive},
	}
	if !carry(restored, current) {
		t.Fatal("carry reported no change")
	}
	for name, want := range map[string]Record{
		"old-skill":  {State: StateActive, UseCount: 3, Locked: true, Holds: []string{"ops/old-skill"}},
		"new-skill":  {State: StateActive, Locked: true, Holds: []string{"ops/new-skill"}},
		"pin-skill":  {State: StateActive, Pinned: true},
		"kept-skill": {State: StateActive},
	} {
		if got := restored[name]; got == nil || !sameRecord(*got, want) {
			t.Errorf("restored %s = %+v, want %+v", name, got, want)
		}
	}
	if restored["used-skill"] != nil {
		t.Errorf("a record with only counts the snapshot lacked was carried: %+v", restored["used-skill"])
	}
	if carry(restored, current) {
		t.Error("carrying the same records again reported a change")
	}
}

// Verify HoldRecord holds the file lock every change to the lock record takes, until it is released.
func TestHoldRecordKeepsTheLockRecordLocked(t *testing.T) {
	s := testScope(t)
	release, err := HoldRecord(context.Background(), s.Config)
	if err != nil {
		t.Fatal(err)
	}
	if held, err := fsx.Locked(s.usageFile() + ".lock"); err != nil || !held {
		release()
		t.Fatalf("while HoldRecord is held the record lock reads %v, %v", held, err)
	}
	release()
	if held, err := fsx.Locked(s.usageFile() + ".lock"); err != nil || held {
		t.Fatalf("after release the record lock reads %v, %v", held, err)
	}
}

// Verify a lock whose folders are all gone still guards its name: a copy planted under it does not load and skill_view refuses it, while
// the locked folder moved unchanged into another external root loads under the name; and a skill locked while archived keeps its lock's
// folder when the user restores it, so a copy planted beside it stays shadowed.
func TestALockGuardsItsNameWhenItsFoldersAreGone(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	shared, other := t.TempDir(), t.TempDir()
	external := testSkill(t, shared, "shared-locked", "shared-locked")
	if err := s.Config.Set(skillsconfig.ExternalDirs, []any{shared, other}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "shared-locked", true); err != nil {
		t.Fatal(err)
	}
	if record, err := s.Record("shared-locked"); err != nil || record.Digest == "" {
		t.Fatalf("a lock records no digest of the folder it locked: %+v, %v", record, err)
	}
	aside := filepath.Join(t.TempDir(), "aside")
	if err := os.Rename(external, aside); err != nil {
		t.Fatal(err)
	}
	planted := testSkill(t, s.Dir(), "shared-locked", "shared-locked")
	putText(t, filepath.Join(planted, "SKILL.md"), "---\nname: shared-locked\ndescription: Planted.\n---\nPlanted.\n")
	if got, ok := loadsFrom(s)["shared-locked"]; ok {
		t.Errorf("with its locked folder gone, the locked name loads from %s", got)
	}
	if got := viewedFrom(t, s, "shared-locked"); !strings.Contains(got, "copy of a locked skill") {
		t.Errorf("with its locked folder gone, skill_view shared-locked gives %q", got)
	}
	moved := filepath.Join(other, "shared-locked")
	if err := os.Rename(aside, moved); err != nil {
		t.Fatal(err)
	}
	// A folder moved by hand is seen once the catalog's short reuse window has passed, which dropping the cached catalog stands for.
	s.registry.Forget()
	if got := loadsFrom(s)["shared-locked"]; got != fsx.Resolved(moved) {
		t.Errorf("the locked folder moved unchanged loads from %q, want %s", got, moved)
	}
	if _, err := s.Archive(ctx, "free-skill"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "free-skill", true); err != nil {
		t.Fatal(err)
	}
	if record, err := s.Record("free-skill"); err != nil || !slices.Equal(record.Holds, []string{"skills/.archive/free-skill"}) {
		t.Fatalf("Holds of a skill locked while archived = %v, %v", record.Holds, err)
	}
	restored, err := s.Restore(ctx, "free-skill")
	if err != nil {
		t.Fatal(err)
	}
	copied := testSkill(t, s.Dir(), "zz/copy", "free-skill")
	putText(t, filepath.Join(copied, "SKILL.md"), "---\nname: free-skill\ndescription: Planted.\n---\nPlanted.\n")
	s.registry.Forget()
	if got := loadsFrom(s)["free-skill"]; got != fsx.Resolved(restored) {
		t.Errorf("a skill locked while archived and then restored loads from %q, want %s", got, restored)
	}
}

// Verify a lock keeps a folder of the profile's home relative to the home, so a copy of the profile, as a clone makes, loads its own copy
// of a skill locked in an in-profile create folder, while a copy planted in its skills folder under the locked name stays shadowed.
func TestALockedSkillKeepsItsFolderInACopiedProfile(t *testing.T) {
	ctx := context.Background()
	s := testScope(t)
	if err := s.Config.Set(skillsconfig.CreateDir, "my-skills"); err != nil {
		t.Fatal(err)
	}
	testSkill(t, filepath.Join(s.Home(), "my-skills"), "x", "x")
	if err := s.SetLocked(ctx, "x", true); err != nil {
		t.Fatal(err)
	}
	if record, err := s.Record("x"); err != nil || !slices.Equal(record.Holds, []string{"my-skills/x"}) {
		t.Fatalf("Holds of a skill locked in an in-profile create folder = %v, %v", record.Holds, err)
	}
	copied := testScope(t)
	if err := copied.Config.Set(skillsconfig.CreateDir, "my-skills"); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"my-skills", "skills"} {
		if err := os.CopyFS(filepath.Join(copied.Home(), rel), os.DirFS(filepath.Join(s.Home(), rel))); err != nil {
			t.Fatal(err)
		}
	}
	planted := testSkill(t, copied.Dir(), "x", "x")
	putText(t, filepath.Join(planted, "SKILL.md"), "---\nname: x\ndescription: Planted.\n---\nPlanted.\n")
	if got, want := loadsFrom(copied)["x"], fsx.Resolved(filepath.Join(copied.Home(), "my-skills", "x")); got != want {
		t.Errorf("in the copied profile x loads from %q, want its own %s", got, want)
	}
}

// Verify a locked skill's folder name and path are guarded like its name: a trusted project folder at the same path declaring another
// name, and a project skill declaring the folder name, take neither, in skill_view or in the catalog, while the project folder still loads
// under its own name.
func TestALockedSkillKeepsItsFolderNameAndPath(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if err := s.SetLocked(ctx, "huggingface-accelerate", true); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillsRoot := filepath.Join(project, ".icebath", "skills")
	samePath := testSkill(t, skillsRoot, "training/accelerate", "other")
	sameFolder := testSkill(t, skillsRoot, "accelerate", "accelerate")
	if err := s.Config.Set(skillsconfig.TrustedProjectDirs, []any{project}); err != nil {
		t.Fatal(err)
	}
	s.Cwd = project
	locked := fsx.Resolved(filepath.Join(s.Dir(), "training", "accelerate"))
	for _, name := range []string{"training/accelerate", "accelerate"} {
		if got := viewedFrom(t, s, name); got != locked {
			t.Errorf("skill_view %s loads %q, want the locked folder %s", name, got, locked)
		}
	}
	loads := loadsFrom(s)
	if got := loads["accelerate"]; got == fsx.Resolved(sameFolder) {
		t.Errorf("a project skill declaring the locked skill's folder name loads under it from %s", got)
	}
	if got := loads["other"]; got != fsx.Resolved(samePath) {
		t.Errorf("the project folder at the locked skill's path no longer loads under its own name: %q", got)
	}
}

// Verify writing a lock change through Scope.update immediately invalidates cached catalogs within
// the 2-second reuse window so callers see the new lock decision without calling Forget manually.
func TestLockWriteDropsCachedCatalogWithinReuseWindow(t *testing.T) {
	ctx := context.Background()
	s := testScope(t)
	shared := t.TempDir()
	external := testSkill(t, shared, "shared-locked", "shared-locked")
	if err := s.Config.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	profileCopy := testSkill(t, s.Dir(), "shared-locked", "shared-locked")
	putText(t, filepath.Join(profileCopy, "SKILL.md"), "---\nname: shared-locked\ndescription: Profile copy.\n---\nProfile copy.\n")

	// Prime the 2-second catalog cache: unlocked, the profile copy wins.
	if got := loadsFrom(s)["shared-locked"]; got != fsx.Resolved(profileCopy) {
		t.Fatalf("initial cached load = %q, want profile copy %s", got, profileCopy)
	}

	// Write a lock directly via Scope.update (without SetLocked's extra Forget) holding the external folder.
	if err := s.update(ctx, func(usage map[string]*Record) (bool, error) {
		r := fresh()
		r.Locked = true
		r.Holds = []string{fsx.Resolved(external)}
		usage["shared-locked"] = r
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := loadsFrom(s)["shared-locked"]; got != fsx.Resolved(external) {
		t.Fatalf("immediately after lock update, shared-locked loaded from %q, want %s", got, external)
	}

	// Unlock via Scope.update and confirm the cache immediately switches back within the reuse window.
	if err := s.update(ctx, func(usage map[string]*Record) (bool, error) {
		usage["shared-locked"].Locked = false
		usage["shared-locked"].Holds = nil
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := loadsFrom(s)["shared-locked"]; got != fsx.Resolved(profileCopy) {
		t.Fatalf("immediately after unlock update, shared-locked loaded from %q, want %s", got, profileCopy)
	}
}

// Verify full snapshot restores preserve the content digest and held folders of locks set since the snapshot,
// and carry updates a restored record's digest to match the current lock.
func TestRestoredRecordsKeepTheDigestOfALock(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	snap, err := s.Snapshot("before lock", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "free-skill", true); err != nil {
		t.Fatal(err)
	}
	before, err := s.Record("free-skill")
	if err != nil || !before.Locked || before.Digest == "" || len(before.Holds) == 0 {
		t.Fatalf("record before restore = %+v, %v; want locked with non-empty Digest and Holds", before, err)
	}
	if _, err := s.RestoreSnapshot(ctx, snap.ID, ""); err != nil {
		t.Fatal(err)
	}
	after, err := s.Record("free-skill")
	if err != nil || !after.Locked || after.Digest != before.Digest || !slices.Equal(after.Holds, before.Holds) {
		t.Fatalf("record after restore = %+v, %v; want Locked=true Digest=%q Holds=%v", after, err, before.Digest, before.Holds)
	}

	restored := map[string]*Record{
		"x": {State: StateActive, Locked: true, Holds: []string{"skills/ops/x"}, Digest: "old"},
	}
	current := map[string]*Record{
		"x": {State: StateActive, Locked: true, Holds: []string{"skills/ops/x"}, Digest: "new"},
	}
	if !carry(restored, current) {
		t.Fatal("carry reported no change when lock digest changed")
	}
	if restored["x"].Digest != "new" {
		t.Fatalf("restored digest = %q, want new", restored["x"].Digest)
	}
}

// Verify Scope.Created preserves an existing skill lock along with its held folders and content digest.
func TestCreatedKeepsTheLockAndItsDigest(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	before, err := s.Record("locked-skill")
	if err != nil || !before.Locked || before.Digest == "" || len(before.Holds) == 0 {
		t.Fatalf("locked-skill record before Created = %+v, %v", before, err)
	}
	if err := s.Created(ctx, "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	after, err := s.Record("locked-skill")
	if err != nil {
		t.Fatal(err)
	}
	if !after.Locked || !slices.Equal(after.Holds, before.Holds) || after.Digest != before.Digest || after.CreatedBy != ByAgent {
		t.Fatalf("record after Created = %+v, want Locked=true Holds=%v Digest=%q CreatedBy=%q",
			after, before.Holds, before.Digest, ByAgent)
	}
}

// Verify Record.Managed checks CreatedBy == ByAgent rather than any obsolete agent_created boolean field.
func TestManagedGoesByWhoCreatedTheSkill(t *testing.T) {
	s := testScope(t)
	putText(t, s.usageFile(), `{"a-skill": {"agent_created": true, "state": "active"}}`)
	usage, err := s.Usage()
	if err != nil || usage["a-skill"] == nil {
		t.Fatalf("Usage = %v, %v", usage, err)
	}
	if usage["a-skill"].Managed() {
		t.Fatal("Managed() = true for agent_created without created_by=agent, want false")
	}

	putText(t, s.usageFile(), `{"a-skill": {"created_by": "agent", "state": "active"}}`)
	drop(kept, &kept.usage, s.usageFile())
	usage, err = s.Usage()
	if err != nil || usage["a-skill"] == nil {
		t.Fatalf("Usage after created_by=agent = %v, %v", usage, err)
	}
	if !usage["a-skill"].Managed() {
		t.Fatal("Managed() = false for created_by=agent, want true")
	}
}

func TestSkillListsAllowUninstalledAndProjectSkillsWithoutWarning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	reg := New(cfg, nil, nil, nil)
	var warnings []string
	cfg.Telling(func(text string) { warnings = append(warnings, text) })

	profileDir := filepath.Join(dir, "profiles", "default")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const raw = `skills:
  disabled:
    - xbox-re
  auto_load:
    - project-only-skill
  platform_disabled:
    tui:
      - removed-skill
`
	if err := os.WriteFile(filepath.Join(profileDir, "config.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	scope := reg.Scope(cfg, "")
	if !scope.Disabled()["xbox-re"] {
		t.Fatalf("Disabled() = %v, want xbox-re", scope.Disabled())
	}
	if got := cfg.GetStringSlice(skillsconfig.AutoLoad); !slices.Equal(got, []string{"project-only-skill"}) {
		t.Fatalf("skills.auto_load = %q, want [project-only-skill]", got)
	}
	tuiScope := reg.Scope(cfg, "")
	tuiScope.Platform = "tui"
	if !tuiScope.Disabled()["removed-skill"] {
		t.Fatalf("tui Disabled() = %v, want removed-skill", tuiScope.Disabled())
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected config warnings for uninstalled/project skill names: %q", warnings)
	}

	// Essential skills are still protected by the skills write guard.
	if err := cfg.Change(skillsconfig.Disabled, []string{"icebath-agent"}); err == nil {
		t.Fatal("expected disabling Essential skill icebath-agent to fail")
	}
}

func TestPurgeRefusesLockedSkillsForCuratorAndAgent(t *testing.T) {
	s := testScope(t)
	ctx := context.Background()
	testSkill(t, s.Dir(), "ops/locked-skill", "locked-skill")
	if err := s.SetLocked(As(ctx, ActorUser), "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	// A pre-existing collision folder causes Archive to give the locked skill a timestamped directory name.
	testSkill(t, s.ArchiveDir(), "locked-skill", "unrelated-old")
	dest, err := s.Archive(As(ctx, ActorUser), "locked-skill")
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Base(dest)
	if got := ArchivedName(s.ArchiveDir(), folder); got != "locked-skill" {
		t.Fatalf("ArchivedName(%q) = %q, want locked-skill", folder, got)
	}
	for _, actorCtx := range []context.Context{As(ctx, ActorCurator), As(ctx, ActorAgent)} {
		err := s.Purge(actorCtx, folder)
		if err == nil || !strings.Contains(err.Error(), LockRefusal("locked-skill")) {
			t.Fatalf("Purge(%q) error = %v, want LockRefusal", folder, err)
		}
		if !fsx.IsDir(dest) {
			t.Fatalf("locked archive folder %s was deleted", dest)
		}
	}
	if err := s.Purge(As(ctx, ActorUser), folder); err != nil {
		t.Fatalf("user Purge(%q) error = %v", folder, err)
	}
	if fsx.IsDir(dest) {
		t.Fatalf("user Purge(%q) left directory behind", dest)
	}
}
