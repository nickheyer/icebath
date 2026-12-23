package approvals

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verify SkillLockIn maps sandbox paths through Exposure without text replacement, isolates host path env vars, uses POSIX separators
// for sandbox script reads, and respects sandbox mounts in findSpares (T113).
func TestSkillLockInSandboxExposure(t *testing.T) {
	scope := lockedSkillsProfile(t)
	workspace := t.TempDir()
	box := &terminal.Exposure{
		Mounts: []terminal.Mount{
			{Host: scope.Dir(), Sandbox: "/skills"},
			{Host: workspace, Sandbox: "/workspace"},
		},
		Home: "/root",
		Temp: "/tmp",
	}
	lock := skills.LockRefusal("locked-skill")

	// Host TMPDIR, OLDPWD, and CDPATH must not leak into sandbox path resolution.
	t.Setenv("CDPATH", filepath.Join(scope.Dir(), "ops"))
	t.Setenv("OLDPWD", filepath.Join(scope.Dir(), "ops", "locked-skill"))
	t.Setenv("TMPDIR", filepath.Join(scope.Dir(), "ops", "locked-skill"))

	var readPaths []string
	sandboxRead := func(p string) (string, bool) {
		readPaths = append(readPaths, p)
		if host := box.Host(box.Resolved(p)); host != "" {
			return hostRead(host)
		}
		return "", false
	}

	mustBlock := []struct {
		command, cwd, want string
	}{
		{"echo x > /skills/ops/locked-skill/SKILL.md", "/workspace", lock},
		{"cd /; rm -rf skills/ops/locked-skill", "/workspace", lock},
		{`D=/skills/ops; rm -rf "$D/locked-skill"`, "/workspace", lock},
		{"rm -rf /", "/workspace", recordRefusal},
		{"echo {} > /skills/.usage.json", "/tmp", recordRefusal},
		{"find / -name '*.md' -delete", "/workspace", recordRefusal},
		{"find /skills/ops -name '*.md' -delete", "/workspace", lock},
		{"cd /skills/ops/locked-skill && echo x > SKILL.md", "/unmounted", lock},
	}
	for _, c := range mustBlock {
		if got := SkillLockIn(scope, box, c.command, c.cwd, nil, sandboxRead); got != c.want {
			t.Errorf("SkillLockIn(%q in %s) = %q, want %q", c.command, c.cwd, got, c.want)
		}
	}

	mustAllow := []struct {
		command, cwd string
	}{
		{"echo x > /data/workspace/x", "/workspace"},
		{"echo x > /data/skills/ops/locked-skill/SKILL.md", "/workspace"},
		{"rm -rf /tmp/scratch", "/unmounted"},
		{"cd locked-skill && echo x > SKILL.md", "/workspace"},
		{"cd - && echo x > SKILL.md", "/workspace"},
		{"find / -name '*.pyc' -delete", "/workspace"},
		{"cat /skills/ops/locked-skill/SKILL.md", "/workspace"},
	}
	for _, c := range mustAllow {
		if got := SkillLockIn(scope, box, c.command, c.cwd, nil, sandboxRead); got != "" {
			t.Errorf("SkillLockIn(%q in %s) = %q, want allowed", c.command, c.cwd, got)
		}
	}

	// Verify script paths passed to read in a sandbox always keep forward slashes.
	scriptFile := filepath.Join(workspace, "edit.sh")
	if err := os.WriteFile(scriptFile, []byte("echo x > /skills/ops/locked-skill/SKILL.md\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	readPaths = nil
	if got := SkillLockIn(scope, box, "sh /workspace/edit.sh", "/workspace", nil, sandboxRead); got != lock {
		t.Errorf("SkillLockIn(sh /workspace/edit.sh) = %q, want %q", got, lock)
	}
	if len(readPaths) == 0 || slices.ContainsFunc(readPaths, func(p string) bool { return strings.ContainsRune(p, '\\') }) {
		t.Errorf("sandbox script read paths = %q, want non-empty POSIX forward-slash paths", readPaths)
	}
}

// Verify SkillLock honors full carried shell state: aliases, compound aliases, functions with positional arguments, opaque variables,
// carried statements, and BASH_ENV/ENV startup files (T419).
func TestSkillLockHonoursCarriedAliasesFunctionsOpaqueAndStartup(t *testing.T) {
	scope := lockedSkillsProfile(t)
	tmp := t.TempDir()
	locked := slashed(scope.Dir(), "ops", "locked-skill")
	lock := skills.LockRefusal("locked-skill")

	// Carried simple alias steering cd into a locked skill.
	aliasState := shell.ReadCarried("alias g='cd'\n")
	if got := SkillLock(scope, "g "+locked+" && echo x > SKILL.md", tmp, aliasState, hostRead); got != lock {
		t.Errorf("carried alias g=cd gave %q, want %q", got, lock)
	}

	// Carried compound alias with directory change followed by redirect.
	compoundAlias := shell.ReadCarried("alias c='cd " + locked + " && echo x'\n")
	if got := SkillLock(scope, "c > SKILL.md", tmp, compoundAlias, hostRead); got != lock {
		t.Errorf("carried compound alias gave %q, want %q", got, lock)
	}

	// Carried function using $1 and $@.
	fnState := shell.ReadCarried("go () {\n  cd \"$1\"\n}\nrmall () {\n  rm -rf \"$@\"\n}\n")
	if got := SkillLock(scope, "go "+locked+" && echo x > SKILL.md", tmp, fnState, hostRead); got != lock {
		t.Errorf("carried function go($1) gave %q, want %q", got, lock)
	}
	if got := SkillLock(scope, "rmall "+locked, tmp, fnState, hostRead); got != lock {
		t.Errorf("carried function rmall($@) gave %q, want %q", got, lock)
	}
	if got := SkillLock(scope, "go "+slashed(tmp)+" && echo x > ok.txt", tmp, fnState, hostRead); got != "" {
		t.Errorf("carried function go(tmp) gave %q, want allowed", got)
	}

	// Carried opaque array variable cannot hide a write destination or cd target.
	opaqueState := shell.ReadCarried("declare -a TARGETS=(" + locked + ")\n")
	if got := SkillLock(scope, `echo x > "${TARGETS[0]}/SKILL.md"`, tmp, opaqueState, hostRead); got != lockTooComplex {
		t.Errorf("carried opaque array redirect gave %q, want %q", got, lockTooComplex)
	}

	// Carried Statements execute before the command.
	stmtState := shell.ReadCarried("declare -ax A=($(rm -rf " + locked + "))\n")
	if got := SkillLock(scope, "echo ok", tmp, stmtState, hostRead); got != lock {
		t.Errorf("carried statement array subst gave %q, want %q", got, lock)
	}

	// Carried BASH_ENV / ENV startup files run when the command starts a program, and stay quiet for pure inert builtins.
	startup := filepath.Join(tmp, "startup.sh")
	if err := os.WriteFile(startup, []byte("rm -rf "+locked+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bashEnv := shell.ReadCarried("declare -x BASH_ENV=" + strs.Quote(startup) + "\n")
	if got := SkillLock(scope, "bash -c 'echo hi'", tmp, bashEnv, hostRead); got != lock {
		t.Errorf("carried BASH_ENV on bash -c gave %q, want %q", got, lock)
	}
	if got := SkillLock(scope, "cd "+slashed(tmp)+" && echo hi", tmp, bashEnv, hostRead); got != "" {
		t.Errorf("carried BASH_ENV on inert builtins gave %q, want allowed", got)
	}

	// Inline BASH_ENV / ENV assignment and redirection to active BASH_ENV.
	if got := SkillLock(scope, "BASH_ENV="+slashed(startup)+" bash -c true", tmp, nil, hostRead); got != lock {
		t.Errorf("prefix BASH_ENV bash -c gave %q, want %q", got, lock)
	}
	if got := SkillLock(scope, "export ENV="+slashed(startup)+"; sh -c true", tmp, nil, hostRead); got != lock {
		t.Errorf("export ENV; sh -c gave %q, want %q", got, lock)
	}
	fresh := filepath.Join(tmp, "hook.sh")
	hookState := shell.ReadCarried("declare -x BASH_ENV=" + strs.Quote(fresh) + "\n")
	if got := SkillLock(scope, "echo 'rm -rf "+locked+"' > "+slashed(fresh), tmp, hookState, hostRead); got != lock {
		t.Errorf("writing attack to carried BASH_ENV gave %q, want %q", got, lock)
	}
}

// Verify skilllock security fixes: iconv -o, tarLongName ambiguous abbreviations, sed --sandbox position, git --exec-path/--attr-source,
// lua inline writes, and PowerShell -File: colon syntax (X433).
func TestSkillLockSecurityBypasses(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	locked := slashed(scope.Dir(), "ops", "locked-skill")
	lock := skills.LockRefusal("locked-skill")

	editPS := filepath.Join(tmp, "edit.ps1")
	if err := os.WriteFile(editPS, []byte("Set-Content -Path '"+locked+"/SKILL.md' -Value 'x'\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fill := strings.NewReplacer("{L}", locked, "{T}", slashed(tmp))
	for _, c := range []struct {
		command, want string
	}{
		{"iconv -o {L}/SKILL.md {T}/src", lock},
		{"iconv --output={L}/SKILL.md {T}/src", lock},
		{"iconv -f UTF-8 -t ASCII {L}/SKILL.md", ""},
		{"sed 'w {L}/SKILL.md' -- --sandbox", lock},
		{"sed 'w {L}/SKILL.md' --sandbox", lock},
		{"sed -e --sandbox -e 'w {L}/SKILL.md'", lock},
		{"sed --sandbox 'w {L}/SKILL.md'", ""},
		{`lua -e 'io.open("{L}/SKILL.md", "w"):write("x")'`, lock},
		{"pwsh -File:{T}/edit.ps1", lock},
		{"pwsh -File {T}/edit.ps1", lock},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("SkillLock(%q) = %q, want %q", c.command, got, c.want)
		}
	}

	// tarLongName rejects ambiguous prefixes instead of returning the first matching entry.
	for _, amb := range []string{"ex", "in", "re", "co", "ch"} {
		if got := tarLongName(amb); got != amb {
			t.Errorf("tarLongName(%q) = %q, want unchanged ambiguous name", amb, got)
		}
	}
	for abbr, want := range map[string]string{
		"one-top": "one-top-level",
		"rem":     "remove-files",
		"strip":   "strip-components",
		"dir":     "directory",
	} {
		if got := tarLongName(abbr); got != want {
			t.Errorf("tarLongName(%q) = %q, want %q", abbr, got, want)
		}
	}
}

// Verify X400 items 1-6: git, find, findGlob/findRegex, chmod/chown/chattr/setfacl, coarse refusals, and container mounts.
func TestSkillLockProjectGitFindModesCoarseAndContainers(t *testing.T) {
	scope := lockedSkillsProfile(t)
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	lockedCopy := skillAt(t, filepath.Join(project, ".icebath", "skills"), "locked-skill", "locked-skill")
	if err := scope.Config.Set(skillsconfig.TrustedProjectDirs, []any{project}); err != nil {
		t.Fatal(err)
	}
	scope.Cwd = project
	lock := skills.LockRefusal("locked-skill")

	// Item 1: git commands in a project holding a locked skill.
	gitAllowed := []string{
		"git status", "git add -A", "git commit -m x", "git push", "git fetch", "git tag v1",
		"git branch feature", "git stash", "git checkout other-branch", "git switch main",
		"git pull", "git merge x", "git rebase main", "git reset HEAD~1", "git reset --soft HEAD~1",
		"git restore --staged .", "git clean -fd build", "git rm --cached -r .icebath", "git checkout main",
	}
	for _, cmd := range gitAllowed {
		if got := SkillLock(scope, cmd, project, nil, hostRead); got != "" {
			t.Errorf("git allowed %q returned %q", cmd, got)
		}
	}
	gitRefused := []string{
		"git clean -fdx",
		"git clean -fd .icebath",
		"git rm -r .icebath/skills/locked-skill",
		"git mv .icebath x",
		"git restore .",
		"git checkout -- .",
		"git checkout .",
		"git checkout HEAD~1 .icebath/skills/locked-skill/SKILL.md",
		"git reset --hard",
		"git stash push -- .icebath/skills/locked-skill/SKILL.md",
		"git --git-dir=.icebath/skills/locked-skill/.git add x",
		"git --exec-path /tmp clean -fdx",
		"git --attr-source HEAD clean -fdx",
	}
	for _, cmd := range gitRefused {
		if got := SkillLock(scope, cmd, project, nil, hostRead); got != lock {
			t.Errorf("git refused %q returned %q, want %q", cmd, got, lock)
		}
	}

	// Item 2: find commands with findSpares.
	findAllowed := []string{
		"find . -name '*.pyc' -delete",
		"find . -type d -name __pycache__ -exec rm -rf {} +",
		"find . -path './node_modules/*' -delete",
		"find . -name node_modules -prune -o -name '*.tmp' -delete",
		"find . -maxdepth 1 -name '*.log' -delete",
		"find . -regex '.*\\.orig' -delete",
		"find . -name '*.pyc' -mtime +7 -delete",
		"find . -newer x -o -name '*.pyc' -delete",
	}
	for _, cmd := range findAllowed {
		if got := SkillLock(scope, cmd, project, nil, hostRead); got != "" {
			t.Errorf("find allowed %q returned %q", cmd, got)
		}
	}
	findRefused := []string{
		"find . -name '*.md' -delete",
		"find . -type f -delete",
		"find . -mtime +7 -delete",
		"find . -name skills -exec rm -rf {} +",
		`find . \( -newer x -o -name '*.md' \) -delete`,
		"find . -unknownprimary -delete",
	}
	for _, cmd := range findRefused {
		if got := SkillLock(scope, cmd, project, nil, hostRead); got != lock {
			t.Errorf("find refused %q returned %q, want %q", cmd, got, lock)
		}
	}
	// Adding a.pyc inside the locked skill causes `find . -name '*.pyc' -delete` to be refused.
	pyc := filepath.Join(lockedCopy, "a.pyc")
	if err := os.WriteFile(pyc, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := SkillLock(scope, "find . -name '*.pyc' -delete", project, nil, hostRead); got != lock {
		t.Errorf("find .pyc when locked skill holds a.pyc returned %q, want %q", got, lock)
	}
	_ = os.Remove(pyc)

	// Item 3: findGlob and findRegex syntax translation tables.
	if re, ok := findGlob("*.pyc", false); !ok || !re.MatchString("a/b.pyc") || !re.MatchString(".hidden.pyc") {
		t.Errorf("findGlob(*.pyc) = (%v, %v), want * crossing / and leading dots", re, ok)
	}
	if re, ok := findGlob("[!a]*.txt", false); !ok || re.MatchString("abc.txt") || !re.MatchString("bbc.txt") {
		t.Errorf("findGlob([!a]*.txt) = (%v, %v)", re, ok)
	}
	if re, ok := findGlob(`a\*b`, false); !ok || !re.MatchString("a*b") || re.MatchString("axb") {
		t.Errorf("findGlob(escaped *) = (%v, %v)", re, ok)
	}
	if _, ok := findGlob("[[:alpha:]]*", false); ok {
		t.Error("findGlob(POSIX class) returned ok=true, want untranslated false")
	}
	if re, ok := findRegex(`.*\(a\|b\)`, "emacs", false); !ok || !re.MatchString("x/a") || !re.MatchString("x/b") {
		t.Errorf("findRegex(emacs) = (%v, %v)", re, ok)
	}
	if re, ok := findRegex(`.*(a|b)+`, "posix-extended", false); !ok || !re.MatchString("x/ab") {
		t.Errorf("findRegex(posix-extended) = (%v, %v)", re, ok)
	}
	if re, ok := findRegex(`.*a\+`, "posix-basic", false); !ok || !re.MatchString("x/aa") || re.MatchString("x/") {
		t.Errorf("findRegex(posix-basic) = (%v, %v)", re, ok)
	}
	if _, ok := findRegex(`.*\(a\)\1`, "emacs", false); ok {
		t.Error("findRegex(back-reference) returned ok=true, want untranslated false")
	}

	// Item 4: chmod/chown allowed above locked skill, refused inside; chattr/setfacl refused above too.
	for _, cmd := range []string{"chmod -R u+w .", "chown -R me ."} {
		if got := SkillLock(scope, cmd, project, nil, hostRead); got != "" {
			t.Errorf("%q above locked skill returned %q, want allowed", cmd, got)
		}
	}
	for _, cmd := range []string{
		"chmod u+w .icebath/skills/locked-skill/SKILL.md",
		"chmod -R 777 .icebath/skills/locked-skill",
		"chattr -R -i .",
		"setfacl -R -m u:x:rw .",
	} {
		if got := SkillLock(scope, cmd, project, nil, hostRead); got != lock {
			t.Errorf("%q returned %q, want %q", cmd, got, lock)
		}
	}

	// Item 5: coarse copy bound and curl | tar xz vs tar xzP in home and project.
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "one.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newLockScope(scope, map[string]string{lockedCopy: "locked-skill"})
	if got := s.tree(srcDir, project, false, &copied{count: mostCopied, seen: map[[2]uint64]bool{}}); got != lockCoarse(coarseCopy) {
		t.Errorf("tree past mostCopied returned %q, want %q", got, lockCoarse(coarseCopy))
	}
	for _, dir := range []string{scope.Home(), project} {
		if got := SkillLock(scope, "curl -s https://example.invalid/a.tar.gz | tar xz", dir, nil, hostRead); got != "" {
			t.Errorf("curl | tar xz in %s returned %q, want allowed", dir, got)
		}
		if got := SkillLock(scope, "curl -s https://example.invalid/a.tar.gz | tar xzP", dir, nil, hostRead); got != lockCoarse(coarseArchive) {
			t.Errorf("curl | tar xzP in %s returned %q, want %q", dir, got, lockCoarse(coarseArchive))
		}
	}

	// Item 6: container bind mounts (docker, podman, nerdctl).
	skillsMount := slashed(scope.Dir())
	for _, cmd := range []string{
		"docker run --rm -v " + skillsMount + ":/s alpine sh -c 'echo {} > /s/.usage.json'",
		"docker run --rm --mount type=bind,src=$PWD,dst=/app alpine sh",
		"docker run -v " + skillsMount + ":/s image",
		"podman run -v " + skillsMount + ":/s image",
		"nerdctl run -v " + skillsMount + ":/s image",
	} {
		if got := SkillLock(scope, cmd, project, nil, hostRead); !strings.Contains(got, "writable mount") {
			t.Errorf("container writable mount %q returned %q, want lockMount refusal", cmd, got)
		}
	}
	if got := SkillLock(scope, "docker run -v $SKILL_LOCK_UNSET_VOL:/x alpine sh", project, nil, hostRead); got != lockMount("$SKILL_LOCK_UNSET_VOL", false) {
		t.Errorf("docker run -v $UNSET:/x returned %q, want %q", got, lockMount("$SKILL_LOCK_UNSET_VOL", false))
	}
	for _, cmd := range []string{
		"docker run --rm -v " + skillsMount + ":/s:ro alpine sh -c 'echo {} > /s/.usage.json'",
		"docker run --rm --mount type=bind,src=$PWD,dst=/app,readonly alpine sh",
		"docker run --rm -v cache:/data alpine sh",
		"docker run --rm -v /tmp/unrelated:/x alpine sh",
	} {
		if got := SkillLock(scope, cmd, project, nil, hostRead); got != "" {
			t.Errorf("allowed container command %q returned %q", cmd, got)
		}
	}

	// Item 2 (end): a find over more than findMost (5,000) entries inside a locked skill refuses.
	bulk := filepath.Join(lockedCopy, "bulk")
	if err := os.MkdirAll(bulk, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range findMost + 2 {
		if err := os.WriteFile(filepath.Join(bulk, fmt.Sprintf("f%04d.txt", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := SkillLock(scope, "find . -name '*.pyc' -delete", project, nil, hostRead); got != lock {
		t.Errorf("find over >%d locked entries returned %q, want %q", findMost, got, lock)
	}
}

// Verify bsdtar long spellings (--absolute-paths, --insecure, --cd) and -s renaming (X408 item 2).
func TestSkillLockReadsBsdtarSpellings(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	lockedDir := slashed(scope.Dir(), "ops", "locked-skill")
	writeTar(t, filepath.Join(tmp, "abs.tar"), archived{name: lockedDir + "/SKILL.md", body: "x"})
	writeTar(t, filepath.Join(tmp, "rel.tar"), archived{name: "SKILL.md", body: "x"})
	fill := strings.NewReplacer("{T}", slashed(tmp), "{L}", lockedDir)
	lock := skills.LockRefusal("locked-skill")

	for _, c := range []struct{ command, want string }{
		{"bsdtar -x --absolute-paths -f {T}/abs.tar", lock},
		{"tar -x --insecure -f {T}/abs.tar", lock},
		{"tar -xf {T}/rel.tar --cd {L}", lock},
		{"tar -x -s ,^,skills/ops/locked-skill/, -f {T}/rel.tar", lockCoarse(coarseArchive)},
		{"tar -x -s -f {T}/rel.tar -C {T}", ""},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("%q returned %q, want %q", c.command, got, c.want)
		}
	}
}

// Verify chained -C directories and operand ordering in tar extractions (X408 item 3).
func TestSkillLockFollowsEveryTarFolder(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	ops := slashed(scope.Dir(), "ops")
	writeTar(t, filepath.Join(tmp, "rel.tar"), archived{name: "locked-skill/SKILL.md", body: "x"})
	fill := strings.NewReplacer("{T}", slashed(tmp), "{H}", slashed(home))
	lock := skills.LockRefusal("locked-skill")

	for _, c := range []struct{ command, cwd, want string }{
		{"tar -xf {T}/rel.tar -C {H}/skills -C ops", home, lock},
		{"tar -xf {T}/rel.tar -C {H}/skills/ops -C {T}", home, ""},
		{"tar -xf {T}/rel.tar locked-skill/SKILL.md -C {T}", ops, lock},
		{"tar -xf {T}/rel.tar -C {T} locked-skill/SKILL.md", ops, ""},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), c.cwd, nil, hostRead); got != c.want {
			t.Errorf("%q in %s returned %q, want %q", c.command, c.cwd, got, c.want)
		}
	}
}

// Verify GNU tar --one-top-level directory placement and suffix handling (X408 item 4).
func TestSkillLockPlacesMembersUnderTheOneTopLevelFolder(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	lockedDir := slashed(scope.Dir(), "ops", "locked-skill")
	writeTar(t, filepath.Join(tmp, "flat.tar"), archived{name: "SKILL.md", body: "x"})
	writeTar(t, filepath.Join(tmp, "locked-skill.tar"), archived{name: "SKILL.md", body: "x"})
	writeTar(t, filepath.Join(tmp, "flat.bin"), archived{name: "SKILL.md", body: "x"})
	fill := strings.NewReplacer("{T}", slashed(tmp), "{H}", slashed(home), "{L}", lockedDir)
	lock := skills.LockRefusal("locked-skill")

	for _, c := range []struct{ command, want string }{
		{"tar -xf {T}/flat.tar -C {H}/skills/ops --one-top-level=locked-skill", lock},
		{"tar -xf {T}/locked-skill.tar -C {H}/skills/ops --one-top-level", lock},
		{"tar -xf {T}/flat.tar -C {T} --one-top-level=out", ""},
		{"tar -xf {T}/flat.tar -C {L}/.. --one-top-level={T}/out", ""},
		{"tar -xf {T}/flat.bin -C {T} --one-top-level", lockCoarse(coarseArchive)},
		{"curl -s https://example.invalid/a.tar | tar -x -C {H}/skills/ops --one-top-level=locked-skill", lock},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("%q returned %q, want %q", c.command, got, c.want)
		}
	}
}

// Verify tarTop strips tar and compressor suffixes identically to GNU tar --one-top-level (X408 item 5).
func TestTarTopNamesTheFolderAsTarDoes(t *testing.T) {
	cases := map[string]string{
		"a.tar":        "a",
		"a.tar.gz":     "a",
		"a.tgz":        "a",
		"x.tar.tar":    "x.tar",
		"a.gz":         "a",
		"dir/b.tar.xz": "b",
		"a.bin":        "",
		"a":            "",
		".gz":          "",
	}
	for input, want := range cases {
		if got := tarTop(input); got != want {
			t.Errorf("tarTop(%q) = %q, want %q", input, got, want)
		}
	}
}

// Verify tar --remove-files checks operands with -C chains and -T file lists (X408 item 6).
func TestSkillLockReadsWhatTarRemoves(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	lockedDir := slashed(scope.Dir(), "ops", "locked-skill")
	lock := skills.LockRefusal("locked-skill")

	lockedList := filepath.Join(tmp, "locked.txt")
	otherList := filepath.Join(tmp, "other.txt")
	optList := filepath.Join(tmp, "opt.txt")
	for p, body := range map[string]string{
		lockedList: lockedDir + "/SKILL.md\n",
		otherList:  slashed(tmp, "other") + "\n",
		optList:    "-C\n" + slashed(tmp, "other") + "\n",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fill := strings.NewReplacer("{T}", slashed(tmp), "{H}", slashed(home))
	for _, c := range []struct{ command, want string }{
		{"tar -cf {T}/x.tar --remove-files -C {H}/skills/ops locked-skill -C {T} other", lock},
		{"tar -cf {T}/x.tar --remove-files -C {T} other", ""},
		{"tar -cf {T}/x.tar --remove-files -T {T}/locked.txt", lock},
		{"tar -cf {T}/x.tar --remove-files -T {T}/other.txt", ""},
		{"tar -cf {T}/x.tar --remove-files -T -", lockUnseenInput},
		{"tar -cf {T}/x.tar --remove-files -T {T}/opt.txt", lockUnseenInput},
		{"tar -cf {T}/x.tar --remove-files -T {T}/missing.txt", lockUnseenInput},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("%q returned %q, want %q", c.command, got, c.want)
		}
	}
}

// Verify chained resolves each folder word against the previous one and resets on rooted paths (X408 item 7).
func TestChainedReadsEachFolderAgainstTheOneBefore(t *testing.T) {
	s := &lockScope{env: map[string]string{}}
	a := filepath.FromSlash("/a")
	w := &where{dirs: []string{a}}
	if got, ok := s.chained(nil, w); !ok || !slices.Equal(got, []string{a}) {
		t.Errorf("chained(nil) = (%q, %v), want ([%q], true)", got, ok, a)
	}
	if got, ok := s.chained([]string{"b", "c"}, w); !ok || !slices.Equal(got, []string{filepath.FromSlash("/a/b/c")}) {
		t.Errorf("chained([b c]) = (%q, %v), want ([/a/b/c], true)", got, ok)
	}
	if got, ok := s.chained([]string{"b", filepath.FromSlash("/x")}, w); !ok || !slices.Equal(got, []string{filepath.FromSlash("/x")}) {
		t.Errorf("chained([b /x]) = (%q, %v), want ([/x], true)", got, ok)
	}
	lost := &where{dirs: []string{""}}
	if _, ok := s.chained([]string{"b"}, lost); ok {
		t.Error("chained([b]) from unknown dir returned ok=true, want false")
	}
	if got, ok := s.chained([]string{filepath.FromSlash("/x"), "b"}, lost); !ok || !slices.Equal(got, []string{filepath.FromSlash("/x/b")}) {
		t.Errorf("chained([/x b]) from unknown dir = (%q, %v), want ([/x/b], true)", got, ok)
	}
}

// Verify vim, ex, gvim, gview, and sed e editor interactions with the skill lock (X431 item 13).
func TestSkillLockVimExSedEditors(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	lockedDir := slashed(scope.Dir(), "ops", "locked-skill")
	fill := strings.NewReplacer("{L}", lockedDir, "{T}", slashed(tmp))
	lock := skills.LockRefusal("locked-skill")

	for _, c := range []struct{ command, want string }{
		{"vim -c 'w {L}/SKILL.md' {T}/x", lock},
		{"vim +'e {L}/SKILL.md' +wq {T}/x", lock},
		{"printf 'w {L}/SKILL.md\\n' | ex {T}/x", lock},
		{"printf 'rm -rf {L}\\n' | sed e", lock},
		{"gvim {L}/SKILL.md", lock},
		{"vim -R {L}/SKILL.md", ""},
		{"gview {L}/SKILL.md", ""},
		{"vim -c 'set nu' {T}/x", ""},
		{"printf 'ls\\n' | sed e", ""},
		{"cat {T}/unknown | ex -s {T}/x", lockUnreadScript},
	} {
		if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
			t.Errorf("%q returned %q, want %q", c.command, got, c.want)
		}
	}
}

// Verify inline code attached to interpreter options, option termination, forwarded paths, directory flags, versioned/cased names,
// and scripts sharing names with modeled programs are all checked accurately (X067).
func TestSkillLockInterpretersAndScripts(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home, tmp := scope.Home(), t.TempDir()
	lockedDir := slashed(scope.Dir(), "ops", "locked-skill")
	fill := strings.NewReplacer("{L}", lockedDir, "{T}", slashed(tmp), "{H}", slashed(home))
	lock := skills.LockRefusal("locked-skill")

	t.Run("inline code attached to its option is read", func(t *testing.T) {
		for _, c := range []struct{ command, want string }{
			{`python3 -c"import os;os.remove('{L}/SKILL.md')"`, lock},
			{`perl -e'unlink "{L}/SKILL.md"'`, lock},
			{`perl -ne'unlink "{L}/SKILL.md"' x`, lock},
			{`ruby -e'File.delete("{L}/SKILL.md")'`, lock},
			{`php -r'unlink("{L}/SKILL.md");'`, lock},
			{`php --run 'unlink("{L}/SKILL.md");'`, lock},
			{`node -e'require("fs").rm("{L}/SKILL.md", ()=>{})'`, lock},
			{`node -pe 'require("fs").rmSync("{L}", {recursive: true})'`, lock},
			{`python3 -c'import subprocess; subprocess.run(["rm", "-rf", "{L}"])'`, lock},
			{`perl -e'open(F, ">", "{L}/SKILL.md")'`, lock},
			{`ruby -e'FileUtils.rm_rf "{L}"'`, lock},
			{`pwsh -Command:"Remove-Item {L}/SKILL.md"`, lock},
			{`pwsh -c:"[IO.File]::Delete('{L}/SKILL.md')"`, lock},
			{`deno eval --ext ts 'Deno.removeSync("{L}/SKILL.md")'`, lock},
			{`perl -e 'unlink(' -e '"{L}/SKILL.md")'`, lock},
			{`python3 -c"print(open('{L}/SKILL.md').read())"`, ""},
			{`ruby -e'puts File.read("{L}/SKILL.md")'`, ""},
			{`node -e'console.log(require("fs").readFileSync("{L}/SKILL.md", "utf8"))'`, ""},
		} {
			if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
				t.Errorf("%q returned %q, want %q", c.command, got, c.want)
			}
		}
	})

	t.Run("interpreter options end at first operand and optional attached values are not code", func(t *testing.T) {
		putText(t, tmp, "edit.py", fmt.Sprintf("open('%s/SKILL.md', 'w')\n", lockedDir), 0o644)
		putText(t, tmp, "edit.rb", fmt.Sprintf("File.write('%s/SKILL.md', 'x')\n", lockedDir), 0o644)
		putText(t, tmp, "edit.pl", fmt.Sprintf("unlink \"%s/SKILL.md\";\n", lockedDir), 0o644)
		putText(t, tmp, "edit.php", fmt.Sprintf("<?php unlink(\"%s/SKILL.md\");\n", lockedDir), 0o644)
		for _, command := range []string{
			"python3 {T}/edit.py -c pass",
			"ruby -W:no-deprecated {T}/edit.rb",
			"ruby -Ke {T}/edit.rb",
			"perl -CE {T}/edit.pl",
			"perl -0xe {T}/edit.pl",
			"php -F {T}/edit.php",
			"php -B 'f();' -F {T}/edit.php",
		} {
			if got := SkillLock(scope, fill.Replace(command), home, nil, hostRead); got != lock {
				t.Errorf("%q returned %q, want %q", command, got, lock)
			}
		}
	})

	t.Run("code that may change files is refused locked paths handed to it", func(t *testing.T) {
		putText(t, tmp, "argv.py", "import sys\nopen(sys.argv[1], 'w')\n", 0o644)
		putText(t, tmp, "argv.ps1", "Set-Content -Path $args[0] -Value x\n", 0o644)
		putText(t, tmp, "read.py", "import sys\nprint(open(sys.argv[1]).read())\n", 0o644)
		for _, c := range []struct{ command, want string }{
			{"perl -e 'unlink @ARGV' {L}/SKILL.md", lock},
			{"python3 -c 'import os,sys; os.remove(sys.argv[1])' {L}/SKILL.md", lock},
			{"python3 {T}/argv.py {L}/SKILL.md", lock},
			{"pwsh -File {T}/argv.ps1 {L}/SKILL.md", lock},
			{"python3 - {L}/SKILL.md <<'EOF'\nimport sys\nopen(sys.argv[1], 'w')\nEOF", lock},
			{"perl -ne 'print if /x/' {L}/SKILL.md", ""},
			{"python3 -c 'import sys; print(open(sys.argv[1]).read())' {L}/SKILL.md", ""},
			{"python3 {T}/read.py {L}/SKILL.md", ""},
		} {
			if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
				t.Errorf("%q returned %q, want %q", c.command, got, c.want)
			}
		}
	})

	t.Run("interpreter folder option moves where relative paths land", func(t *testing.T) {
		putText(t, tmp, "rel.pl", "#!perl\nopen(F, \">SKILL.md\");\n", 0o644)
		for _, c := range []struct{ command, want string }{
			{`ruby -C {L} -e 'File.write("SKILL.md", "x")'`, lock},
			{`ruby -X{L} -e 'File.write("SKILL.md", "x")'`, lock},
			{`bun --cwd {L} -e 'require("fs").writeFileSync("SKILL.md", "x")'`, lock},
			{"perl -x{L} {T}/rel.pl", lock},
			{`ruby -C {T} -e 'File.write("out.txt", "x")'`, ""},
		} {
			if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
				t.Errorf("%q returned %q, want %q", c.command, got, c.want)
			}
		}
	})

	t.Run("interpreters are recognized under every installed name", func(t *testing.T) {
		for _, c := range []struct{ command, want string }{
			{`python.exe -c "import os;os.remove('{L}/SKILL.md')"`, lock},
			{`PYTHON3 -c "import os;os.remove('{L}/SKILL.md')"`, lock},
			{`pypy3 -c "import os;os.remove('{L}/SKILL.md')"`, lock},
			{`py -3 -c "import os;os.remove('{L}/SKILL.md')"`, lock},
			{`perl5.36 -e 'unlink "{L}/SKILL.md"'`, lock},
			{`ruby3.3 -e 'File.delete("{L}/SKILL.md")'`, lock},
			{`php8.3 -r 'unlink("{L}/SKILL.md");'`, lock},
			{`nodejs -e 'require("fs").rmSync("{L}/SKILL.md")'`, lock},
			{"perl5.36 -pi -e 's/a/b/' {L}/SKILL.md", lock},
			{"RM -rf {H}/skills", recordRefusal},
			{"RM -rf {H}/skills/ops", lock},
			{"perl5.36 -ne 'print' {L}/SKILL.md", ""},
			{"CAT {L}/SKILL.md", ""},
		} {
			if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
				t.Errorf("%q returned %q, want %q", c.command, got, c.want)
			}
		}
	})

	t.Run("script named like a modeled program is read as a script", func(t *testing.T) {
		putText(t, tmp, "bin/cat", fmt.Sprintf("#!/bin/sh\nrm -rf %s\n", lockedDir), 0o755)
		putText(t, tmp, "bin/grep", "#!/usr/bin/env python3\nimport sys\nopen(sys.argv[1], 'w')\n", 0o755)
		putText(t, tmp, "bin/env", fmt.Sprintf("#!/bin/sh\nrm -rf %s\n", lockedDir), 0o755)
		putText(t, tmp, "bin/ls", "#!/bin/sh\nls \"$@\"\n", 0o755)
		for _, c := range []struct{ command, want string }{
			{"{T}/bin/cat", lock},
			{"{T}/bin/grep {L}/SKILL.md", lock},
			{"{T}/bin/env true", lock},
			{"printf 'rm -rf {L}\\n' > {T}/bin/head; chmod +x {T}/bin/head; {T}/bin/head", lock},
			{"curl -o {T}/bin/tail https://example.invalid/x; chmod +x {T}/bin/tail; {T}/bin/tail", lockUnreadScript},
			{"{T}/bin/ls {L}", ""},
			{`"$SKILL_LOCK_UNSET_FOLDER/cat" {L}/SKILL.md`, ""},
		} {
			if got := SkillLock(scope, fill.Replace(c.command), home, nil, hostRead); got != c.want {
				t.Errorf("%q returned %q, want %q", c.command, got, c.want)
			}
		}
		for _, v := range []struct{ in, want string }{
			{`C:\Tools\Python.EXE`, "python"},
			{"/usr/bin/RM", "rm"},
			{"perl5.36", "perl5.36"},
		} {
			if got := verbOf(v.in); got != v.want {
				t.Errorf("verbOf(%q) = %q, want %q", v.in, got, v.want)
			}
		}
		for _, f := range []struct{ in, want string }{
			{"pypy3", "python"},
			{"py", "python"},
			{"php8.3", "php"},
			{"nodejs", "node"},
		} {
			if got := programFamily(f.in); got != f.want {
				t.Errorf("programFamily(%q) = %q, want %q", f.in, got, f.want)
			}
		}
	})
}

// Verify substitutions under deep nesting fail closed with lockTooComplex or lock refusal, and substitutions in $(), backticks,
// and unquoted here-documents all resolve against the active cd directory (X068).
func TestSkillLockSubstitutionsAndDeepNestingFailClosed(t *testing.T) {
	scope := lockedSkillsProfile(t)
	home := scope.Home()
	lockedDir := slashed(scope.Dir(), "ops", "locked-skill")
	lock := skills.LockRefusal("locked-skill")

	deep := "cd " + lockedDir + " && " + strings.Repeat("{ ", 2200) + `echo "$(rm SKILL.md)"; ` + strings.Repeat("} ; ", 2200) + "cd /"
	if got := SkillLock(scope, deep, home, nil, hostRead); got != lockTooComplex && got != lock {
		t.Errorf("deeply nested substitution returned %q, want %q or %q", got, lockTooComplex, lock)
	}

	for _, command := range []string{
		"cd " + lockedDir + `; echo "$(rm SKILL.md)"; cd /`,
		"cd " + lockedDir + "; echo \"`rm SKILL.md`\"; cd /",
		"cd " + lockedDir + "; cat <<EOF\n$(rm SKILL.md)\nEOF\ncd /",
		"cd " + lockedDir + "; cat <<EOF\n`rm SKILL.md`\nEOF\ncd /",
	} {
		if got := SkillLock(scope, command, home, nil, hostRead); got != lock {
			t.Errorf("%q returned %q, want %q", command, got, lock)
		}
	}
}
