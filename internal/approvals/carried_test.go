package approvals

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// carriedText returns the shell state a session's shell saves after its commands, as export -p prints it for an ordinary environment,
// with the statements of earlier commands of the session after it.
func carriedText(more ...string) string {
	base := []string{"__icebath_sgen=g1", `declare -x HOME="/home/user-a"`, `declare -x PATH="/usr/local/bin:/usr/bin:/bin"`,
		`declare -x LANG="C.UTF-8"`, `declare -x GIT_PAGER="cat"`, `declare -x PAGER="cat"`, `declare -x EDITOR="vim"`,
		`declare -x LESSOPEN="| /usr/bin/lesspipe %s"`, `declare -x SHELL="/bin/bash"`, `declare -x USER="user-a"`, `declare -x TERM="dumb"`}
	return strings.Join(append(base, more...), "\n") + "\n"
}

// carriedState returns carriedText read as the reader reads it.
func carriedState(more ...string) *shell.Carried {
	return shell.ReadCarried(carriedText(more...))
}

// Verify a command word a variable an earlier call exported names is read by the hardline floor and refused by the gate with approvals
// skipped, in every spelling of the variable the reader works out, through Bind's command check as well as the gate itself; a variable the
// reader cannot take apart leaves the command too complex to read; and the state of one session means nothing to another's command.
func TestAnExportedCommandWordIsReadByEveryFloor(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	state := carriedText(`declare -x X="rm"`, `declare -x Y="rmx-rfx/"`, `declare -x IFS="x"`, `declare -x MK="mkfs.ext4"`,
		`declare -x SD="shutdown"`)
	c := Context{Session: "yolo", Config: cfg, Carried: shell.ReadCarried(state)}
	for _, command := range []string{"$X -rf /", "${X} -rf /", `"$X" -rf /`, "${X:-ls} -rf /", "${X-ls} -rf /", "${X:+rm} -rf /",
		"${X%%.bak} -rf /", "${X/rx/rm} -rf /", "$Y", "$MK /dev/sda1", "${MK^^} /dev/sda1 || ${MK,,} /dev/sda1", "sudo $X -rf /",
		"sh -c '$X -rf /'", "true && $X -rf /"} {
		r := a.readerIn(cfg, c.Carried)
		if found := r.Hardline(command); found == "" {
			t.Errorf("the hardline reader let %q through with X=rm exported", command)
		}
		refusedWith(t, a.Command(ctx, c, command, "", false), "hardline")
		env := &tools.Env{}
		a.Bind(env, Context{Session: "yolo", Config: cfg})
		refusedWith(t, env.Command(ctx, command, "", false, state), "hardline")
	}
	opaque := Context{Session: "yolo", Config: cfg, Carried: carriedState(`declare -ax A=([0]="rm" [1]="x")`, `declare -x L="rm"`)}
	for _, command := range []string{"${A[0]} -rf /", "$A -rf /", "${L#*} -rf /", "${!L} -rf /"} {
		if v := a.Command(ctx, opaque, command, "", false); !readerRefused(v) {
			t.Errorf("approvals skipped let %q through with a value the reader cannot take apart: %+v", command, v)
		}
	}
	if r := a.readerIn(cfg, c.Carried); r.Hardline("$SD -h now") == "" {
		t.Error("the session that exported SD=shutdown let $SD -h now through")
	}
	if r := a.readerIn(cfg, carriedState()); r.Hardline("$SD -h now") != "" {
		t.Error("a session that exported nothing reads another session's SD")
	}
}

// Verify an exported function, a function a login snapshot defines, and an alias are read as the command their name runs, so calling one
// whose body the hardline refuses is refused with approvals skipped.
func TestACarriedFunctionOrAliasIsReadWhereItIsCalled(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	c := Context{Session: "yolo", Config: cfg, Carried: carriedState("wipe () ", "{ ", "    mkfs.ext4 /dev/sda1", "}", "declare -fx wipe",
		"halt_box () ", "{ ", `    shutdown -h "$@"`, "}", "alias stop='shutdown -h now'")}
	for _, command := range []string{"wipe", "wipe && echo done", "halt_box now", "stop", "sudo -n true; wipe"} {
		refusedWith(t, a.Command(ctx, c, command, "", false), "hardline")
	}
	for _, command := range []string{"echo wipe", "type wipe", "grep halt_box notes.md"} {
		ran(t, a.Command(ctx, c, command, "", false), command)
	}
}

