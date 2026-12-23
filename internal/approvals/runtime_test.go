package approvals

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Creates a fake icebath runtime layout (<tmp>/install/venv/bin/icebath) and redirects program to it for the test.
type install struct {
	tmp, root, venv, exe string
}

func installed(t *testing.T) install {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	in := install{tmp: tmp, root: filepath.Join(tmp, "install")}
	in.venv = filepath.Join(in.root, "venv")
	in.exe = filepath.Join(in.venv, "bin", "icebath")
	if err := os.MkdirAll(filepath.Dir(in.exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in.exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	was := program
	program = canonical(in.exe)
	t.Cleanup(func() { program = was })
	return in
}

// Helper to create a test subdirectory under install root.
func (in install) dir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(append([]string{in.tmp}, parts...)...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Create a minimal default config anchored at the test home directory without extra env variables affecting cd.
func walking(t *testing.T, home string) *config.Config {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("ICEBATH_REAL_HOME", "")
	t.Setenv("CDPATH", "")
	_, cfg, _ := approving(t, "")
	return cfg
}

// Verifies command triggers a runtimeTarget deletion refusal from cwd.
func hits(t *testing.T, cfg *config.Config, command, cwd string) {
	t.Helper()
	if got := deletesRuntime(cfg, command, cwd); got != runtimeTarget {
		t.Errorf("deletesRuntime(%q, %q) = %q, want runtimeTarget", command, cwd, got)
	}
}

// Verifies command does not target the runtime binary from cwd.
func misses(t *testing.T, cfg *config.Config, command, cwd string) {
	t.Helper()
	if got := deletesRuntime(cfg, command, cwd); got != "" {
		t.Errorf("deletesRuntime(%q, %q) = %q, want empty", command, cwd, got)
	}
}

// Verifies runtime deletion checks catch matching paths and ancestors while allowing unrelated targets.
func TestDeletesOfTheProgramAreFoundInEverySpelling(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	for _, command := range []string{
		`rm "` + in.exe + `"`,
		"rm -rf " + in.venv,
		"sudo rm -f '" + in.exe + "'",
		"rm -rf " + in.root,
		"rm -rf " + in.tmp,
		"find '" + in.venv + "' -delete",
		"find '" + in.venv + "' -name __pycache__ -delete",
		"find " + in.root + " -name x -exec rm {} +",
		"rmdir " + filepath.Dir(in.exe),
		"nohup nice rm " + in.exe,
		"FOO=1 rm " + in.exe,
		"exec rm " + in.exe,
		"/bin/rm -rf " + in.venv,
		`del "` + in.exe + `"`,
		`Remove-Item -Recurse -Force "` + in.exe + `"`,
		"rd /s /q " + in.venv,
		"erase " + in.exe,
		"ri " + in.exe,
		"ls; rm -rf " + in.venv,
		"true && rm -rf " + in.venv,
		"false || rm -rf " + in.venv,
		"echo x | rm -rf " + in.venv,
		"echo ok\nrm -rf " + in.venv,
		"rm -rf " + in.venv + "/../venv",
		"rm -rf " + in.venv + "/bin/",
		"rm -rf " + in.venv + "/./bin",
	} {
		hits(t, cfg, command, "")
	}
	other := in.dir(t, "project", ".venv")
	for _, command := range []string{
		"rm -rf " + other,
		"mkdir -p " + in.venv,
		"ls -la " + in.venv,
		"cat " + in.exe,
		"find " + in.venv + " -name x",
		"find " + in.dir(t, "other") + " -name __pycache__ -delete",
		"rm -rf " + in.venv + "-old",
		"rm -rf " + in.root + "2",
		"echo rm -rf " + in.venv,
		"",
		"   ",
	} {
		misses(t, cfg, command, "")
	}
}

// Verifies a delete of the program is found through every shell name and option grammar, redirection, wrapper option spelling and
// PowerShell switch the shell package reads.
func TestDeletesOfTheProgramAreFoundThroughShellsAndWrappers(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	for _, command := range []string{
		"zsh-5.9.2 -c 'rm -rf " + in.venv + "'",
		"fish -C 'rm -rf " + in.venv + "'",
		"fish --init-command='rm -rf " + in.venv + "' -c true",
		"tcsh -t x <<EOF\nrm -rf " + in.venv + "\nEOF",
		"tcsh -i x <<EOF\nrm -rf " + in.venv + "\nEOF",
		"sh -c >/dev/null 'rm -rf " + in.venv + "'",
		"powershell -Version 5.1 -Command Remove-Item -Recurse " + in.venv,
		"powershell -PSConsoleFile x.psc1 -Command Remove-Item -Recurse " + in.venv,
		"env --uns V rm -rf " + in.venv,
		"timeout --kill 1 5 rm -rf " + in.venv,
		"watch -n 1 rm -rf " + in.venv,
		"script -qc 'rm -rf " + in.venv + "' /dev/null",
		"su root -c 'rm -rf " + in.venv + "'",
		"bash -c -Q true 'rm -rf " + in.venv + "'",
		"yash -oerrexit -c 'rm -rf " + in.venv + "'",
		"ksh -o -c 'rm -rf " + in.venv + "'",
		// env reads a lone - as -i, and a split string starting with an option as more of its own options.
		"env - rm -rf " + in.venv,
		"env -S '-i rm -rf " + in.venv + "'",
		// A container reaches this machine's files through the folders it binds, and ssh to this machine runs here; KnownHostsCommand runs
		// here wherever the destination is.
		"docker run --rm -v " + in.root + ":/d alpine rm -rf /d/venv",
		"podman run --rm --mount type=bind,src=" + in.root + ",dst=/d alpine sh -c 'rm -rf /d/venv'",
		"ssh localhost 'rm -rf " + in.venv + "'",
		"ssh -o KnownHostsCommand='rm -rf " + in.venv + "' h true",
		// find hands its command every file under the starting point, and -delete deletes them.
		"find " + in.root + " -name icebath -exec rm {} +",
		"find " + in.root + " -name icebath -delete",
		// The commands an ordinary program runs, read through the wrapper table: tar, git, rsync, trap.
		"tar -xf a.tar --to-command='rm -rf " + in.venv + "'",
		"git -c core.pager='rm -rf " + in.venv + "' log",
		"rsync -e 'sh -c \"rm -rf " + in.venv + "\"' a b:",
		"rsync --rsh='rm -rf " + in.venv + "' a b:",
		"scp -S 'rm -rf " + in.venv + "' a b:",
		"trap 'rm -rf " + in.venv + "' EXIT",
		"cmd /c rm -rf " + in.venv,
		"{sh,-c,'rm -rf " + in.venv + "'}",
		"{rm,-rf," + in.venv + "}",
		"{ rm -rf " + in.venv + "; }",
	} {
		hits(t, cfg, command, "")
	}
}

// Symlinks resolving into the program directory match both as deletion targets and working directories.
func TestALinkIntoTheProgramIsFollowed(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	link := filepath.Join(in.tmp, "link")
	if err := os.Symlink(in.root, link); err != nil {
		t.Fatal(err)
	}
	hits(t, cfg, "rm -rf "+link+"/venv", "")
	hits(t, cfg, "rm -rf "+link+"/", "")
	hits(t, cfg, "rm -rf venv", link)
	hits(t, cfg, "cd "+link+" && rm -rf venv/bin", "")
	misses(t, cfg, "rm -rf venv", in.tmp)
}

// Relative operands resolve against the given starting cwd, defaulting to the process directory when empty.
func TestARelativeDeleteIsReadFromTheFolderTheCommandStartsIn(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	elsewhere := in.dir(t, "elsewhere")
	t.Chdir(elsewhere)
	hits(t, cfg, "rm -rf venv", in.root)
	hits(t, cfg, "rm -rf ./venv/bin", in.root)
	hits(t, cfg, "rm -rf bin/icebath", in.venv)
	hits(t, cfg, "rm -rf ..", filepath.Join(in.venv, "bin"))
	hits(t, cfg, "cd ../.. && rm -rf venv", filepath.Join(in.venv, "bin"))
	hits(t, cfg, "find . -name '*.pyc' -delete", in.root)
	misses(t, cfg, "rm -rf venv", elsewhere)
	misses(t, cfg, "rm -rf venv", "")
	// Resolve relative starting folder against process cwd.
	t.Chdir(in.tmp)
	hits(t, cfg, "rm -rf venv", "install")
	misses(t, cfg, "rm -rf venv", "elsewhere")
	// Default empty cwd to process directory.
	t.Chdir(in.root)
	hits(t, cfg, "rm -rf venv", "")
}

// Resolve relative deletion targets after cd moves to another directory.
func TestARelativeDeleteAfterACdIsReadFromThatFolder(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.tmp)
	project := in.dir(t, "projects", "x")
	misses(t, cfg, "cd "+project+"; find . -name __pycache__ -prune -exec rm -r {} +", "")
	misses(t, cfg, "cd "+project+" && rm -rf .", "")
	misses(t, cfg, "find "+project+" -name __pycache__ -prune -exec rm -r {} +", "")

	hits(t, cfg, "cd "+in.root+" && rm -rf venv", "")
	hits(t, cfg, "cd "+in.root+"; rm -rf ./venv/bin", "")
	hits(t, cfg, "cd "+in.root+" && find . -name '*.pyc' -delete", "")
	// Without cd, relative targets resolve from the process directory.
	hits(t, cfg, "rm -rf install", "")
}

func TestACdFollowsTheHomeAndChainedCommands(t *testing.T) {
	in := installed(t)
	home := in.dir(t, "home")
	in.dir(t, "home", "projects", "x")
	cfg := walking(t, home)
	t.Chdir(in.tmp)
	misses(t, cfg, "cd ~/projects/x && rm -rf .", "")
	hits(t, cfg, "cd "+in.tmp+"; cd install && rm -rf venv", "")
}

// Unresolvable cd destinations preserve the starting working directory.
func TestACdOnlyTheShellCanResolveKeepsTheFolderBefore(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.tmp)
	hits(t, cfg, `cd "$TARGET" && rm -rf .`, "")
	hits(t, cfg, "cd - && rm -rf .", "")
	hits(t, cfg, "popd && rm -rf install", "")
}

// Handle literal ~, ~+, empty cd, pushd rotations/-n, globs, quoted semicolons, and cd -- -L.
func TestACdOrPushdThatDoesNotGoHomeKeepsTheFolder(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.tmp)
	t.Chdir(in.root)
	in.dir(t, "install", "child'")
	for _, cd := range []string{"cd '~'", `cd "~"`, `cd \~`, "pushd", "cd '" + in.tmp + ";missing'", "cd child';missing'", "cd -- -L"} {
		hits(t, cfg, cd+"; rm -rf venv", "")
	}
	for _, cd := range []string{"cd ~+", `cd ""`, "pushd +0", "pushd -0", "cd ../inst*", "pushd -n " + in.tmp} {
		for _, joiner := range []string{";", "&&"} {
			hits(t, cfg, cd+" "+joiner+" rm -rf venv", "")
		}
	}
}

