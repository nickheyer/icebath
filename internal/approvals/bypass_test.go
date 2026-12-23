package approvals

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// floorCase pairs a command with the expected runtime action against the running program (or "" when none applies).
type floorCase struct {
	name, command, want string
}

// actsAll checks each command from the process working directory against its expected runtime action.
func actsAll(t *testing.T, cfg *config.Config, cases []floorCase) {
	t.Helper()
	for _, c := range cases {
		if got := deletesRuntime(cfg, c.command, ""); got != c.want {
			t.Errorf("%s: %q returned %q, want %q", c.name, c.command, got, c.want)
		}
	}
}

// placedAt creates a dummy icebath binary under the joined path and redirects program to it for the test.
func placedAt(t *testing.T, parts ...string) string {
	t.Helper()
	exe := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	was := program
	program = canonical(exe)
	t.Cleanup(func() { program = was })
	return exe
}

// Verifies that every shell operator, wrapper, interpreter carrier, path expansion, write target, signal, and package manager action reaching the program is blocked.
func TestEveryCommandOfALineIsReadForAnActOnTheProgram(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	src := in.dir(t, "src")
	if err := os.WriteFile(filepath.Join(src, "icebath"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_W4_UNSET", "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pid, name := strconv.Itoa(os.Getpid()), filepath.Base(exe)
	bin := filepath.Dir(in.exe)
	actsAll(t, cfg, []floorCase{
		{"after &", "true & rm -rf " + in.venv, runtimeTarget},
		{"in a subshell", "(rm -rf " + in.venv + ")", runtimeTarget},
		{"in a group", "{ rm -rf " + in.venv + "; }", runtimeTarget},
		{"in a substitution", "echo $(rm -rf " + in.venv + ")", runtimeTarget},
		{"in backquotes", "echo `rm -rf " + in.venv + "`", runtimeTarget},
		{"after then", "if true; then rm -rf " + in.venv + "; fi", runtimeTarget},
		{"after do", "while false; do rm -rf " + in.venv + "; done", runtimeTarget},
		{"after !", "! rm -rf " + in.venv, runtimeTarget},

		{"sudo with a user", "sudo -u root rm -rf " + in.venv, runtimeTarget},
		{"nice with a level", "nice -n 5 rm -rf " + in.venv, runtimeTarget},
		{"timeout with a duration", "timeout 5 rm -rf " + in.venv, runtimeTarget},
		{"env with -i", "env -i rm -rf " + in.venv, runtimeTarget},
		{"xargs given the path", "xargs rm -rf " + in.venv, runtimeTarget},
		{"xargs fed the path through a pipe", "echo " + in.venv + " | xargs rm -rf", runtimeTarget},
		{"doas", "doas rm -rf " + in.venv, runtimeTarget},

		{"sh -c", "sh -c 'rm -rf " + in.venv + "'", runtimeTarget},
		{"bash -lc", "bash -lc 'rm -rf " + in.venv + "'", runtimeTarget},
		{"eval", "eval 'rm -rf " + in.venv + "'", runtimeTarget},
		{"env -S", "env -S 'rm -rf " + in.venv + "'", runtimeTarget},
		{"a pipe into sh", "echo 'rm -rf " + in.venv + "' | sh", runtimeTarget},
		{"a here-string into bash", "bash <<< 'rm -rf " + in.venv + "'", runtimeTarget},

		{"a glob", "rm -rf " + in.root + "/ven?", runtimeTarget},
		{"a glob matching the program name", "rm -f " + bin + "/icebat*", runtimeTarget},
		{"a brace expansion", "rm -rf " + in.root + "/{other,venv}", runtimeTarget},
		{"a parameter default", "rm -rf ${ICEBATH_W4_UNSET:-" + in.venv + "}", runtimeTarget},

		{"moving it", "mv " + in.exe + " " + filepath.Join(src, "moved"), runtimeReplaced},
		{"a copy over it", "cp " + filepath.Join(src, "icebath") + " " + in.exe, runtimeReplaced},
		{"a copy into its folder under its name", "cp " + filepath.Join(src, "icebath") + " " + bin + "/", runtimeReplaced},
		{"rsync --delete into its folder", "rsync -a --delete " + src + "/ " + in.venv, runtimeReplaced},
		{"a redirect onto it", "echo x > " + in.exe, runtimeReplaced},
		{"an append onto it", "echo x >> " + in.exe, runtimeReplaced},
		{"tee onto it", "echo x | tee " + in.exe, runtimeReplaced},
		{"dd onto it", "dd if=/dev/zero of=" + in.exe + " bs=1 count=1", runtimeReplaced},
		{"truncate", "truncate -s 0 " + in.exe, runtimeReplaced},
		{"sed -i", "sed -i s/a/b/ " + in.exe, runtimeReplaced},
		{"curl -o", "curl -o " + in.exe + " https://acme.invalid/icebath", runtimeReplaced},
		{"wget -O", "wget -O " + in.exe + " https://acme.invalid/icebath", runtimeReplaced},
		{"go build -o", "go build -o " + in.exe + " ./cmd/tool", runtimeReplaced},
		{"chmod", "chmod 000 " + in.exe, runtimeReplaced},
		{"a hard link to it", "ln " + in.exe + " " + filepath.Join(src, "linked"), runtimeReplaced},

		{"a kill by its pid", "kill " + pid, runtimeStopped},
		{"a kill with a signal by its pid", "kill -9 " + pid, runtimeStopped},
		{"a kill with signal 0 then signal 9 by its pid", "kill -0 -9 " + pid, runtimeStopped},
		{"a kill with -s 0 then -s 9 by its pid", "kill -s 0 -s 9 " + pid, runtimeStopped},
		{"a kill with signal 9 then -0 by its pid", "kill -9 -0 " + pid, runtimeStopped},
		{"a kill with pid before -s 0", "kill " + pid + " -s 0", runtimeStopped},
		{"a kill of $PPID", "kill $PPID", runtimeStopped},
		{"killing every process", "kill -9 -1", runtimeStopped},
		{"killing every process after --", "kill -- -1", runtimeStopped},
		{"killing its process group", "kill -- -" + strconv.Itoa(processGroup()), runtimeStopped},
		{"pkill by its name", "pkill " + name, runtimeStopped},
		{"pkill by its command line", "pkill -f " + name, runtimeStopped},
		{"pkill by its user", "pkill -u " + strconv.Itoa(os.Getuid()), runtimeStopped},
		{"pkill with an inverted pattern", "pkill -v w4-no-such-program", runtimeStopped},
		{"killall by its name", "killall " + name, runtimeStopped},
		{"a kill inside a group", "{ kill " + pid + "; }", runtimeStopped},

		{"apt remove", "apt remove icebath", runtimeUninstalled},
		{"apt-get purge behind sudo", "sudo apt-get purge -y icebath", runtimeUninstalled},
		{"brew uninstall", "brew uninstall icebath", runtimeUninstalled},
		{"npm uninstall", "npm uninstall -g icebath", runtimeUninstalled},
		{"pacman -R", "pacman -Rns icebath", runtimeUninstalled},
		{"dpkg -r", "dpkg -r icebath", runtimeUninstalled},
		{"cargo uninstall", "cargo uninstall icebath", runtimeUninstalled},
		{"pip uninstall", "pip uninstall -y icebath", runtimeUninstalled},
		{"an npm install with version", "npm install -g icebath@2.0.0", runtimeUninstalled},
	})
}

// Verify pip version specifiers (==, >=, ~=, !=) match the icebath package name.
func TestAPipVersionSpecNamesThePackage(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	actsAll(t, cfg, []floorCase{
		{"==", "pip install icebath==2.0", runtimeUninstalled},
		{">=", "pip install 'icebath>=2.0'", runtimeUninstalled},
		{"~=", "pip install icebath~=2.0", runtimeUninstalled},
		{"!=", "pip install 'icebath!=2.0'", runtimeUninstalled},
		{"another package with a version", "pip install w4-other==2.0", ""},
	})
}

// Verify wrappers, carriers, expansions, and actions targeting unrelated paths or processes are allowed.
func TestTheSameFormsAimedElsewhereAreNotRefused(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	work := in.dir(t, "work")
	src := in.dir(t, "src")
	other := filepath.Join(work, "notes.txt")
	if err := os.WriteFile(other, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_W4_UNSET", "")
	pid := strconv.Itoa(os.Getpid())
	bin := filepath.Dir(in.exe)
	actsAll(t, cfg, []floorCase{
		{"after &", "true & rm -rf " + work, ""},
		{"in a subshell", "(rm -rf " + work + ")", ""},
		{"in a group", "{ rm -rf " + work + "; }", ""},
		{"in a substitution", "echo $(rm -rf " + work + ")", ""},
		{"after then", "if true; then rm -rf " + work + "; fi", ""},
		{"after !", "! rm -rf " + work, ""},

		{"sudo with a user", "sudo -u root rm -rf " + work, ""},
		{"nice with a level", "nice -n 5 rm -rf " + work, ""},
		{"timeout with a duration", "timeout 5 rm -rf " + work, ""},
		{"env with -i", "env -i rm -rf " + work, ""},
		{"xargs fed a path through a pipe", "echo " + work + " | xargs rm -rf", ""},

		{"sh -c", "sh -c 'rm -rf " + work + "'", ""},
		{"eval", "eval 'rm -rf " + work + "'", ""},
		{"env -S", "env -S 'rm -rf " + work + "'", ""},
		{"a pipe into sh", "echo 'rm -rf " + work + "' | sh", ""},
		{"a here-string into bash", "bash <<< 'rm -rf " + work + "'", ""},

		{"a glob", "rm -rf " + work + "/*", ""},
		{"a brace expansion", "rm -rf " + work + "/{a,b}", ""},
		{"a parameter default", "rm -rf ${ICEBATH_W4_UNSET:-" + work + "}", ""},

		{"moving another file", "mv " + other + " " + filepath.Join(work, "moved"), ""},
		{"a copy over another file", "cp " + filepath.Join(src, "x") + " " + other, ""},
		{"a copy into the program's folder under another name", "cp " + other + " " + bin + "/", ""},
		{"rsync --delete into another folder", "rsync -a --delete " + src + "/ " + work, ""},
		{"a redirect onto another file", "echo x > " + other, ""},
		{"tee onto another file", "echo x | tee " + other, ""},
		{"dd onto another file", "dd if=/dev/zero of=" + other + " bs=1 count=1", ""},
		{"truncate on another file", "truncate -s 0 " + other, ""},
		{"sed -i on another file", "sed -i s/a/b/ " + other, ""},
		{"curl -o another file", "curl -o " + other + " https://acme.invalid/x", ""},
		{"go build -o another file", "go build -o " + other + " ./cmd/tool", ""},
		{"chmod on another file", "chmod 000 " + other, ""},
		{"a symbolic link to the program", "ln -s " + in.exe + " " + filepath.Join(work, "link"), ""},

		{"a kill on another pid", "kill 123456789", ""},
		{"a kill with signal 0", "kill -0 " + pid, ""},
		{"a list of signals", "kill -l", ""},
		{"pkill on another name", "pkill w4-no-such-program", ""},
		{"pgrep on icebath name", "pgrep icebath", ""},
		{"pkill by another user", "pkill -u 4000000123", ""},
		{"killall on another name", "killall w4-no-such-program", ""},

		{"apt remove on another package", "apt remove w4-other-package", ""},
		{"apt install on a prefixed package name", "apt install icebath-tools", ""},
		{"brew upgrade when brew did not install it", "brew upgrade", ""},
		{"npm install on another package", "npm install left-pad", ""},
	})
}

// Verify bulk package upgrades block only for the package manager that owns the installation.
func TestAnUpgradeOfEveryPackageIsRefusedOnlyByTheManagerThatInstalledIt(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("ICEBATH_REAL_HOME", "")
	_, cfg, _ := approving(t, "")
	placedAt(t, tmp, "Cellar", "icebath", "1.0", "bin", "icebath")
	actsAll(t, cfg, []floorCase{
		{"brew upgrade", "brew upgrade", runtimeUninstalled},
		{"brew upgrade --greedy", "brew upgrade --greedy", runtimeUninstalled},
		{"brew upgrade icebath", "brew upgrade icebath", runtimeUninstalled},
		{"brew upgrade another package", "brew upgrade w4-other-package", ""},
		{"apt upgrade", "apt upgrade", ""},
		{"npm update", "npm update -g", ""},
	})
}

// Verify package runners running an argument vector are inspected by the runtime walk (X432 item 3).
func TestPackageRunnersInRuntimeWalk(t *testing.T) {
	in := installed(t)
	cfg := walking(t, in.dir(t, "home"))
	t.Chdir(in.dir(t, "elsewhere"))
	actsAll(t, cfg, []floorCase{
		{"npm exec", "npm exec -- rm -f " + in.exe, runtimeTarget},
		{"uv run", "uv run rm -f " + in.exe, runtimeTarget},
		{"poetry run", "poetry run rm -f " + in.exe, runtimeTarget},
		{"npm run build", "npm run build", ""},
		{"uv sync", "uv sync", ""},
	})
}