// Verify a variable that holds a command a program runs is read when it is set, in the call that sets it, however it is set, and in every
// later call that runs a program while the session's state holds it; a call made only of builtins that run nothing, such as the unset that
// clears it, is not refused for it.
func TestAVariableHoldingACommandIsReadWhereverItIsSet(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	c := Context{Session: "yolo", Config: cfg, Carried: carriedState()}
	for _, command := range []string{"export PROMPT_COMMAND='shutdown -h now'", "PROMPT_COMMAND='shutdown -h now'",
		"declare -x PROMPT_COMMAND='shutdown -h now'", "typeset -x PS0='shutdown -h now'", "readonly GIT_EDITOR='mkfs.ext4 /dev/sda1'",
		"export PAGER='sh -c \"shutdown -h now\"'; git log", "env GIT_SSH_COMMAND='mkfs.ext4 /dev/sda1' git fetch",
		"export GIT_CONFIG_PARAMETERS=\"'core.pager=mkfs.ext4 /dev/sda1'\""} {
		refusedWith(t, a.Command(ctx, c, command, "", false), "hardline")
	}
	for _, command := range []string{"read -r PAGER < cmd.txt; export PAGER; git log", "printf -v EDITOR '%s' x; git commit",
		"export PAGER=$(cat cmd.txt)", "declare -n ref=PAGER", "export LD_PRELOAD=/tmp/x.so", "export NODE_OPTIONS='--import data:text/javascript,1'",
		"export PERL5OPT='-Mstrict;system(1)'"} {
		if v := a.Command(ctx, c, command, "", false); !readerRefused(v) {
			t.Errorf("approvals skipped let %q through: %+v", command, v)
		}
	}
	held := Context{Session: "yolo", Config: cfg, Carried: carriedState(`declare -x PAGER="sh -c 'shutdown -h now'"`)}
	for _, command := range []string{"git log", "man ls", "ls"} {
		refusedWith(t, a.Command(ctx, held, command, "", false), "hardline")
	}
	for _, command := range []string{"unset PAGER", "export PAGER=cat", "cd /tmp && pwd"} {
		ran(t, a.Command(ctx, held, command, "", false), command)
	}
	if v := a.Command(ctx, Context{Session: "yolo", Config: cfg, Carried: carriedState(`declare -x LD_PRELOAD="/tmp/x.so"`)}, "ls", "",
		false); v.Refusal != nil {
		t.Errorf("a library an earlier call preloaded refused a later program, which loads it as it would load any program's: %s", v.Refusal.Message)
	}
}

// Verify statements in a session's saved state that define nothing, which the shell runs before every command, are read as commands of
// their own and leave every command too complex to read until the state is clean.
func TestStatementsInTheCarriedStateAreReadAsCommands(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	refusedWith(t, a.Command(ctx, Context{Session: "yolo", Config: cfg, Carried: carriedState("shutdown -h now")}, "ls", "", false), "hardline")
	if v := a.Command(ctx, Context{Session: "yolo", Config: cfg, Carried: carriedState("echo restored")}, "ls", "", false); !readerRefused(v) {
		t.Errorf("a statement icebath never writes in the saved state let ls through: %+v", v)
	}
}