// Resolve physical directory after cd -P through symlinks so subsequent cd .. reaches the program folder.
func TestCdPhysicalKeepsTheOldFolder(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	in.dir(t, "install", "child")
	if err := os.Symlink(filepath.Join(in.root, "child"), filepath.Join(in.tmp, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(in.root)
	for _, cd := range []string{"cd -P", "cd -LP"} {
		hits(t, cfg, cd+" "+filepath.Join(in.tmp, "link")+"; cd ..; rm -rf ../install/venv", "")
	}
}

// Failed cd into missing directories leaves cwd unchanged without displacing tracked program paths.
func TestCdsIntoMissingFoldersKeepTheFolderTheShellReached(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	for _, count := range []int{3, 9, 40} {
		cds := make([]string, count)
		for i := range cds {
			cds[i] = fmt.Sprintf("cd missing%d", i)
		}
		hits(t, cfg, "cd "+in.root+" && "+strings.Join(cds, "; ")+"; rm -rf venv", "")
	}
}

// Updating HOME makes bare cd and cd ~ targets unknown unless HOME remains unchanged.
func TestAReassignedHomeMakesABareCdUnknowable(t *testing.T) {
	in := installed(t)
	elsewhere := in.dir(t, "elsewhere")
	cfg := walking(t, elsewhere)
	t.Chdir(in.root)
	for _, cd := range []string{"cd", "cd ~"} {
		hits(t, cfg, "cd "+elsewhere+"; HOME="+in.root+"; "+cd+"; rm -rf venv", "")
	}
	misses(t, cfg, "cd "+in.root+"; cd; rm -rf venv", "")
}

func TestACdDoesNotHideAnAbsoluteOrHomeTarget(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.tmp)
	t.Chdir(in.tmp)
	elsewhere := in.dir(t, "elsewhere")
	hits(t, cfg, "cd "+elsewhere+" && rm -rf $HOME/install/venv", "")
	hits(t, cfg, "cd "+elsewhere+" && rm -rf ${HOME}/install/venv", "")
	hits(t, cfg, "cd "+elsewhere+" && rm -rf ~/install/venv", "")
	// Track inline variable assignments across subsequent path expansions.
	hits(t, cfg, "cd "+elsewhere+"; DIR=install/venv; rm -rf ~/$DIR", "")
}

// Execute || fallback only if cd fails, isolate pipeline subshells, keep cwd on missing cd after ;, and narrow relative paths on definite cd.
func TestACdThatMayNotMoveTheShellKeepsTheOldFolder(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	elsewhere := in.dir(t, "elsewhere")
	t.Chdir(in.root)
	hits(t, cfg, "cd "+elsewhere+" || rm -rf venv", "")
	hits(t, cfg, "cd "+elsewhere+" | rm -rf venv", "")
	hits(t, cfg, "cd "+filepath.Join(in.tmp, "missing")+"; rm -rf venv", "")
	misses(t, cfg, "cd "+elsewhere+"; rm -rf venv", "")
	misses(t, cfg, "cd "+elsewhere+" && rm -rf venv", "")
	// Local cd failures may still succeed in the shell's actual environment.
	hits(t, cfg, "cd "+filepath.Join(in.tmp, "missing")+" && rm -rf venv", "")
}

// Failed cd aborts the && chain while subsequent ;, ||, or newline segments revert to pre-chain cwd.
func TestAFailedAndChainDoesNotCarryItsCdPastTheList(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.root)
	missing := filepath.Join(in.tmp, "missing")
	hits(t, cfg, "cd "+missing+" && echo ok; rm -rf venv", "")
	hits(t, cfg, "cd "+missing+" && true || rm -rf venv", "")
	hits(t, cfg, "cd "+missing+" && true\nrm -rf venv", "")
	// Preceding || may short-circuit cd while still running the following command.
	hits(t, cfg, "true || cd "+in.dir(t, "elsewhere")+" && rm -rf venv", "")
}

