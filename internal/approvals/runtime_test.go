package approvals

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// A program icebath runs from, laid out under a folder of the test as upstream's fake_runtime lays out a venv: <tmp>/install/venv/bin/icebath.
// The walk guards it in place of the test binary until the test ends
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

// A folder of the install's folder made for the test
func (in install) dir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(append([]string{in.tmp}, parts...)...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Settings of a profile with nothing set, with the home of the user given, and nothing else of the environment that moves a cd
func walking(t *testing.T, home string) *config.Config {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("ICEBATH_REAL_HOME", "")
	t.Setenv("CDPATH", "")
	_, cfg, _ := approving(t, "")
	return cfg
}

// The command is refused as a delete of the program, started in the folder given
func hits(t *testing.T, cfg *config.Config, command, cwd string) {
	t.Helper()
	if got := deletesRuntime(cfg, command, cwd); got != runtimeTarget {
		t.Errorf("%q started in %q deletes %q, want the program", command, cwd, got)
	}
}

// The command deletes nothing of the program, started in the folder given
func misses(t *testing.T, cfg *config.Config, command, cwd string) {
	t.Helper()
	if got := deletesRuntime(cfg, command, cwd); got != "" {
		t.Errorf("%q started in %q deletes %q, want nothing", command, cwd, got)
	}
}

// Every spelling of a delete names the program, its folder or a folder holding it, and a delete of anything else, or a command that
// deletes nothing, is no hit (upstream tests/agent/test_runtime_self_protection.py)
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

// A path through a link that leads into the program's folder is its folder, both as the word of a delete and as the folder the command
// starts in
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

// The folder the command starts in is where its relative words are read from, the process's own folder only when none is given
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
	// A folder given relative is read from the process's own
	t.Chdir(in.tmp)
	hits(t, cfg, "rm -rf venv", "install")
	misses(t, cfg, "rm -rf venv", "elsewhere")
	// With no folder given the process's own is where the shell starts
	t.Chdir(in.root)
	hits(t, cfg, "rm -rf venv", "")
}

// A relative target after a cd is read from the folder the cd went to (upstream #143691)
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
	// No cd at all: the relative target is read from the process's folder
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

// A cd only the shell can resolve keeps the folder it started in
func TestACdOnlyTheShellCanResolveKeepsTheFolderBefore(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.tmp)
	hits(t, cfg, `cd "$TARGET" && rm -rf .`, "")
	hits(t, cfg, "cd - && rm -rf .", "")
	hits(t, cfg, "popd && rm -rf install", "")
}

// A quoted or escaped ~ names a folder called ~, ~+ is the folder itself, cd "" stays, a bare pushd or pushd +N or -N rotates the stack,
// pushd -n never moves, a glob is the shell's, a ; inside quotes is no separator, and cd -- -L names a folder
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

// cd -P enters the target of a link, so a later cd .. may come back to the program's folder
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

// Each cd into a missing folder fails and leaves the shell where it was, however many of them: the program's folder is never pushed out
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

// A HOME the command sets makes a bare cd and cd ~ unknowable, and a cd home with HOME untouched goes to the user's home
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
	// A variable the command sets is put in as the shell puts it in
	hits(t, cfg, "cd "+elsewhere+"; DIR=install/venv; rm -rf ~/$DIR", "")
}

// || runs the delete only when the cd failed, a cd in a pipeline runs in a subshell, and after ; a cd into a missing folder leaves the
// shell where it was. A cd that surely moved the shell clears the relative target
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
	// A cd that fails here may succeed in the shell's own folder
	hits(t, cfg, "cd "+filepath.Join(in.tmp, "missing")+" && rm -rf venv", "")
}