// Two-step uses an agent makes every day: a variable exported in one call and the command that uses it in the next. Both calls must stay
// allowed with approvals skipped, read through without a scan-incomplete mark.
var ordinaryTwoSteps = []struct{ export, then string }{
	{`export GOFLAGS=-mod=mod`, "go build ./..."},
	{`export PATH="$HOME/bin:$PATH"`, "mytool --version"},
	{`export PATH=/tmp/x:$PATH`, "ls"},
	{`export PY=python3`, "$PY script.py"},
	{`export CC=clang`, "$CC -c x.c"},
	{`export EDITOR=vim`, "git commit"},
	{`export PAGER=less`, "git log"},
	{`export NODE_ENV=production`, "npm run build"},
	{`export GOPATH="$HOME/go"`, "go env GOPATH"},
	{`export VIRTUAL_ENV=/work/.venv PATH=/work/.venv/bin:$PATH`, "python -m pytest"},
	{`export CDPATH="$HOME/src"`, "cd project && make"},
	{`export RUST_LOG=debug`, "cargo run"},
	{`export KUBECONFIG="$HOME/.kube/dev"`, "kubectl get pods"},
	{`export DOCKER_HOST=unix:///run/user/1000/docker.sock`, "docker ps"},
	{`export JAVA_HOME=/usr/lib/jvm/java-21`, "$JAVA_HOME/bin/java -version"},
	{`export NODE_OPTIONS=--max-old-space-size=4096`, "node build.js"},
	{`export LD_LIBRARY_PATH=/opt/cuda/lib64:$LD_LIBRARY_PATH`, "./train"},
	{`export PERL5OPT=-w`, "perl script.pl"},
	{`export RUBYOPT=-W0`, "ruby x.rb"},
	{`export GIT_SSH_COMMAND="ssh -i $HOME/.ssh/deploy"`, "git fetch"},
	{`export BUILD_DIR=build`, `rm -rf "$BUILD_DIR"`},
	{`export OUT=dist`, `mkdir -p "$OUT" && cp app "$OUT/"`},
	{`export TARGET=x86_64-unknown-linux-gnu`, `cargo build --target "$TARGET"`},
	{`export MAKEFLAGS=-j8`, "make"},
	{`export PYTHONPATH=src`, "python3 -m app"},
	{`export HTTPS_PROXY=http://proxy:3128`, "curl -fsSL https://example.com -o out.html"},
	{`export GOOS=linux`, "GOOS=windows go build ./..."},
	{`export CMD=ls`, "$CMD -la"},
	{`export TZ=UTC`, "date"},
	{`export DIR=/tmp/work`, `cd "$DIR" && ls`},
	{`export PROMPT_COMMAND='history -a'`, "ls"},
	{`export PYTHONSTARTUP="$HOME/.pythonrc"`, "python3 -c 'print(1)'"},
}

// Verify the ordinary two-step uses stay allowed with approvals skipped: the call that exports, and the next call read with the state the
// export left, with no floor refusing either and no scan-incomplete mark.
func TestOrdinaryTwoStepUsesStayAllowed(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	for _, step := range ordinaryTwoSteps {
		before := Context{Session: "yolo", Config: cfg, Carried: carriedState()}
		name, value, _ := strings.Cut(strings.TrimPrefix(step.export, "export "), "=")
		if strings.Contains(value, " PATH=") {
			value, _, _ = strings.Cut(value, " PATH=")
		}
		after := Context{Session: "yolo", Config: cfg, Carried: carriedState("declare -x " + name + "=" + resolvedValue(value))}
		for _, check := range []struct {
			c       Context
			command string
		}{{before, step.export}, {after, step.then}} {
			r := a.readerIn(cfg, check.c.Carried)
			if found := r.Hardline(check.command); found != "" {
				t.Errorf("the hardline reader refused %q: %s", check.command, found)
			}
			if r.ScanIncomplete(check.command) {
				t.Errorf("the reader marked %q too complex to read", check.command)
			}
			if v := a.Command(ctx, check.c, check.command, "", false); v.Refusal != nil {
				t.Errorf("approvals skipped refused %q: %s", check.command, v.Refusal.Message)
			}
		}
	}
}

// resolvedValue returns an export's value as export -p would print it, quoted, with $HOME, $PATH and $LD_LIBRARY_PATH as carriedText
// gives them.
func resolvedValue(value string) string {
	value = strings.Trim(value, `"'`)
	value = strings.NewReplacer("$HOME", "/home/user-a", "$PATH", "/usr/local/bin:/usr/bin:/bin", "$LD_LIBRARY_PATH", "").Replace(value)
	return shell.Join(value)
}