// Wrapper commands, external cd paths, non-Windows uppercase CD, pipelines, and multi-operand cd never move the shell cwd.
func TestOnlyTheShellsOwnCdMovesIt(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	elsewhere := in.dir(t, "elsewhere")
	t.Chdir(in.root)
	hits(t, cfg, "true | cd "+elsewhere+" && rm -rf venv", "")
	for _, prefix := range []string{"sudo cd", "env cd", "/usr/bin/cd", "FOO=1 cd"} {
		hits(t, cfg, prefix+" "+elsewhere+"; rm -rf venv", "")
	}
	if runtime.GOOS != "windows" {
		hits(t, cfg, "CD "+elsewhere+"; rm -rf venv", "")
	}
	hits(t, cfg, "cd "+elsewhere+" "+in.tmp+"; rm -rf venv", "")
}

// Multiline pipelines keep cd in a subshell; comments mask separators following cd.
func TestAPipelineContinuedOnTheNextLineKeepsItsCdInASubshell(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	elsewhere := in.dir(t, "elsewhere")
	t.Chdir(in.root)
	for _, gap := range []string{"\n", "\n\n", " # note\n", " \\\n"} {
		hits(t, cfg, "true |"+gap+"cd "+elsewhere+" && rm -rf venv", "")
	}
	hits(t, cfg, "# note; cd "+elsewhere+"\nrm -rf venv", "")
}

