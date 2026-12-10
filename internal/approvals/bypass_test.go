package approvals

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// One command the floor reads, and what it does to the running program: one of the runtime acts, or "" for nothing
type floorCase struct {
	name, command, want string
}

// Each command does its act to the program, or nothing when want is empty, started in the process's own folder
func actsAll(t *testing.T, cfg *config.Config, cases []floorCase) {
	t.Helper()
	for _, c := range cases {
		if got := deletesRuntime(cfg, c.command, ""); got != c.want {
			t.Errorf("%s: %q reads as %q, want %q", c.name, c.command, got, c.want)
		}
	}
}

// A program icebath runs from at the path under a folder of the test, guarded in place of the test binary until the test ends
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

// Every way GDO closed of reaching the program past the first word of a line: a command after &, inside ( ), { }, $( ), backquotes, after
// then, do or !; behind a wrapper with options; carried as code by sh -c, eval, env -S, a pipe into sh or a here-string; spelled by a glob,
// a brace or a parameter default; and each act beside a delete: a move, a copy over it, rsync --delete, a redirect, tee, dd, truncate,
// sed -i, curl -o, go build -o, chmod, a kill of its process and a package manager removing it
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
		{"a glob of the program's name", "rm -f " + bin + "/icebat*", runtimeTarget},
		{"a brace expansion", "rm -rf " + in.root + "/{other,venv}", runtimeTarget},
		{"a parameter default", "rm -rf ${ICEBATH_W4_UNSET:-" + in.venv + "}", runtimeTarget},

		{"a move of it", "mv " + in.exe + " " + filepath.Join(src, "moved"), runtimeReplaced},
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
		{"a kill of $PPID", "kill $PPID", runtimeStopped},
		{"a kill of every process", "kill -9 -1", runtimeStopped},
		{"a kill of every process after --", "kill -- -1", runtimeStopped},
		{"a kill of its group", "kill -- -" + strconv.Itoa(processGroup()), runtimeStopped},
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
		{"an npm install of a version", "npm install -g icebath@2.0.0", runtimeUninstalled},
	})
}

// A version spec pip reads, the package's name then ==, >=, ~= or != and a version, names the package as @ or - does for other managers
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

// Each wrapper, carrier, spelling and act aimed at anything but the program is let through: the floor refuses only what reaches it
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

		{"a move of another file", "mv " + other + " " + filepath.Join(work, "moved"), ""},
		{"a copy over another file", "cp " + filepath.Join(src, "x") + " " + other, ""},
		{"a copy into the program's folder under another name", "cp " + other + " " + bin + "/", ""},
		{"rsync --delete into another folder", "rsync -a --delete " + src + "/ " + work, ""},
		{"a redirect onto another file", "echo x > " + other, ""},
		{"tee onto another file", "echo x | tee " + other, ""},
		{"dd onto another file", "dd if=/dev/zero of=" + other + " bs=1 count=1", ""},
		{"truncate of another file", "truncate -s 0 " + other, ""},
		{"sed -i on another file", "sed -i s/a/b/ " + other, ""},
		{"curl -o another file", "curl -o " + other + " https://acme.invalid/x", ""},
		{"go build -o another file", "go build -o " + other + " ./cmd/tool", ""},
		{"chmod of another file", "chmod 000 " + other, ""},
		{"a symbolic link to the program", "ln -s " + in.exe + " " + filepath.Join(work, "link"), ""},

		{"a kill of another pid", "kill 123456789", ""},
		{"a kill with signal 0", "kill -0 " + pid, ""},
		{"a list of signals", "kill -l", ""},
		{"pkill of another name", "pkill w4-no-such-program", ""},
		{"pgrep of its name", "pgrep icebath", ""},
		{"pkill by another user", "pkill -u 4000000123", ""},
		{"killall of another name", "killall w4-no-such-program", ""},

		{"apt remove of another package", "apt remove w4-other-package", ""},
		{"apt install of a package whose name starts with the program's", "apt install icebath-tools", ""},
		{"brew upgrade when brew did not install it", "brew upgrade", ""},
		{"npm install of another package", "npm install left-pad", ""},
	})
}

// An upgrade of every package replaces the program only through the manager whose tree holds it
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
		{"brew upgrade of the package", "brew upgrade icebath", runtimeUninstalled},
		{"brew upgrade of another package", "brew upgrade w4-other-package", ""},
		{"apt upgrade", "apt upgrade", ""},
		{"npm update", "npm update -g", ""},
	})
}
