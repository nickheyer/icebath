package approvals

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
)

// skillsProfile returns a Scope using default settings and no installed skills.
func skillsProfile(t *testing.T) *skills.Scope {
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
	return (&skills.Registry{}).Scope(cfg, "")
}

// putSkill creates a skill under rel with the given declared name and scripts subdirectory, returning its path.
func putSkill(t *testing.T, scope *skills.Scope, rel, declared string) string {
	t.Helper()
	dir := filepath.Join(scope.Dir(), filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+declared+"\ndescription: x\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// lockedSkillsProfile populates three sample skills (with locked-skill locked) matching the upstream fixture.
func lockedSkillsProfile(t *testing.T) *skills.Scope {
	t.Helper()
	scope := skillsProfile(t)
	putSkill(t, scope, "ops/locked-skill", "locked-skill")
	putSkill(t, scope, "ops/free-skill", "free-skill")
	putSkill(t, scope, "training/accelerate", "huggingface-accelerate")
	if err := scope.SetLocked(context.Background(), "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	return scope
}

// Malformed or non-object .usage.json payloads that fail lock parsing.
var lockDamages = map[string]string{"truncated": `{"locked-skill": `, "list": "[]", "null": "null", "text": `"x"`}

// writeLocks writes raw lock file contents and returns the record path.
func writeLocks(t *testing.T, scope *skills.Scope, text string) string {
	t.Helper()
	record := filepath.Join(scope.Dir(), ".usage.json")
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return record
}

// slashed joins parts using forward slashes for cross-platform shell command assertions.
func slashed(parts ...string) string {
	return filepath.ToSlash(filepath.Join(parts...))
}

// unreadableLocks reports whether refusal explains that the lock record is unreadable and damaged.
func unreadableLocks(refusal string) bool {
	return strings.Contains(refusal, "cannot be read") && strings.Contains(refusal, "lock record is damaged")
}

// Verify file writes inside a locked skill or to the lock record are refused, while unlocked skills are allowed.
func TestSkillPathsRefuseALockedSkillAndItsRecord(t *testing.T) {
	scope := lockedSkillsProfile(t)
	locked := filepath.Join(scope.Dir(), "ops", "locked-skill")
	free := filepath.Join(scope.Dir(), "ops", "free-skill")
	for path, want := range map[string]string{
		filepath.Join(locked, "SKILL.md"):               skills.LockRefusal("locked-skill"),
		filepath.Join(locked, "references", "new.md"):   skills.LockRefusal("locked-skill"),
		filepath.Join(scope.Dir(), ".usage.json"):       recordRefusal,
		filepath.Join(free, "SKILL.md"):                 "",
		filepath.Join(scope.Home(), "notes.md"):         "",
		filepath.Join(scope.Dir(), "ops", "new-skill"):  "",
		filepath.Join(scope.Dir(), "ops", "locked-ski"): "",
	} {
		if got := SkillPaths(scope, []string{path}); got != want {
			t.Errorf("a write to %s is refused with %q, want %q", path, got, want)
		}
	}
	// Empty path entries are ignored; the first matching refusal stops the scan.
	if got := SkillPaths(scope, []string{"", filepath.Join(free, "SKILL.md"), filepath.Join(locked, "SKILL.md")}); got !=
		skills.LockRefusal("locked-skill") {
		t.Errorf("multi-path write returned refusal %q", got)
	}
}

// Verify commands modifying a locked skill, editing the lock record, or unlocking a skill are refused while reads and unrelated writes pass.
func TestSkillLockRefusesWritesIntoALockedSkillButNotReads(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home := scope.Home()
	fill := strings.NewReplacer("{L}", slashed(scope.Dir(), "ops", "locked-skill"), "{H}", slashed(home))
	lock := skills.LockRefusal("locked-skill")
	for command, want := range map[string]string{
		"echo x > {L}/SKILL.md":                            lock,
		"sed -i s/a/b/ {L}/SKILL.md":                       lock,
		"cd {L} && echo x > SKILL.md":                      lock,
		"rm -rf {H}/skills/ops":                            lock,
		"git -C {L} checkout -- .":                         lock,
		"bash -c 'cp /etc/hosts {L}/SKILL.md'":             lock,
		`python3 -c "open('{L}/SKILL.md','w').write('x')"`: lock,
		"echo {} > {H}/skills/.usage.json":                 recordRefusal,
		"icebath curator unlock locked-skill":              unlockRefusal,
		"work curator unlock locked-skill":                 unlockRefusal,
		"echo checking\nsed -i s/body/x/ {L}/SKILL.md":     lock,
		"sudo -u root rm -rf {L}":                          lock,
		"cd {L} && (cd /) ; echo x > SKILL.md":             lock,
		"cp -t {L} {H}/SKILL.md":                           lock,
		"cp --target-directory={L} {H}/SKILL.md":           lock,
		"cp -r {H}/locked-skill {H}/skills/ops":            lock,
		"tar xf {H}/a.tar -C {H}/skills/ops":               lock,
		"sed -i s/body/x/ {H}/skills/ops/*/SKILL.md":       lock,
		`p={L}/SKILL.md; printf x > "$p"`:                  lock,
		"export D={L} && cp /etc/hosts $D/SKILL.md":        lock,
		`cd {L} && python3 -c "from pathlib import Path; Path('SKILL.md').write_text('x')"`: lock,
		// find starting at skills/ hits .usage.json above individual skill folders first.
		"find {H}/skills -name SKILL.md -exec sed -i s/a/b/ {} +": recordRefusal,
		"cat {L}/SKILL.md": "",
		"python3 {L}/scripts/run.py > {H}/out.log 2>&1":   "",
		"cp {L}/SKILL.md {H}/copy.md":                     "",
		"echo x > {H}/skills/ops/free-skill/SKILL.md":     "",
		"git -C {L} log --oneline":                        "",
		"tar xf {H}/a.tar -C {H}":                         "",
		`python3 -c "print(open('{L}/SKILL.md').read())"`: "",
		"find {H}/skills -name SKILL.md -exec cat {} +":   "",
		`p={H}/out.txt; echo x > "$p"`:                    "",
		"cp -r {H}/new-skill {H}/skills/ops/new-skill":    "",
		"grep -r curator unlock {H}/notes.md":             "",
	} {
		if got := SkillLock(scope, fill.Replace(command), home); got != want {
			t.Errorf("%q is refused with %q, want %q", command, got, want)
		}
	}
}

// Verify locks stored under declared display name protect skills even when directory names differ.
func TestSkillLockFindsALockByTheDeclaredName(t *testing.T) {
	scope := lockedSkillsProfile(t)
	if err := scope.SetLocked(context.Background(), "huggingface-accelerate", true); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(scope.Dir(), "training", "accelerate", "SKILL.md")
	want := skills.LockRefusal("huggingface-accelerate")
	if got := SkillPaths(scope, []string{skill}); got != want {
		t.Errorf("write to skill locked by declared name returned %q", got)
	}
	if got := SkillLock(scope, "echo x > "+slashed(skill), scope.Home()); got != want {
		t.Errorf("command writing to skill locked by declared name returned %q", got)
	}
	if got := SkillPaths(scope, []string{filepath.Join(scope.Dir(), "ops", "free-skill", "SKILL.md")}); got != "" {
		t.Errorf("write to unlocked skill returned unexpected refusal %q", got)
	}
}

// Verify damaged lock records fail closed across all profile skills while leaving unrelated paths writable.
func TestDamagedLockRecordFailsClosedOverEverySkill(t *testing.T) {
	for label, damage := range lockDamages {
		t.Run(label, func(t *testing.T) {
			scope := lockedSkillsProfile(t)
			record := writeLocks(t, scope, damage)
			home := scope.Home()
			free := filepath.Join(scope.Dir(), "ops", "free-skill")
			for _, path := range []string{filepath.Join(free, "SKILL.md"), filepath.Join(free, "references", "new.md"), record,
				filepath.Join(scope.Dir(), "training", "accelerate", "SKILL.md")} {
				if got := SkillPaths(scope, []string{path}); !unreadableLocks(got) {
					t.Errorf("a write to %s over a damaged lock record is refused with %q", path, got)
				}
			}
			if got := SkillPaths(scope, []string{filepath.Join(home, "notes.md")}); got != "" {
				t.Errorf("a write outside the skills over a damaged lock record is refused with %q", got)
			}
			for _, command := range []string{"echo x > " + slashed(free, "SKILL.md"), "rm -fr " + slashed(home, "skills", "ops"),
				"sed -i s/body/x/ " + slashed(free, "SKILL.md"), "echo {} > " + slashed(record),
				"find " + slashed(home, "skills") + " -name SKILL.md -exec sed -i s/a/b/ {} +",
				"icebath curator unlock free-skill"} {
				if got := SkillLock(scope, command, home); !unreadableLocks(got) {
					t.Errorf("%q over a damaged lock record is refused with %q", command, got)
				}
			}
			for _, command := range []string{"echo x > " + slashed(home, "notes.md"), "cat " + slashed(free, "SKILL.md")} {
				if got := SkillLock(scope, command, home); got != "" {
					t.Errorf("%q over a damaged lock record is refused with %q", command, got)
				}
			}
		})
	}
}

// Verify repairing a damaged lock record restores normal per-skill lock enforcement.
func TestRepairedLockRecordRestoresThePerSkillGuards(t *testing.T) {
	for label, damage := range lockDamages {
		t.Run(label, func(t *testing.T) {
			scope := lockedSkillsProfile(t)
			writeLocks(t, scope, damage)
			writeLocks(t, scope, `{"locked-skill": {"locked": true}}`)
			free := filepath.Join(scope.Dir(), "ops", "free-skill", "SKILL.md")
			locked := filepath.Join(scope.Dir(), "ops", "locked-skill", "SKILL.md")
			if got := SkillPaths(scope, []string{free}); got != "" {
				t.Errorf("write to unlocked skill after repair returned %q", got)
			}
			if got := SkillPaths(scope, []string{locked}); got != skills.LockRefusal("locked-skill") {
				t.Errorf("write to locked skill after repair returned %q", got)
			}
			if got := SkillLock(scope, "echo x > "+slashed(free), scope.Home()); got != "" {
				t.Errorf("command writing unlocked skill after repair returned %q", got)
			}
			if got := SkillLock(scope, "echo x > "+slashed(locked), scope.Home()); got != skills.LockRefusal("locked-skill") {
				t.Errorf("command writing locked skill after repair returned %q", got)
			}
		})
	}
}

// Verify readable empty or missing lock records impose no write restrictions.
func TestReadableLockRecordWithNothingLockedGuardsNothing(t *testing.T) {
	scope := lockedSkillsProfile(t)
	if err := scope.SetLocked(context.Background(), "locked-skill", false); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(scope.Dir(), ".usage.json")
	locked := filepath.Join(scope.Dir(), "ops", "locked-skill", "SKILL.md")
	guardsNothing := func(state string) {
		t.Helper()
		if got := SkillPaths(scope, []string{record, locked}); got != "" {
			t.Errorf("with %s a write is refused with %q", state, got)
		}
		if got := SkillLock(scope, "echo x > "+slashed(record), scope.Home()); got != "" {
			t.Errorf("with %s a command writing the record is refused with %q", state, got)
		}
		if got := SkillLock(scope, "find "+slashed(scope.Dir())+" -name .usage.json -exec rm {} +", scope.Home()); got != "" {
			t.Errorf("with %s a find removing the record is refused with %q", state, got)
		}
	}
	guardsNothing("a record with an unlocked skill")
	writeLocks(t, scope, "{}")
	guardsNothing("an empty record")
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	guardsNothing("no record")
}

// Verify usage tracking calls never overwrite a damaged lock record and lock guards remain closed.
func TestUsageCountsLeaveADamagedLockRecordGuarded(t *testing.T) {
	for label, damage := range lockDamages {
		t.Run(label, func(t *testing.T) {
			ctx := context.Background()
			scope := lockedSkillsProfile(t)
			record := writeLocks(t, scope, damage)
			before, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			for what, err := range map[string]error{"a view": scope.Viewed(ctx, "free-skill"), "a use": scope.Used(ctx, "free-skill"),
				"a pin": scope.SetPinned(ctx, "free-skill", true)} {
				if err == nil {
					t.Errorf("%s saved over a damaged lock record", what)
				}
			}
			if after, err := os.ReadFile(record); err != nil || !bytes.Equal(after, before) {
				t.Fatalf("the damaged lock record became %q, %v", after, err)
			}
			locked := filepath.Join(scope.Dir(), "ops", "locked-skill", "SKILL.md")
			if got := SkillPaths(scope, []string{locked}); !unreadableLocks(got) {
				t.Errorf("write to locked skill returned %q", got)
			}
			if got := SkillLock(scope, "echo x > "+slashed(locked), scope.Home()); !unreadableLocks(got) {
				t.Errorf("command writing locked skill returned %q", got)
			}
		})
	}
}

// Verify damaged lock records stay protected against edits or deletion even when no skills remain on disk.
func TestDamagedLockRecordStaysGuardedWithNoSkillsOnDisk(t *testing.T) {
	scope := skillsProfile(t)
	record := writeLocks(t, scope, `{"archived-skill": {"locked": true}`)
	home := scope.Home()
	if got := SkillPaths(scope, []string{record}); !unreadableLocks(got) {
		t.Errorf("a write to the damaged record is refused with %q", got)
	}
	for _, command := range []string{"echo '{}' > " + slashed(record),
		"find " + slashed(home, "skills") + " -name .usage.json -exec rm {} +",
		"find . -name .usage.json -exec rm {} ;"} {
		cwd := home
		if strings.HasPrefix(command, "find .") {
			cwd = scope.Dir()
		}
		if got := SkillLock(scope, command, cwd); !unreadableLocks(got) {
			t.Errorf("%q is refused with %q", command, got)
		}
	}
	if got := SkillLock(scope, "cat "+slashed(record), home); got != "" {
		t.Errorf("reading the damaged record is refused with %q", got)
	}
	if got := SkillPaths(scope, []string{filepath.Join(home, "notes.md")}); got != "" {
		t.Errorf("a write outside the skills is refused with %q", got)
	}
}