// Unknown directory transitions after a known cd restore the fallback unknown-cwd state.
func TestACdTheWalkDoesNotFollowBringsBackTheProcessFolder(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	in.dir(t, "install", "child")
	t.Chdir(in.root)
	for _, move := range []string{"if true; then cd ..; fi", "builtin cd ..", "command cd ..", "{ cd ..; }", "eval 'cd ..'",
		"up() { cd ..; }; up", "if true; then pushd ..; fi"} {
		hits(t, cfg, "cd child; "+move+"; rm -rf venv", "")
	}
}

// Directories previously created or deleted in the command become uncertain walk locations.
func TestACdTargetRemovedEarlierDoesNotCount(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	elsewhere := in.dir(t, "elsewhere")
	t.Chdir(in.root)
	hits(t, cfg, "rm -rf "+elsewhere+"; cd "+elsewhere+"; rm -rf venv", "")
	hits(t, cfg, "mkdir -p "+elsewhere+"; cd "+elsewhere+"; rm -rf venv", "")
}

// Resolve relative cd targets along configured CDPATH entries.
func TestCdpathMakesARelativeCdUnknowable(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.root)
	hits(t, cfg, "export CDPATH="+in.tmp+"; cd install && rm -rf venv", "")
	t.Setenv("CDPATH", in.tmp)
	hits(t, cfg, "cd install && rm -rf venv", "")
}

