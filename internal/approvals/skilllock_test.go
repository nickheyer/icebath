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

// Scope over a fresh profile whose settings hold every setting of skills at its default, with no skill yet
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

// Makes a skill in the profile's skills folder at the path given, declaring the name, with a scripts folder as upstream's lock tests make
// one, and answers its folder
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

// The skills of upstream's lock tests, two in a category folder and one whose folder and declared name differ, with locked-skill locked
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

// Damage written over the lock record without deleting it, as upstream's tests write it. A record that parses but is no object of records
// can't say which skills are locked either
var lockDamages = map[string]string{"truncated": `{"locked-skill": `, "list": "[]", "null": "null", "text": `"x"`}

// Writes the text over the profile's lock record and answers the record's path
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

// A path as a command writes it: with forward slashes, which the shell reads as written on every system
func slashed(parts ...string) string {
	return filepath.ToSlash(filepath.Join(parts...))
}

// Whether the refusal is the one a damaged lock record gives: it says the record can't be read and is damaged
func unreadableLocks(refusal string) bool {
	return strings.Contains(refusal, "cannot be read") && strings.Contains(refusal, "lock record is damaged")
}

// A file write into a locked skill, anywhere in its folder, or onto the lock record is refused, and one into a skill nobody locked is not
// (upstream test_file_tools_refuse_a_locked_skill_and_its_record)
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
	// An empty path is no path, and the first path refused gives the refusal
	if got := SkillPaths(scope, []string{"", filepath.Join(free, "SKILL.md"), filepath.Join(locked, "SKILL.md")}); got !=
		skills.LockRefusal("locked-skill") {
		t.Errorf("a write to several paths is refused with %q", got)
	}
}

// A command that writes into a locked skill, changes the lock record or unlocks a skill is refused, by every way of writing upstream
// reads; one that only reads the skill, writes elsewhere or names no locked skill runs (upstream
// test_terminal_refuses_writes_into_a_locked_skill_but_not_reads)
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
		// The tree find starts at holds the record above every skill, so the record is what it would change first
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

// A lock kept under the name a skill declares guards the skill's folder, whose name differs (upstream
// test_lock_resolves_by_display_name_as_well_as_directory)
func TestSkillLockFindsALockByTheDeclaredName(t *testing.T) {
	scope := lockedSkillsProfile(t)
	if err := scope.SetLocked(context.Background(), "huggingface-accelerate", true); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(scope.Dir(), "training", "accelerate", "SKILL.md")
	want := skills.LockRefusal("huggingface-accelerate")
	if got := SkillPaths(scope, []string{skill}); got != want {
		t.Errorf("a write into a skill locked by its declared name is refused with %q", got)
	}
	if got := SkillLock(scope, "echo x > "+slashed(skill), scope.Home()); got != want {
		t.Errorf("a command writing into a skill locked by its declared name is refused with %q", got)
	}
	if got := SkillPaths(scope, []string{filepath.Join(scope.Dir(), "ops", "free-skill", "SKILL.md")}); got != "" {
		t.Errorf("a write into a skill nobody locked is refused with %q", got)
	}
}

// A lock record that is there but can't be read means the locks are unknown, not that nothing is locked: a write into any skill of the
// profile, by a file tool or a command, and a change of the record are refused, saying the record is damaged, while a write outside the
// skills and a read run (upstream test_a_damaged_lock_record_fails_closed_over_every_skill,
// test_a_damaged_lock_record_refuses_terminal_writes_into_the_skills_tree)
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

// Repairing a damaged lock record brings back the guard of each skill by its own lock (upstream
// test_repairing_the_lock_record_restores_the_per_skill_guards)
func TestRepairedLockRecordRestoresThePerSkillGuards(t *testing.T) {
	for label, damage := range lockDamages {
		t.Run(label, func(t *testing.T) {
			scope := lockedSkillsProfile(t)
			writeLocks(t, scope, damage)
			writeLocks(t, scope, `{"locked-skill": {"locked": true}}`)
			free := filepath.Join(scope.Dir(), "ops", "free-skill", "SKILL.md")
			locked := filepath.Join(scope.Dir(), "ops", "locked-skill", "SKILL.md")
			if got := SkillPaths(scope, []string{free}); got != "" {
				t.Errorf("a write into a skill nobody locked over a repaired record is refused with %q", got)
			}
			if got := SkillPaths(scope, []string{locked}); got != skills.LockRefusal("locked-skill") {
				t.Errorf("a write into the locked skill over a repaired record is refused with %q", got)
			}
			if got := SkillLock(scope, "echo x > "+slashed(free), scope.Home()); got != "" {
				t.Errorf("a command writing into a skill nobody locked over a repaired record is refused with %q", got)
			}
			if got := SkillLock(scope, "echo x > "+slashed(locked), scope.Home()); got != skills.LockRefusal("locked-skill") {
				t.Errorf("a command writing into the locked skill over a repaired record is refused with %q", got)
			}
		})
	}
}

// Only a record that can't be read fails closed: a readable one with nothing locked, or none at all, guards nothing, the record itself
// included (upstream test_a_readable_record_with_nothing_locked_stays_writable)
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
	guardsNothing("a record whose skill was unlocked")
	writeLocks(t, scope, "{}")
	guardsNothing("an empty record")
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	guardsNothing("no record")
}

// What counts a view, a use or a pin never saves over a damaged lock record, which would erase every lock, so the guards stay closed
// (upstream test_usage_bumps_never_save_over_a_damaged_lock_record)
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
				t.Errorf("a write into the locked skill is refused with %q", got)
			}
			if got := SkillLock(scope, "echo x > "+slashed(locked), scope.Home()); !unreadableLocks(got) {
				t.Errorf("a command writing into the locked skill is refused with %q", got)
			}
		})
	}
}

// With every skill archived or removed, a damaged lock record is the only copy of its locks left, so writing it or removing it is refused,
// a find that would run rm on it included, while reading it runs (upstream test_a_damaged_lock_record_stays_protected_with_no_skills_on_disk)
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
