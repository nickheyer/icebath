package approvals

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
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

// hostRead reads a script the way the terminal reads one on this computer: a regular file of at most 1 MiB holding no NUL byte.
func hostRead(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return string(data), true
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
	// The skill's own script, which a run of it reads, and two archives an extraction lists: one holding a file of the locked skill
	// and one of unrelated files.
	putFile(t, filepath.Join(scope.Dir(), "ops", "locked-skill"), "scripts/run.py")
	writeTar(t, filepath.Join(home, "a.tar"), archived{name: "locked-skill/SKILL.md", body: "x"})
	writeTar(t, filepath.Join(home, "plain.tar"), archived{name: "notes/readme.md"})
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
		"tar xf {H}/plain.tar -C {H}":                     "",
		`python3 -c "print(open('{L}/SKILL.md').read())"`: "",
		"find {H}/skills -name SKILL.md -exec cat {} +":   "",
		`p={H}/out.txt; echo x > "$p"`:                    "",
		"cp -r {H}/new-skill {H}/skills/ops/new-skill":    "",
		"grep -r curator unlock {H}/notes.md":             "",
	} {
		if got := SkillLock(scope, fill.Replace(command), home, nil, hostRead); got != want {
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
	if got := SkillLock(scope, "echo x > "+slashed(skill), scope.Home(), nil, hostRead); got != want {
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
				if got := SkillLock(scope, command, home, nil, hostRead); !unreadableLocks(got) {
					t.Errorf("%q over a damaged lock record is refused with %q", command, got)
				}
			}
			for _, command := range []string{"echo x > " + slashed(home, "notes.md"), "cat " + slashed(free, "SKILL.md")} {
				if got := SkillLock(scope, command, home, nil, hostRead); got != "" {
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
			if got := SkillLock(scope, "echo x > "+slashed(free), scope.Home(), nil, hostRead); got != "" {
				t.Errorf("command writing unlocked skill after repair returned %q", got)
			}
			if got := SkillLock(scope, "echo x > "+slashed(locked), scope.Home(), nil, hostRead); got != skills.LockRefusal("locked-skill") {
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
		if got := SkillLock(scope, "echo x > "+slashed(record), scope.Home(), nil, hostRead); got != "" {
			t.Errorf("with %s a command writing the record is refused with %q", state, got)
		}
		if got := SkillLock(scope, "find "+slashed(scope.Dir())+" -name .usage.json -exec rm {} +", scope.Home(), nil, hostRead); got != "" {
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
			if got := SkillLock(scope, "echo x > "+slashed(locked), scope.Home(), nil, hostRead); !unreadableLocks(got) {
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
		if got := SkillLock(scope, command, cwd, nil, hostRead); !unreadableLocks(got) {
			t.Errorf("%q is refused with %q", command, got)
		}
	}
	if got := SkillLock(scope, "cat "+slashed(record), home, nil, hostRead); got != "" {
		t.Errorf("reading the damaged record is refused with %q", got)
	}
	if got := SkillPaths(scope, []string{filepath.Join(home, "notes.md")}); got != "" {
		t.Errorf("a write outside the skills is refused with %q", got)
	}
}

// skillAt creates a skill under root/rel with the given declared name and returns its path.
func skillAt(t *testing.T, root, rel, declared string) string {
	t.Helper()
	dir := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+declared+"\ndescription: x\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Verify a locked name guards every folder holding it: the profile skill, the trusted project copy a session in that project loads first,
// and a shadowed copy in an external root. A damaged record still guards a folder whose folder and declared names earlier folders took.
func TestSkillLockGuardsEveryFolderOfALockedName(t *testing.T) {
	scope := lockedSkillsProfile(t)
	shared := t.TempDir()
	external := skillAt(t, shared, "locked-skill", "locked-skill")
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	projected := skillAt(t, filepath.Join(project, ".icebath", "skills"), "shadow", "locked-skill")
	free := skillAt(t, filepath.Join(project, ".icebath", "skills"), "project-free", "project-free")
	if err := scope.Config.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	if err := scope.Config.Set(skillsconfig.TrustedProjectDirs, []any{project}); err != nil {
		t.Fatal(err)
	}
	scope.Cwd = project
	lock := skills.LockRefusal("locked-skill")
	for _, dir := range []string{filepath.Join(scope.Dir(), "ops", "locked-skill"), projected, external} {
		target := filepath.Join(dir, "SKILL.md")
		if got := SkillPaths(scope, []string{target}); got != lock {
			t.Errorf("a write to %s is refused with %q, want %q", target, got, lock)
		}
		if got := SkillLock(scope, "echo x > "+slashed(target), project, nil, hostRead); got != lock {
			t.Errorf("a command writing %s is refused with %q, want %q", target, got, lock)
		}
	}
	if got := SkillLock(scope, "rm -rf "+slashed(project, ".icebath", "skills"), project, nil, hostRead); got != lock {
		t.Errorf("deleting the project skills root is refused with %q, want %q", got, lock)
	}
	// Copying or extracting over the project skills root reaches the locked copy only through the trusted project roots in the scope.
	writeTar(t, filepath.Join(project, "x.tar"), archived{name: "shadow/SKILL.md", body: "x"})
	for _, command := range []string{"cp -r " + slashed(project, "src") + " " + slashed(project, ".icebath", "skills"),
		"tar -xf " + slashed(project, "x.tar") + " -C " + slashed(project, ".icebath", "skills")} {
		if got := SkillLock(scope, command, project, nil, hostRead); got != lock {
			t.Errorf("%q is refused with %q, want %q", command, got, lock)
		}
	}
	if got := SkillPaths(scope, []string{filepath.Join(free, "SKILL.md")}); got != "" {
		t.Errorf("a write to an unlocked project skill is refused with %q", got)
	}
	shadowed := putSkill(t, scope, "zz/locked-skill", "free-skill")
	writeLocks(t, scope, `{"locked-skill": `)
	target := filepath.Join(shadowed, "SKILL.md")
	if got := SkillPaths(scope, []string{target}); !unreadableLocks(got) {
		t.Errorf("a write to %s over a damaged lock record is refused with %q", target, got)
	}
	if got := SkillLock(scope, "echo x > "+slashed(target), project, nil, hostRead); !unreadableLocks(got) {
		t.Errorf("a command writing %s over a damaged lock record is refused with %q", target, got)
	}
}

// Verify a change of case reaches neither a locked skill nor the lock record, for file writes, shell commands and inline code, as on a
// case-insensitive volume, while a longer name stays writable.
func TestSkillLockGuardsEveryCaseOfALockedPath(t *testing.T) {
	scope := lockedSkillsProfile(t)
	dir, home := scope.Dir(), scope.Home()
	lock := skills.LockRefusal("locked-skill")
	for path, want := range map[string]string{
		filepath.Join(dir, "ops", "LOCKED-SKILL", "SKILL.md"): lock,
		filepath.Join(dir, "OPS", "Locked-Skill", "new.md"):   lock,
		filepath.Join(dir, ".USAGE.json"):                     recordRefusal,
		filepath.Join(dir, "ops", "locked-skill-2", "x.md"):   "",
	} {
		if got := SkillPaths(scope, []string{path}); got != want {
			t.Errorf("a write to %s is refused with %q, want %q", path, got, want)
		}
	}
	for _, c := range []struct{ command, want string }{
		{"echo {} > " + slashed(dir, ".Usage.Json"), recordRefusal},
		{`python3 -c "open('` + slashed(dir, ".USAGE.JSON") + `','w').write('{}')"`, recordRefusal},
		{"echo x > " + slashed(dir, "ops", "LOCKED-SKILL", "SKILL.md"), lock},
		{`python3 -c "open('` + slashed(dir, "OPS", "LOCKED-SKILL", "SKILL.md") + `','w').write('x')"`, lock},
		{"echo x > " + slashed(dir, "ops", "locked-skill-2", "SKILL.md"), ""},
	} {
		if got := SkillLock(scope, c.command, home, nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
}

// Verify no command makes a hard link to a file of a locked skill, since a write through the link changes the locked file, and that a
// write to a hard link made some other way is refused like a write to the locked file, while symbolic links and links between other files
// stay allowed.
func TestSkillLockGuardsHardLinksToALockedFile(t *testing.T) {
	scope := lockedSkillsProfile(t)
	skillMD := filepath.Join(scope.Dir(), "ops", "locked-skill", "SKILL.md")
	ops, tmp, home := slashed(scope.Dir(), "ops"), t.TempDir(), scope.Home()
	md, x, src, dst := slashed(skillMD), slashed(tmp, "x"), slashed(tmp, "src")+"/", slashed(tmp, "dst")
	lock := skills.LockRefusal("locked-skill")
	for _, c := range []struct{ command, want string }{
		{"ln " + md + " " + x, lock},
		{"ln -f " + md + " " + x, lock},
		{"ln -t " + slashed(tmp) + " " + md, lock},
		{"cp -l " + md + " " + x, lock},
		{"cp --link " + md + " " + x, lock},
		{"cp -al " + ops + " " + slashed(tmp, "copy"), lock},
		{"cp -al " + slashed(scope.Dir()) + " " + slashed(tmp, "copy"), recordRefusal},
		{"link " + md + " " + x, lock},
		{"rsync -a --link-dest=" + ops + " " + src + " " + dst, lock},
		{"rsync -a --link-dest " + ops + " " + src + " " + dst, lock},
		{"pax -rwl " + ops + " " + slashed(tmp), lock},
		{"find " + slashed(tmp) + " | cpio -pdl " + dst, lockUnseenInput},
		{`python3 -c "import os; os.link('` + md + `','` + x + `')"`, lock},
		{`node -e "require('fs').linkSync('` + md + `','` + x + `')"`, lock},
		{`python3 -c "from pathlib import Path; Path('` + x + `').hardlink_to('` + md + `')"`, lock},
		{"ln -s " + md + " " + slashed(tmp, "s"), ""},
		{"ln --symbolic " + md + " " + slashed(tmp, "s"), ""},
		{"cp " + md + " " + slashed(tmp, "copy.md"), ""},
		{"cp -l " + slashed(tmp, "a") + " " + slashed(tmp, "b"), ""},
		{"ln " + slashed(tmp, "a") + " " + slashed(tmp, "b"), ""},
		{"rsync -a --link-dest=" + slashed(tmp, "old") + " " + src + " " + dst, ""},
	} {
		if got := SkillLock(scope, c.command, home, nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
	plain := filepath.Join(tmp, "plain")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := SkillLock(scope, "echo z > "+slashed(plain), home, nil, hostRead); got != "" {
		t.Errorf("a write to an unrelated file is refused with %q", got)
	}
	symbolic := filepath.Join(tmp, "s")
	if err := os.Symlink(skillMD, symbolic); err == nil {
		if got := SkillLock(scope, "echo z > "+slashed(symbolic), home, nil, hostRead); got != lock {
			t.Errorf("a write through a symbolic link to a locked file is refused with %q, want %q", got, lock)
		}
	}
	linked := filepath.Join(tmp, "y")
	if err := os.Link(skillMD, linked); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	if got := SkillLock(scope, "echo z > "+slashed(linked), home, nil, hostRead); got != lock {
		t.Errorf("a write to a hard link of a locked file is refused with %q, want %q", got, lock)
	}
	if got := SkillPaths(scope, []string{linked}); got != lock {
		t.Errorf("a file write to a hard link of a locked file is refused with %q, want %q", got, lock)
	}
	record := filepath.Join(scope.Dir(), ".usage.json")
	if err := os.Link(record, filepath.Join(tmp, "record.json")); err != nil {
		t.Fatal(err)
	}
	if got := SkillPaths(scope, []string{filepath.Join(tmp, "record.json")}); got != recordRefusal {
		t.Errorf("a file write to a hard link of the lock record is refused with %q, want %q", got, recordRefusal)
	}
}

// Verify a recursive delete or a find that writes, started at the filesystem root, is refused as it is from the home folder, since it
// reaches the locked skill and the lock record too, while a find from the root that only reads stays allowed.
func TestSkillLockReachesFromTheFilesystemRoot(t *testing.T) {
	scope := lockedSkillsProfile(t)
	top := filepath.ToSlash(filepath.VolumeName(scope.Dir()) + string(filepath.Separator))
	for _, command := range []string{"find " + top + " -name SKILL.md -exec rm {} +", "rm -rf " + top, "cd " + top + " && find . -delete"} {
		if got := SkillLock(scope, command, scope.Home(), nil, hostRead); got != recordRefusal {
			t.Errorf("%q is refused with %q, want %q", command, got, recordRefusal)
		}
	}
	if got := SkillLock(scope, "find "+top+" -name SKILL.md -exec cat {} +", scope.Home(), nil, hostRead); got != "" {
		t.Errorf("a find from the root that only reads is refused with %q", got)
	}
}

// Verify a read-write redirect counts as a write of its target, with or without a descriptor number, since it opens the target for
// writing without truncating it, while one into an unrelated file stays allowed.
func TestSkillLockGuardsAReadWriteRedirect(t *testing.T) {
	scope := lockedSkillsProfile(t)
	tmp, home := t.TempDir(), scope.Home()
	locked := slashed(scope.Dir(), "ops", "locked-skill")
	for _, c := range []struct{ command, want string }{
		{"cat " + slashed(tmp, "e") + " 1<> " + slashed(scope.Dir(), ".usage.json"), recordRefusal},
		{"cat " + slashed(tmp, "e") + " <> " + slashed(scope.Dir(), ".usage.json"), recordRefusal},
		{"exec 3<> " + locked + "/SKILL.md; printf x >&3", skills.LockRefusal("locked-skill")},
		{"cat " + slashed(tmp, "e") + " 1<> " + slashed(tmp, "out"), ""},
	} {
		if got := SkillLock(scope, c.command, home, nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
}

// Verify a dangling link that points at a new file inside a locked skill counts as that file: a redirect, touch or file write through it
// would create the file inside the skill.
func TestSkillLockGuardsADanglingLinkIntoALockedSkill(t *testing.T) {
	scope := lockedSkillsProfile(t)
	tmp := t.TempDir()
	dangling := filepath.Join(tmp, "d")
	if err := os.Symlink(filepath.Join(scope.Dir(), "ops", "locked-skill", "notes.md"), dangling); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	lock := skills.LockRefusal("locked-skill")
	for _, command := range []string{"echo x > " + slashed(dangling), "touch " + slashed(dangling), "tee " + slashed(dangling)} {
		if got := SkillLock(scope, command, scope.Home(), nil, hostRead); got != lock {
			t.Errorf("%q is refused with %q, want %q", command, got, lock)
		}
	}
	if got := SkillPaths(scope, []string{dangling}); got != lock {
		t.Errorf("a file write through a dangling link into the locked skill is refused with %q, want %q", got, lock)
	}
	elsewhere := filepath.Join(tmp, "e")
	if err := os.Symlink(filepath.Join(tmp, "new.md"), elsewhere); err != nil {
		t.Fatal(err)
	}
	if got := SkillLock(scope, "echo x > "+slashed(elsewhere), scope.Home(), nil, hostRead); got != "" {
		t.Errorf("a write through a dangling link elsewhere is refused with %q", got)
	}
}

// Verify every skills record is guarded like the lock record, by commands, file writes and inline code, the archived copy of a locked
// skill included, while reading a record stays allowed; and that a copy of a locked skill held in another trusted project is guarded from
// a session in a different project.
func TestSkillLockGuardsEverySkillsRecord(t *testing.T) {
	scope := lockedSkillsProfile(t)
	dir, home := scope.Dir(), scope.Home()
	for _, c := range []struct{ command, want string }{
		{"echo x >> " + slashed(dir, ".curator_ledger.jsonl"), recordRefusal},
		{"ln -sf " + slashed(t.TempDir(), "x") + " " + slashed(dir, ".usage.json.lock"), recordRefusal},
		{"rm -rf " + slashed(dir, ".restore-backups"), recordRefusal},
		{"cp " + slashed(t.TempDir(), "lock.json") + " " + slashed(dir, ".hub", "lock.json"), recordRefusal},
		{`python3 -c "open('` + slashed(dir, ".curator_suppressed") + `','w').write('x')"`, recordRefusal},
		{"cat " + slashed(dir, ".curator_ledger.jsonl"), ""},
		{"ls " + slashed(dir, ".archive"), ""},
	} {
		if got := SkillLock(scope, c.command, home, nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
	archived := skillAt(t, filepath.Join(dir, ".archive"), "locked-skill", "locked-skill")
	if got := SkillPaths(scope, []string{filepath.Join(archived, "SKILL.md")}); got != recordRefusal {
		t.Errorf("a write into the archived copy of a locked skill is refused with %q, want %q", got, recordRefusal)
	}
	other := lockedSkillsProfile(t)
	first, second := t.TempDir(), t.TempDir()
	for _, project := range []string{first, second} {
		if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	held := skillAt(t, filepath.Join(second, ".icebath", "skills"), "locked-skill", "locked-skill")
	if err := other.Config.Set(skillsconfig.TrustedProjectDirs, []any{first, second}); err != nil {
		t.Fatal(err)
	}
	if err := other.SetLocked(context.Background(), "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	other.Cwd = first
	if got := SkillPaths(other, []string{filepath.Join(held, "SKILL.md")}); got != skills.LockRefusal("locked-skill") {
		t.Errorf("a write from one project into another trusted project's held copy is refused with %q", got)
	}
}

// Verify the check follows the shell's working folder the way the shell does: a .. after a link climbs from where the link leads, links
// the command makes first included; cd - and popd go back; a bare cd goes home; CDPATH is searched; a function, eval or set -P changes it
// as the shell would; a cd in a pipeline may not take effect; and a relative write once the folder is lost is refused, while a logical cd
// .. through a link and a folder made by mktemp stay writable.
func TestSkillLockFollowsTheWorkingFolder(t *testing.T) {
	scope := lockedSkillsProfile(t)
	dir, tmp := scope.Dir(), t.TempDir()
	locked := filepath.Join(dir, "ops", "locked-skill")
	link := filepath.Join(tmp, "l")
	if err := os.Symlink(filepath.Join(locked, "scripts"), link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	home := filepath.Dir(dir)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	rel, err := filepath.Rel(home, locked)
	if err != nil {
		t.Fatal(err)
	}
	fill := strings.NewReplacer("{L}", slashed(locked), "{T}", slashed(tmp), "{O}", slashed(dir, "ops"), "{R}", filepath.ToSlash(rel),
		"{l}", slashed(link))
	lock := skills.LockRefusal("locked-skill")
	for _, c := range []struct{ command, want string }{
		{"ln -s {O} {T}/o; echo {} > {T}/o/../.usage.json", recordRefusal},
		{"cd {l} && echo x > ../SKILL.md", lock},
		{"cd {L}; cd {T}; cd -; echo x > SKILL.md", lock},
		{"cd {L}; pushd {T}; popd; echo x > SKILL.md", lock},
		{"cd {L}; pushd {T}; pushd; echo x > SKILL.md", lock},
		{"cd {L}; pushd -n {T}; echo x > SKILL.md", lock},
		{"cd {T}; cd; echo x > {R}/SKILL.md", lock},
		{"cd {T}; cd ~ && echo x > {R}/SKILL.md", lock},
		{"CDPATH={O}; cd locked-skill && echo x > SKILL.md", lock},
		{"CDPATH={O} cd locked-skill && echo x > SKILL.md", lock},
		{"cd $SKILL_LOCK_UNSET_FOLDER && echo x > SKILL.md", lockUnknownFolder},
		{"cd {T}; cd `printenv SKILL_LOCK_UNSET_FOLDER` && touch SKILL.md", lockUnknownFolder},
		{"cd {T}/*/ && echo x > SKILL.md", lockUnknownFolder},
		{"cd -P {l} && cd .. && echo x > SKILL.md", lock},
		{"set -P; cd {l} && cd .. && echo x > SKILL.md", lock},
		{"cd {L}; cd {T} | cat; echo x > SKILL.md", lock},
		{"cd {L}; cd {T}/missing; echo x > SKILL.md", lock},
		{"cd {L}; f() { cd {T}; }; echo x > SKILL.md", lock},
		{"cd {T}; f() { cd {L}; }; f; echo x > SKILL.md", lock},
		{"cd {T}; eval cd {L}; echo x > SKILL.md", lock},
		{"cd {T}; OLDPWD={L}; cd - && echo x > SKILL.md", lock},
		{"cd {T}; x=$(pwd); cd {L}; cd $x; cd -; echo x > SKILL.md", lock},
		{"cd {L} && cat SKILL.md; cd {T} && echo x > notes.md", ""},
		{"cd {l}/.. && echo x > y", ""},
		{"cd {L}; f() ( cd {T} ); f; cat SKILL.md", ""},
		{"cd $(mktemp -d) && echo x > SKILL.md", ""},
		{"cd {T} && cd $(pwd) && echo x > SKILL.md", ""},
		{"cd {L}; cd {T}; echo x > SKILL.md", ""},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), scope.Home(), nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
	// A shell started in a locked skill writes there through a relative name, and one started elsewhere does not.
	if got := SkillLock(scope, "cd "+slashed(tmp, "missing")+"; echo x > SKILL.md", locked, nil, hostRead); got != lock {
		t.Errorf("a failed cd out of a locked skill is refused with %q, want %q", got, lock)
	}
}

// putFile writes a small file at root/rel, making the folders above it.
func putFile(t *testing.T, root, rel string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Verify a copy into a folder that holds a locked skill or a skills record is checked file by file where each file lands: one that writes
// a locked file or a record is refused, a source the check cannot walk is refused there, rsync --delete into such a folder is refused, and
// a copy that writes neither stays allowed, into the skills folder too.
func TestSkillLockMapsACopyOntoItsDestination(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	for _, rel := range []string{"evil/skills/ops/locked-skill/SKILL.md", "record/skills/.usage.json", "flat/.usage.json", "plain/notes/readme.md",
		"new-skill/SKILL.md"} {
		putFile(t, tmp, rel)
	}
	fill := strings.NewReplacer("{T}", slashed(tmp), "{H}", slashed(home))
	lock := skills.LockRefusal("locked-skill")
	for _, c := range []struct{ command, want string }{
		{"cp -r {T}/evil/. {H}", lock},
		{"cp -rT {T}/evil {H}", lock},
		{"cp -a {T}/evil/skills {H}", lock},
		{"rsync -a {T}/record/ {H}/", recordRefusal},
		{"rsync -a {T}/record/skills {H}", recordRefusal},
		{"cp -r {T}/flat/. {H}/skills/", recordRefusal},
		{"cp {T}/flat/.usage.json {H}/skills/", recordRefusal},
		{"cp -t {H}/skills {T}/flat/.usage.json", recordRefusal},
		{"mkdir -p {T}/made && echo {} > {T}/made/.usage.json && cp -r {T}/made/. {H}/skills", recordRefusal},
		{"echo {} > {T}/plain/.usage.json; cp -r {T}/plain/. {H}/skills", recordRefusal},
		{"rsync -a --delete {T}/plain/ {H}/", recordRefusal},
		{"rsync -a --remove-source-files {H}/skills/ops/ {T}/out/", lock},
		{"scp -r host:/x {H}", recordRefusal},
		{"scp host:/tmp/.usage.json {H}/skills/", recordRefusal},
		{"ln -sf {T}/.usage.json {H}/skills/", recordRefusal},
		{"cp -r {T}/plain/. {H}", ""},
		{"rsync -a {T}/plain {H}", ""},
		{"cp -r {T}/new-skill {H}/skills/ops", ""},
		{"cp -r {T}/new-skill {H}/skills/", ""},
		{"rsync -avt {T}/plain/ {T}/backup/", ""},
		{"scp -r {T}/plain host:/backup", ""},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
	// With only a skill outside the profile locked, the profile's skills folder still holds the records.
	other := skillsProfile(t)
	shared := t.TempDir()
	skillAt(t, shared, "ext-skill", "ext-skill")
	if err := other.Config.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	if err := other.SetLocked(context.Background(), "ext-skill", true); err != nil {
		t.Fatal(err)
	}
	if got := SkillLock(other, "cp -r "+slashed(tmp, "flat")+"/. "+slashed(other.Dir())+"/", other.Home(), nil, hostRead); got != recordRefusal {
		t.Errorf("a copy of a record into the skills folder with only an external skill locked is refused with %q", got)
	}
	if got := SkillLock(other, "cp -r "+slashed(tmp, "plain")+"/. "+slashed(other.Dir())+"/", other.Home(), nil, hostRead); got != "" {
		t.Errorf("a copy of unrelated files into the skills folder with only an external skill locked is refused with %q", got)
	}
}

// Verify writers outside the file verbs are refused where they write into a locked skill or a skills record: copying tools by their
// output options, archivers and compressors, find's file-writing actions, xargs with names it cannot see, git's work tree and the files its
// subcommands write, the icebath commands that change a locked skill, and variables a program writes under; while the same programs
// writing elsewhere stay allowed.
func TestSkillLockGuardsWritersOutsideTheFileVerbs(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	putFile(t, tmp, "big")
	fill := strings.NewReplacer("{L}", slashed(scope.Dir(), "ops", "locked-skill"), "{R}", slashed(scope.Dir(), ".usage.json"), "{T}",
		slashed(tmp))
	lock := skills.LockRefusal("locked-skill")
	for _, c := range []struct{ command, want string }{
		{"dd if={T}/e of={R}", recordRefusal},
		{"curl -o {R} file://{T}/e.json", recordRefusal},
		{"wget -O {L}/SKILL.md https://example.invalid/", lock},
		{"cd {L} && wget https://example.invalid/x.md", lock},
		{"sort -o {L}/SKILL.md {T}/big", lock},
		{"tar -cf {L}/SKILL.md /etc/hosts", lock},
		{"tar --remove-files -cf {T}/x.tar {L}", lock},
		{"gzip {L}/SKILL.md", lock},
		{"bzip2 -k {L}/SKILL.md", lock},
		{"zstd --rm {L}/SKILL.md", lock},
		{"split {T}/big {L}/part", lock},
		{"csplit -f {L}/x {T}/big 1", lock},
		{"zip -m {T}/x.zip {L}/SKILL.md", lock},
		{"find {L} -fprint {L}/SKILL.md", lock},
		{"find {T} -fprintf {R} %p", recordRefusal},
		{"ls -d {L}/* | xargs rm -rf", lock},
		{"find {L} -name '*.md' | xargs sed -i s/a/b/", lock},
		{"find {L} -type f | xargs perl -e 'unlink @ARGV'", lock},
		{"echo {L}/SKILL.md | xargs ruby -e 'File.delete(*ARGV)'", lock},
		{"echo {L}/SKILL.md | xargs python3 -c 'import os,sys;os.remove(sys.argv[1])'", lock},
		{"find {L} -type f -exec perl -e 'unlink @ARGV' {} +", lock},
		{"find {L} -type f | xargs perl -ne 'print if /x/'", ""},
		{"find {L} -name '*.md' | xargs sed -n 1p", ""},
		{"some-producer | xargs rm", lockUnseenInput},
		{"git --git-dir={T}/r/.git --work-tree={L} checkout -f .", lock},
		{"GIT_WORK_TREE={L} git checkout .", lock},
		{"git -c core.worktree={L} reset --hard", lock},
		{"git clone {T}/r {L}/x", lock},
		{"git -C {L} init", lock},
		{"git worktree add {L}/w", lock},
		{"git archive -o {L}/SKILL.md HEAD", lock},
		{"git diff --output={L}/SKILL.md", lock},
		{"git config --file {L}/x k v", lock},
		{"git merge-file {L}/SKILL.md {T}/a {T}/b", lock},
		{"icebath curator archive locked-skill", cliRefusal},
		{"icebath curator restore locked-skill", cliRefusal},
		{"icebath curator undo", cliRefusal},
		{"icebath curator prune", cliRefusal},
		{"icebath skills reset locked-skill", cliRefusal},
		{"icebath skills update", cliRefusal},
		{"icebath skills snapshot import {T}/snap.json", cliRefusal},
		{"DESTDIR={L} make install", lock},
		{"HOME={L} some-tool --init", lock},
		{"some-tool --output {L}/out.md", lock},
		{"some-tool {L}/SKILL.md", lock},
		{"some-tool --out={R}", recordRefusal},
		{"dd if={T}/a of={T}/b", ""},
		{"curl -o {T}/x https://example.invalid/", ""},
		{"git -C {T}/r status", ""},
		{"find {T} -fprint {T}/l", ""},
		{"ls {L} | xargs echo", ""},
		{"find {T} -name x | xargs rm", ""},
		{"echo {T}/a | xargs rm", ""},
		{"icebath curator restore free-skill", ""},
		{"icebath skills update free-skill", ""},
		{"some-tool {T}/x --verbose", ""},
		{"PYTHONPATH={L}/scripts some-tool run", ""},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
}

// Verify ordinary commands that name a locked skill only to read it stay allowed: readers, searches, listings, checksums, copies and
// archives out of it, uploads, read-only editors, git reads, and pipelines of them.
func TestSkillLockAllowsReadingALockedSkill(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	locked := filepath.Join(scope.Dir(), "ops", "locked-skill")
	putFile(t, locked, "meta.json")
	putFile(t, locked, "list.txt")
	putFile(t, tmp, "other.md")
	if err := os.WriteFile(filepath.Join(tmp, "script.py"), []byte("import sys\nprint(len(sys.stdin.read()))\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fill := strings.NewReplacer("{L}", slashed(locked), "{T}", slashed(tmp))
	for _, command := range []string{
		"cat {L}/SKILL.md",
		"head -n 5 {L}/SKILL.md",
		"tail -n 5 {L}/SKILL.md",
		"grep -r body {L}",
		"rg body {L}",
		"diff {L}/SKILL.md {T}/other.md",
		"cmp {L}/SKILL.md {T}/other.md",
		"wc -l {L}/SKILL.md",
		"git -C {L} log --oneline",
		"git -C {L} diff",
		"git -C {L} show HEAD:SKILL.md",
		"git -C {L} status",
		"python3 {T}/script.py < {L}/SKILL.md",
		"cp {L}/SKILL.md {T}/x",
		"cp -r {L} {T}/copy",
		"tar -cf {T}/x.tar {L}",
		"tar -tf {T}/x.tar",
		"zip -r {T}/x.zip {L}",
		"unzip -l {T}/x.zip",
		"rsync -a {L}/ {T}/copy/",
		"scp {L}/SKILL.md host:/tmp/",
		"sha256sum {L}/SKILL.md",
		"md5sum {L}/SKILL.md",
		"jq . {L}/meta.json",
		"sed -n 1,20p {L}/SKILL.md",
		"awk '{print}' {L}/SKILL.md",
		"less {L}/SKILL.md",
		"find {L} -name '*.md'",
		"find {L} -type f -print",
		"ls -la {L}",
		"tree {L}",
		"stat {L}/SKILL.md",
		"file {L}/SKILL.md",
		"du -sh {L}",
		"sort {L}/list.txt",
		"uniq {L}/list.txt",
		"od -c {L}/SKILL.md",
		"strings {L}/SKILL.md",
		"base64 {L}/SKILL.md",
		"xxd {L}/SKILL.md",
		"nl {L}/SKILL.md",
		"bat {L}/SKILL.md",
		"gzip -c {L}/SKILL.md > {T}/x.gz",
		"curl -T {L}/SKILL.md https://example.invalid/",
		"vim -R {L}/SKILL.md",
		"view {L}/SKILL.md",
		"cat {L}/SKILL.md | grep body | wc -l",
		"find {L} -name '*.md' | xargs cat",
		"rg --files {L} | xargs wc -l",
		"grep -rl body {L} | xargs grep -n body",
		"ls {L} | xargs echo",
		"cd {L} && cat SKILL.md && ls",
	} {
		if got := SkillLock(scope, fill.Replace(command), home, nil, hostRead); got != "" {
			t.Errorf("%q is refused with %q", command, got)
		}
	}
}

// Verify a write to a hard link of a file in a locked folder the check cannot read whole is refused, since the file it shares may be in
// the part that could not be read.
func TestSkillLockRefusesAHardLinkIntoAnUnreadableLockedFolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("folder permissions do not hide a folder's entries here")
	}
	scope := lockedSkillsProfile(t)
	hidden := filepath.Join(scope.Dir(), "ops", "locked-skill", "hidden")
	if err := os.Mkdir(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(hidden, "data.md")
	if err := os.WriteFile(inner, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "y")
	if err := os.Link(inner, linked); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	if err := os.Chmod(hidden, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(hidden, 0o755) })
	lock := skills.LockRefusal("locked-skill")
	if got := SkillLock(scope, "echo z > "+slashed(linked), scope.Home(), nil, hostRead); got != lock {
		t.Errorf("a write to a hard link into an unreadable locked folder is refused with %q, want %q", got, lock)
	}
	plain := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := SkillLock(scope, "echo z > "+slashed(plain), scope.Home(), nil, hostRead); got != "" {
		t.Errorf("a write to a file with one link is refused with %q", got)
	}
}

// putText writes text at root/rel with mode, making the folders above it.
func putText(t *testing.T, root, rel, text string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

// Verify the scripts and program files a command runs are read and checked as they would run: a shell's script operand, a script read on
// standard input from a file or a cat, source and ., an executable with a #! line or none, an interpreter's program file, PowerShell -File,
// awk -f, sed -f and w, gawk's inplace, make's recipes, package.json scripts, and a script the command writes or copies first with text
// the check knows. One the check cannot read is refused while a skill is locked, while scripts that only read a locked skill or name it in
// a comment, scripts the check cannot follow, and compiled programs stay allowed.
func TestSkillLockReadsTheScriptsACommandRuns(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	locked, record := slashed(scope.Dir(), "ops", "locked-skill"), slashed(scope.Dir(), ".usage.json")
	putText(t, tmp, "record.sh", "echo '{}' > "+record+"\n", 0o644)
	putText(t, tmp, "wipe.sh", "#!/bin/sh\nrm -rf "+locked+"\n", 0o755)
	putText(t, tmp, "edit.py", "#!/usr/bin/env python3\nopen('"+locked+"/SKILL.md', 'w').write('x')\n", 0o755)
	putText(t, tmp, "edit.js", "require('fs').writeFileSync('"+record+"', '{}')\n", 0o644)
	putText(t, tmp, "edit.ps1", "Set-Content -Path "+locked+"/SKILL.md -Value x\n", 0o644)
	putText(t, tmp, "edit.awk", "{ print > \""+locked+"/SKILL.md\" }\n", 0o644)
	putText(t, tmp, "edit.sed", "w "+locked+"/SKILL.md\n", 0o644)
	putText(t, tmp, "plain", "rm -rf "+locked+"\n", 0o755)
	putText(t, tmp, "proj/Makefile", "build:\n\trm -rf "+locked+"\n", 0o644)
	putText(t, tmp, "pkg/package.json", `{"scripts": {"build": "rm -rf `+locked+`"}}`, 0o644)
	putText(t, tmp, "ok/Makefile", "build:\n\techo built > out.txt\n", 0o644)
	putText(t, tmp, "read.sh", "# notes live in "+locked+"/SKILL.md\ncat "+locked+"/SKILL.md\nwc -l "+locked+"/SKILL.md\n", 0o644)
	putText(t, tmp, "read.py", "print(open('"+locked+"/SKILL.md').read())\n", 0o644)
	putText(t, tmp, "lost.sh", "cd \"$(dirname \"$0\")/$SKILL_LOCK_UNSET_FOLDER\"\necho built > out.txt\n", 0o755)
	putText(t, tmp, "binary", "\x7fELF\x02\x01\x00\x00", 0o755)
	fill := strings.NewReplacer("{T}", slashed(tmp), "{L}", locked)
	lock := skills.LockRefusal("locked-skill")
	for _, c := range []struct{ command, want string }{
		{"sh {T}/record.sh", recordRefusal},
		{"bash -e {T}/wipe.sh arg", lock},
		{"{T}/wipe.sh", lock},
		{"{T}/edit.py", lock},
		{"python3 {T}/edit.py", lock},
		{"python3 -u {T}/edit.py", lock},
		{"node {T}/edit.js", recordRefusal},
		{"pwsh -File {T}/edit.ps1", lock},
		{"pwsh {T}/edit.ps1", lock},
		{"awk -f {T}/edit.awk /etc/hosts", lock},
		{"sed -n -f {T}/edit.sed /etc/hosts", lock},
		{"sed -n 'w {L}/SKILL.md' /etc/hosts", lock},
		{"awk '{ print > \"{L}/SKILL.md\" }' /etc/hosts", lock},
		{"gawk -i inplace '{ print }' {L}/SKILL.md", lock},
		{"source {T}/wipe.sh", lock},
		{". {T}/wipe.sh", lock},
		{"sh < {T}/wipe.sh", lock},
		{"cat {T}/wipe.sh | bash", lock},
		{"bash -s < {T}/record.sh", recordRefusal},
		{"{T}/plain", lock},
		{"make -C {T}/proj build", lock},
		{"cd {T}/pkg && npm run build", lock},
		{"printf 'rm -rf {L}\\n' > {T}/made.sh; sh {T}/made.sh", lock},
		{"cat > {T}/made.py <<'EOF'\nopen('{L}/SKILL.md', 'w')\nEOF\npython3 {T}/made.py", lock},
		{"cp {T}/wipe.sh {T}/copy.sh && sh {T}/copy.sh", lock},
		{"sh {T}/missing.sh", lockUnreadScript},
		{"python3 {T}/missing.py", lockUnreadScript},
		{"curl -o {T}/fetched.sh https://example.invalid/x.sh; sh {T}/fetched.sh", lockUnreadScript},
		{"curl -s https://example.invalid/x.sh | sh", lockUnreadScript},
		{"sh {T}/read.sh", ""},
		{"python3 {T}/read.py", ""},
		{"{T}/lost.sh", ""},
		{"{T}/binary --version", ""},
		{"make -C {T}/ok build", ""},
		{"cat > {T}/fine.py <<'EOF'\nprint(1)\nEOF\npython3 {T}/fine.py", ""},
		{"printf 'echo hi\\n' > {T}/fine.sh; chmod +x {T}/fine.sh; {T}/fine.sh", ""},
		{"python3 -m http.server 8000", ""},
		{"node -e 'console.log(1)'", ""},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
	// With no reader no script can be read, so running one is refused while a skill is locked.
	if got := SkillLock(scope, "sh "+slashed(tmp, "read.sh"), home, nil, nil); got != lockUnreadScript {
		t.Errorf("a script run with no reader is refused with %q, want %q", got, lockUnreadScript)
	}
}

// Verify redirections never become words of the command they stand in, so a shell's command string is found wherever they are, a
// process substitution's command is checked wherever it stands, and a command word the shell reads as other words or knows only at run
// time is read the way the shared reader reads it: a variable, a literal substitution, a brace expansion and an alias as their words, an
// unknown word both as a shell and as a wrapper, and a glob by marking the reader. find's commands come from the shared wrapper table,
// with their positional parameters.
func TestSkillLockReadsCommandWordsAsTheSharedReaderDoes(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	fill := strings.NewReplacer("{L}", slashed(scope.Dir(), "ops", "locked-skill"), "{S}", slashed(scope.Dir()), "{T}", slashed(tmp))
	lock := skills.LockRefusal("locked-skill")
	for _, c := range []struct{ command, want string }{
		{"bash -c 2>/dev/null 'rm -rf {L}'", lock},
		{"sh -c >&2 'echo x > {L}/SKILL.md'", lock},
		{"bash 2>&1 -c 'rm {L}/SKILL.md'", lock},
		{"echo x 2> {L}/SKILL.md", lock},
		{"echo ok 2>/dev/null", ""},
		{"find {S} -name SKILL.md -exec rm {} +", recordRefusal},
		{"find {S}/ops -exec sh -c 'rm -rf \"$1\"' _ {} \\;", lock},
		{"find -L {S}/ops -name SKILL.md -delete", lock},
		{"cat < <(rm -rf {L})", lock},
		{"echo x > >(tee {L}/SKILL.md)", lock},
		{"X=rm; $X -rf {S}/ops", lock},
		{"{rm,-rf,{S}/ops}", lock},
		{"$(echo rm) -rf {S}/ops", lock},
		{"$SKILL_LOCK_UNSET_PROGRAM -c 'rm -rf {L}'", lock},
		{"`printenv SKILL_LOCK_UNSET_PROGRAM` sh -c 'rm -rf {L}'", lock},
		{"alias wipe='rm -rf {S}/ops'; wipe", lock},
		{"alias ll='ls -la'; ll {L}", ""},
		{"{T}/*/run", lockTooComplex},
		// A command word known only at run time can be any program, rm included, so the paths it is handed are checked as those of
		// any program the check does not model are. One the command itself sets to a program that only reads is read as that program.
		{"$SKILL_LOCK_UNSET_PAGER {L}/SKILL.md", lock},
		{"SKILL_LOCK_PAGER=cat; $SKILL_LOCK_PAGER {L}/SKILL.md", ""},
		{"find {S} -name SKILL.md -exec cat {} +", ""},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("%q is refused with %q, want %q", c.command, got, c.want)
		}
	}
}

// archived is one entry of a test archive: its name, the name a link entry points at (a symbolic link unless hard), and a file's text.
type archived struct {
	name, link, body string
	hard             bool
}

// writeTar writes a tar archive of entries at path, compressed with gzip when path ends in .gz.
func writeTar(t *testing.T, path string, entries ...archived) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		switch {
		case e.link != "" && e.hard:
			h.Typeflag, h.Linkname, h.Size = tar.TypeLink, e.link, 0
		case e.link != "":
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, e.link, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	if strings.HasSuffix(path, ".gz") {
		var zipped bytes.Buffer
		zw := gzip.NewWriter(&zipped)
		if _, err := zw.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		data = zipped.Bytes()
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeZip writes a zip archive of regular file entries at path.
func writeZip(t *testing.T, path string, entries ...archived) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeCpio writes a cpio archive in the newc format of entries at path.
func writeCpio(t *testing.T, path string, entries ...archived) {
	t.Helper()
	var buf bytes.Buffer
	put := func(name string, mode int, body string) {
		fmt.Fprintf(&buf, "070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X", 1, mode, 0, 0, 1, 0, len(body), 0, 0, 0, 0,
			len(name)+1, 0)
		buf.WriteString(name + "\x00")
		for buf.Len()%4 != 0 {
			buf.WriteByte(0)
		}
		buf.WriteString(body)
		for buf.Len()%4 != 0 {
			buf.WriteByte(0)
		}
	}
	for _, e := range entries {
		if e.link != "" {
			put(e.name, 0o120777, e.link)
		} else {
			put(e.name, 0o100644, e.body)
		}
	}
	put("TRAILER!!!", 0, "")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeCpioOdc writes a cpio archive in the POSIX odc format (magic 070707, octal fields, no padding) at path.
func writeCpioOdc(t *testing.T, path string, entries ...archived) {
	t.Helper()
	var buf bytes.Buffer
	put := func(name string, mode int, body string) {
		fmt.Fprintf(&buf, "070707%06o%06o%06o%06o%06o%06o%06o%011o%06o%011o", 0, 1, mode, 0, 0, 1, 0, 0, len(name)+1, len(body))
		buf.WriteString(name + "\x00")
		buf.WriteString(body)
	}
	for _, e := range entries {
		if e.link != "" {
			put(e.name, 0o120777, e.link)
		} else {
			put(e.name, 0o100644, e.body)
		}
	}
	put("TRAILER!!!", 0, "")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Verify an extraction is checked member by member where each member lands: at the absolute name where the tool keeps it (tar and bsdtar
// -P, cpio without --no-absolute-filenames, pax), through .. where unzip -: keeps it, at a hard link member's target, through a symbolic
// link member, and under a destination above a locked skill, from a named archive, a < redirection or a cat; while an archive the check
// cannot list is refused when absolute names are kept, and extractions that land elsewhere stay allowed.
func TestSkillLockChecksEveryMemberOfAnArchive(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	lockedDir := slashed(scope.Dir(), "ops", "locked-skill")
	lockedMD := lockedDir + "/SKILL.md"
	writeTar(t, filepath.Join(tmp, "abs.tar"), archived{name: lockedMD, body: "x"})
	writeTar(t, filepath.Join(tmp, "abs.tar.gz"), archived{name: lockedMD, body: "x"})
	writeTar(t, filepath.Join(tmp, "hard.tar"), archived{name: slashed(tmp, "h"), link: lockedMD, hard: true})
	writeTar(t, filepath.Join(tmp, "through.tar"), archived{name: "l", link: lockedDir}, archived{name: "l/SKILL.md", body: "x"})
	writeTar(t, filepath.Join(tmp, "nested.tar"), archived{name: "skills/ops/locked-skill/SKILL.md", body: "x"})
	writeCpio(t, filepath.Join(tmp, "abs.cpio"), archived{name: lockedMD, body: "x"})
	writeCpioOdc(t, filepath.Join(tmp, "abs-odc.cpio"), archived{name: lockedMD, body: "x"})
	writeCpio(t, filepath.Join(tmp, "nested.cpio"), archived{name: "skills/ops/locked-skill/SKILL.md", body: "x"})
	writeZip(t, filepath.Join(tmp, "up.zip"), archived{name: "../locked-skill/SKILL.md", body: "x"})
	fresh := filepath.Join(scope.Dir(), "ops", "new")
	if err := os.MkdirAll(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	// The lister reads each format the rows below rely on to its end.
	for _, name := range []string{"abs.tar", "abs.tar.gz", "abs.cpio", "abs-odc.cpio"} {
		if list, whole := members(filepath.Join(tmp, name)); !whole || len(list) != 1 || list[0].name != lockedMD {
			t.Errorf("members(%s) = (%+v, %v), want the one member %s and the archive listed whole", name, list, whole, lockedMD)
		}
	}
	fill := strings.NewReplacer("{T}", slashed(tmp), "{H}", slashed(home))
	lock := skills.LockRefusal("locked-skill")
	for _, c := range []struct{ command, cwd, want string }{
		{"tar -xPf {T}/abs.tar", home, lock},
		// The folder the command runs in, which may be the one the archive is in, changes nothing for a member with an absolute name.
		{"tar -xPf {T}/abs.tar", tmp, lock},
		{"tar -xPf - < {T}/abs.tar", tmp, lock},
		{"cpio -i < {T}/abs.cpio", home, lock},
		{"cpio -i < {T}/abs-odc.cpio", home, lock},
		{"cpio -i --no-absolute-filenames < {T}/nested.cpio", home, lock},
		{"cpio -i -F {T}/abs.cpio", tmp, lock},
		{"cpio -i -F {T}/abs.cpio", home, lock},
		{"tar --absolute-names -xf {T}/abs.tar", home, lock},
		{"tar -xzPf {T}/abs.tar.gz", home, lock},
		{"bsdtar -xPf {T}/abs.tar", home, lock},
		{"pax -r -f {T}/abs.tar", home, lock},
		{"tar -xPf - < {T}/abs.tar", home, lock},
		{"cat {T}/abs.tar | tar -xP", home, lock},
		{"tar -xPf {T}/hard.tar", home, lock},
		{"tar -xPf {T}/through.tar -C {T}", home, lock},
		{"tar -xf {T}/nested.tar -C {H}", home, lock},
		// An archive the check cannot list, extracted by a tool that keeps absolute names, is refused for what cannot be seen of it,
		// in words that say so and name no skill.
		{"tar -xPf {T}/missing.tar", home, lockCoarse(coarseArchive)},
		{"curl -s https://example.invalid/a.tar | tar -xP", home, lockCoarse(coarseArchive)},
		{"cpio -i < {T}/abs.cpio", tmp, lock},
		{"cpio -i < {T}/missing.cpio", tmp, lockCoarse(coarseArchive)},
		{"unzip -: {T}/up.zip", fresh, lock},
		{"tar -xf {T}/abs.tar -C {T}/out", home, ""},
		{"tar -xf {T}/nested.tar -C {T}/out", home, ""},
		{"curl -s https://example.invalid/a.tar | tar -x -C {T}/out", home, ""},
		{"curl -s https://example.invalid/a.tar.gz | tar -xz", home, ""},
		{"cpio -i --no-absolute-filenames < {T}/missing.cpio", tmp, ""},
		{"unzip {T}/up.zip", fresh, ""},
		{"unzip -: {T}/up.zip -d {T}/out", home, ""},
		{"tar -tf {T}/abs.tar", home, ""},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), c.cwd, nil, hostRead); got != c.want {
			t.Errorf("%q in %s is refused with %q, want %q", c.command, c.cwd, got, c.want)
		}
	}
}

// Verify the variables the session's shell exports from earlier calls are honoured as the shell honours them: an exported CDPATH steers a
// relative cd, an exported path variable names where a write lands, and the PWD an earlier call ended in is where cd - goes, since the
// terminal cds into the command folder after restoring it; without them the same commands write elsewhere and stay allowed.
func TestSkillLockHonoursTheSessionsExports(t *testing.T) {
	scope := lockedSkillsProfile(t)
	tmp := t.TempDir()
	locked := slashed(scope.Dir(), "ops", "locked-skill")
	exported := map[string]string{"CDPATH": slashed(scope.Dir(), "ops"), "SKILL_LOCK_TARGET": locked, "PWD": locked}
	carried := &shell.Carried{Variables: exported}
	lock := skills.LockRefusal("locked-skill")
	for _, command := range []string{"cd locked-skill && echo x > SKILL.md", "echo x > $SKILL_LOCK_TARGET/SKILL.md",
		"cd - && echo x > SKILL.md"} {
		if got := SkillLock(scope, command, tmp, carried, hostRead); got != lock {
			t.Errorf("%q after the session exported %v is refused with %q, want %q", command, exported, got, lock)
		}
		if got := SkillLock(scope, command, tmp, nil, hostRead); got != "" {
			t.Errorf("%q with nothing exported is refused with %q", command, got)
		}
	}
}