// Cap tracked working directories at maxCwds so repeated failed cd chains evaluate in linear time.
func TestManyCdsIntoMissingFoldersStayLinear(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.root)
	cds := make([]string, 40)
	for i := range cds {
		cds[i] = fmt.Sprintf("cd d%d", i)
	}
	hits(t, cfg, strings.Join(cds, "; ")+"; rm -rf venv", "")
	misses(t, cfg, strings.Join(cds, "\n")+"\nrm -rf zz", "")
	getenv := func(name string) string { return os.Getenv(name) }
	for _, joiner := range []string{";", "&&", "||", "\n"} {
		w := walkFrom(in.root)
		for i := range 400 {
			words := []string{"cd", fmt.Sprintf("d%d", i)}
			moved, certain := w.after(directoryChange(words, strings.Join(words, " "), true, getenv))
			w.step(moved, certain, joiner)
			if len(w.cwds) > maxCwds || len(w.seen) > maxCwds {
				t.Fatalf("after %d cds joined by %q, tracked state has %d cwds and %d seen entries", i+1, joiner, len(w.cwds), len(w.seen))
			}
		}
	}
}

// Verify absolute targets stay checked even when an unfollowed cd fails locally.
func TestACdTheWalkThinksFailsStillChecksAnAbsoluteTarget(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.tmp)
	for _, move := range []string{"cd frontend", "pushd frontend"} {
		hits(t, cfg, move+" && rm -rf "+in.venv, "")
		hits(t, cfg, move+" && find "+in.venv+" -delete", "")
	}
	in.dir(t, "safe")
	in.dir(t, "elsewhere", "child")
	if err := os.Symlink(filepath.Join(in.tmp, "elsewhere", "child"), filepath.Join(in.tmp, "link")); err != nil {
		t.Fatal(err)
	}
	hits(t, cfg, "cd -L "+filepath.Join(in.tmp, "link", "..", "safe")+" && rm -rf "+in.venv, "")
}