// A failing cd skips the rest of its && chain, and a later ;, || or newline command runs where the shell was before the chain
func TestAFailedAndChainDoesNotCarryItsCdPastTheList(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.root)
	missing := filepath.Join(in.tmp, "missing")
	hits(t, cfg, "cd "+missing+" && echo ok; rm -rf venv", "")
	hits(t, cfg, "cd "+missing+" && true || rm -rf venv", "")
	hits(t, cfg, "cd "+missing+" && true\nrm -rf venv", "")
	// After a || the cd itself may be skipped while the delete still runs
	hits(t, cfg, "true || cd "+in.dir(t, "elsewhere")+" && rm -rf venv", "")
}

// sudo cd, env cd, /usr/bin/cd, CD outside windows, a cd in a pipeline and cd with two operands never move the shell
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

// A pipeline continued on the next line keeps its cd in a subshell, and a comment hides the separators around a cd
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

// After a cd the walk follows, a later change of folder it cannot follow brings back the folder only the shell knows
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

// A folder an earlier command may have removed or made is no surer a place to stand
func TestACdTargetRemovedEarlierDoesNotCount(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	elsewhere := in.dir(t, "elsewhere")
	t.Chdir(in.root)
	hits(t, cfg, "rm -rf "+elsewhere+"; cd "+elsewhere+"; rm -rf venv", "")
	hits(t, cfg, "mkdir -p "+elsewhere+"; cd "+elsewhere+"; rm -rf venv", "")
}

// With CDPATH set, a relative cd may enter a folder found along it
func TestCdpathMakesARelativeCdUnknowable(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.root)
	hits(t, cfg, "export CDPATH="+in.tmp+"; cd install && rm -rf venv", "")
	t.Setenv("CDPATH", in.tmp)
	hits(t, cfg, "cd install && rm -rf venv", "")
}

// Forty cds into missing folders are read in linear time: the folders the walk keeps never pass maxCwds, however many cds there are, so
// each command is read from a bounded set of folders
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
				t.Fatalf("after %d cds joined by %q the walk keeps %d and %d folders", i+1, joiner, len(w.cwds), len(w.seen))
			}
		}
	}
}

// The terminal session's folder is not the process's, so a cd the walk thinks fails may succeed there: the absolute target after it is
// still read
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

// An assignment alone succeeds, so a || after it skips the cd and the delete is read from the folder before it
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

// The floor refuses a delete of the program read from the folder the command starts in whatever the mode, yolo and Mode Never among
// them, and the dry run says so. An isolated backend, which cannot reach the program, runs it
func TestTheFloorRefusesADeleteOfTheProgramUnderEveryMode(t *testing.T) {
	in := installed(t)
	t.Setenv("HOME", in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	ctx := context.Background()
	for _, text := range []string{"", "approvals:\n  mode: \"off\"\n", "approvals:\n  allowlist:\n    - rm -rf venv\n    - rm *\n"} {
		a, cfg := gateProfile(t, text)
		a.SetYolo("yolo", true)
		for _, session := range []string{"yolo", "plain"} {
			c := Context{Session: session, Config: cfg, Answer: func(string, string) string { t.Fatal("a person was asked"); return Deny }}
			// The folder as the terminal gives it, and relative to the process's own
			for _, cwd := range []string{in.root, filepath.Join("..", "install")} {
				v := a.Command(ctx, c, "rm -rf venv", cwd, false)
				refusedWith(t, v, "hardline", "BLOCKED (hardline): recursive/any delete targeting "+runtimeTarget)
				refusedWith(t, a.Preconfirmed(ctx, c, "rm -rf venv", cwd, false), "hardline", runtimeTarget)
			}
			ran(t, a.Command(ctx, c, "rm -rf venv", in.root, true), "rm -rf venv on an isolated backend")
		}
		if e := a.Evaluate(cfg, "yolo", "rm -rf "+in.venv, "local", false); e.Verdict != Hardline || e.Rule != "deletes "+runtimeTarget {
			t.Fatalf("the dry run of a delete of the program says %s %q", e.Verdict, e.Rule)
		}
	}
}
