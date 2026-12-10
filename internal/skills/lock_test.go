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
			if _, err := s.LockedDirs(); err == nil {
				t.Fatal("LockedDirs succeeded on damaged lock file")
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
		if dirs, err := s.LockedDirs(); err != nil || len(dirs) != 0 {
			t.Fatalf("LockedDirs with no locks = %v, %v", dirs, err)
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
	dirs, err := s.LockedDirs()
	want := fsx.Resolved(filepath.Join(s.Dir(), "training", "accelerate"))
	if err != nil || len(dirs) != 2 || dirs["accelerate"] != want || dirs["locked-skill"] == "" {
		t.Fatalf("LockedDirs = %v, %v", dirs, err)
	}
}

// Verify SkillDirs indexes both folder names and declared names while excluding archive and support subdirectories.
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
		t.Fatalf("SkillDirs = %v", got)
	}
	for name, dir := range want {
		if got[name] != dir {
			t.Fatalf("SkillDirs[%s] = %q, want %q", name, got[name], dir)
		}
	}
}