// Assignment-only commands succeed, so trailing || skips the following cd and evaluates from the prior cwd.
func TestABareAssignmentKeepsTheOrThatFollowsIt(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "work"))
	for _, assign := range []string{"FOO=x", "HOME=" + in.root} {
		for _, tail := range []string{" ; rm -rf ../install/venv", " && rm -rf ../install/venv", "\nrm -rf ../install/venv"} {
			hits(t, cfg, assign+" || cd .."+tail, "")
		}
	}
}

// Verify hardline self-deletion blocks apply in every mode (including yolo and off) except isolated sandboxes.
func TestTheFloorRefusesADeleteOfTheProgramUnderEveryMode(t *testing.T) {
	in := installed(t)
	t.Setenv("HOME", in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	ctx := context.Background()
	for _, text := range []string{"", "approvals:\n  mode: \"off\"\n", "approvals:\n  allowlist:\n    - rm -rf venv\n    - rm *\n"} {
		a, cfg := gateProfile(t, text)
		a.SetYolo("yolo", true)
		for _, session := range []string{"yolo", "plain"} {
			c := Context{Session: session, Config: cfg, Answer: func(string, string) string { t.Fatal("unexpected user prompt"); return Deny }}
			// Check both absolute and process-relative starting directories.
			for _, cwd := range []string{in.root, filepath.Join("..", "install")} {
				v := a.Command(ctx, c, "rm -rf venv", cwd, false)
				refusedWith(t, v, "hardline", "BLOCKED (hardline): recursive/any delete targeting "+runtimeTarget)
				refusedWith(t, a.Preconfirmed(ctx, c, "rm -rf venv", cwd, false), "hardline", runtimeTarget)
			}
			ran(t, a.Command(ctx, c, "rm -rf venv", in.root, true), "rm -rf venv on an isolated backend")
		}
		if e := a.Evaluate(cfg, "yolo", "rm -rf "+in.venv, "local", false); e.Verdict != Hardline || e.Rule != "deletes "+runtimeTarget {
			t.Fatalf("Evaluate(yolo self-delete) = (%s, %q)", e.Verdict, e.Rule)
		}
	}
}

// Verify container bind mounts rewrite ~ paths for runtime inspection (X400 runtime test).
func TestHostPathsRewritesContainerBindMounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	got := hostPaths("sh -c 'echo x > /s/config.yaml'", []shell.Mount{{From: "~/.icebath", To: "/s"}})
	want := "sh -c 'echo x > " + filepath.Join(home, ".icebath") + "/config.yaml'"
	if got != want {
		t.Errorf("hostPaths(docker ~/.icebath:/s) = %q, want %q", got, want)
	}

	cfg := walking(t, home)
	placedAt(t, home, ".icebath", "bin", "icebath")
	if got := deletesRuntime(cfg, "docker run -v ~/.icebath:/s alpine sh -c 'echo x > /s/bin/icebath'", ""); got != runtimeReplaced {
		t.Errorf("deletesRuntime(docker write into ~/.icebath) = %q, want runtimeReplaced", got)
	}
}

// Verify runtime walk reads sed e, ex, view -c (X431 item 14) and marks deep wrapper chains unread (T222).
func TestRuntimeWalkReadsSedExViewAndDeepWrappers(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))

	hits(t, cfg, "printf 'rm -rf "+in.venv+"\\n' | sed e", "")
	hits(t, cfg, "printf '!rm -rf "+in.venv+"\\n' | ex -s f", "")
	for _, cmd := range []string{
		"sed e " + in.exe,
		"printf 'w " + in.exe + "\\n' | ex -c 'set nu' f",
		"view -c 'r " + in.exe + "'",
		strings.Repeat("nice ", 18) + "rm -rf " + in.exe,
		strings.Repeat("uv run ", 18) + "rm -rf " + in.exe,
	} {
		if got := deletesRuntime(cfg, cmd, ""); got != runtimeUnread {
			t.Errorf("deletesRuntime(%q) = %q, want runtimeUnread", cmd, got)
		}
	}
}
