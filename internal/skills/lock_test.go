package skills

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Scope over a fresh profile whose settings hold every setting of skills at its default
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

// Makes a skill in the folder under the path given, declaring the name, and answers its folder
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

// The skills of upstream's lock tests: two in a category folder and one whose folder and declared name differ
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

// Whether the guards refused the change for a lock, with the text given
func refusedFor(result Result, text string) bool {
	locked, _ := result["_locked"].(bool)
	return result != nil && !result.OK() && locked && strings.Contains(result.Text("error"), text)
}

// A lock record that is there but can't be read, or holds no object of records, refuses every change of every skill to everyone, says the
// record is damaged, and is never saved over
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
				t.Fatal("a damaged lock record reads as records")
			}
			for _, name := range []string{"free-skill", "locked-skill", "ops/free-skill", "huggingface-accelerate"} {
				for _, review := range []context.Context{ctx, Review(ctx)} {
					if got := s.preflight(review, "patch", name); !refusedFor(got, "cannot be read") {
						t.Fatalf("a patch of %s over a damaged lock record answers %v", name, got)
					}
				}
			}
			if got := s.preflight(ctx, "delete", "free-skill"); !refusedFor(got, "lock record is damaged") {
				t.Fatalf("a delete over a damaged lock record answers %v", got)
			}
			if got := s.preflight(ctx, "create", "brand-new"); got != nil {
				t.Fatalf("a create over a damaged lock record answers %v", got)
			}
			if _, err := s.LockedDirs(); err == nil {
				t.Fatal("the locked folders of a damaged lock record read as known")
			}
			before, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			for what, err := range map[string]error{"a view": s.Viewed(ctx, "free-skill"), "a use": s.Used(ctx, "free-skill"),
				"a lock": s.SetLocked(ctx, "free-skill", true), "an unlock": s.SetLocked(ctx, "locked-skill", false),
				"a drop": s.drop(ctx, "free-skill")} {
				if err == nil {
					t.Fatalf("%s saved over a damaged lock record", what)
				}
			}
			if after, err := os.ReadFile(record); err != nil || !bytes.Equal(after, before) {
				t.Fatalf("the damaged lock record became %q, %v", after, err)
			}
			// Repairing the record restores the guards skill by skill
			if err := os.WriteFile(record, []byte(`{"locked-skill": {"locked": true}}`), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := s.preflight(ctx, "patch", "free-skill"); got != nil {
				t.Fatalf("a patch of an unlocked skill over a repaired record answers %v", got)
			}
			if got := s.preflight(ctx, "patch", "locked-skill"); !refusedFor(got, LockRefusal("locked-skill")) {
				t.Fatalf("a patch of the locked skill over a repaired record answers %v", got)
			}
		})
	}
}

// The unreadable text names the record, refuses every skill and ends with what is wrong with the record
func TestUnreadableRefusalSaysWhy(t *testing.T) {
	got := UnreadableRefusal("The skill usage file x can't be read: unexpected end of JSON input")
	for _, want := range []string{"skills/.usage.json", "cannot be read", "refuses to change any of them", "lock record is damaged",
		"The skill usage file x can't be read: unexpected end of JSON input."} {
		if !strings.Contains(got, want) {
			t.Fatalf("the unreadable text %q does not hold %q", got, want)
		}
	}
	if got := UnreadableRefusal(""); strings.HasSuffix(got, " ") {
		t.Fatalf("the unreadable text with no detail is %q", got)
	}
}

// A readable record guards only what it locks: with nothing locked, or no record at all, every skill may change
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
				t.Fatalf("a patch of %s with nothing locked answers %v", name, got)
			}
		}
		if dirs, err := s.LockedDirs(); err != nil || len(dirs) != 0 {
			t.Fatalf("with nothing locked the locked folders are %v, %v", dirs, err)
		}
	}
	// An entry that is no object is no record, and leaves the others readable
	if err := os.WriteFile(record, []byte(`{"locked-skill": {"locked": true}, "odd": 5, "gone": null, "said": "x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	usage, err := s.Usage()
	if err != nil || len(usage) != 1 || !usage["locked-skill"].Locked {
		t.Fatalf("the records beside entries that are no object read as %v, %v", usage, err)
	}
	if got := s.preflight(ctx, "patch", "free-skill"); got != nil {
		t.Fatalf("a patch of an unlocked skill answers %v", got)
	}
}

// A lock is kept under the folder's name or the declared one, and either guards the skill by any name it is reached by
func TestLockFoundByEitherName(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if err := s.SetLocked(ctx, "huggingface-accelerate", true); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"accelerate", "training/accelerate", "huggingface-accelerate"} {
		if got := s.preflight(ctx, "edit", name); !refusedFor(got, "huggingface-accelerate") {
			t.Fatalf("an edit of %s locked by its declared name answers %v", name, got)
		}
	}
	if err := s.SetLocked(ctx, "huggingface-accelerate", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "accelerate", true); err != nil {
		t.Fatal(err)
	}
	if got := s.preflight(ctx, "write_file", "huggingface-accelerate"); !refusedFor(got, LockRefusal("accelerate")) {
		t.Fatalf("a write of a skill locked by its folder's name, reached by its declared name, answers %v", got)
	}
	dirs, err := s.LockedDirs()
	want := fsx.Resolved(filepath.Join(s.Dir(), "training", "accelerate"))
	if err != nil || len(dirs) != 2 || dirs["accelerate"] != want || dirs["locked-skill"] == "" {
		t.Fatalf("the locked folders are %v, %v", dirs, err)
	}
}

// Every skill folder is found by its folder's name and its declared name, the first found for a name winning, archived and support folders
// left out
func TestSkillDirsNameEverySkill(t *testing.T) {
	s := lockedSkills(t)
	testSkill(t, s.Dir(), ".archive/old-skill", "old-skill")
	testSkill(t, s.Dir(), "ops/free-skill/references/inner", "inner")
	testSkill(t, s.Dir(), "zz/free-skill", "second-free")
	got := s.SkillDirs()
	want := map[string]string{
		"locked-skill":           fsx.Resolved(filepath.Join(s.Dir(), "ops", "locked-skill")),
		"free-skill":             fsx.Resolved(filepath.Join(s.Dir(), "ops", "free-skill")),
		"accelerate":             fsx.Resolved(filepath.Join(s.Dir(), "training", "accelerate")),
		"huggingface-accelerate": fsx.Resolved(filepath.Join(s.Dir(), "training", "accelerate")),
		"second-free":            fsx.Resolved(filepath.Join(s.Dir(), "zz", "free-skill")),
	}
	if len(got) != len(want) {
		t.Fatalf("the skill folders are %v", got)
	}
	for name, dir := range want {
		if got[name] != dir {
			t.Fatalf("the skill folder of %s is %q, want %q", name, got[name], dir)
		}
	}
}
