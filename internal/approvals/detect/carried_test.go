package detect

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verify the self-protection guard reads a command with the shell state the session's earlier commands left: a kill named through an
// exported variable (on the line and in a shell's -c string), a function the state defines, and the startup file an exported BASH_ENV
// names for every shell the command starts are read as the command's own; a line of builtins that start no shell does not read the
// startup file.
func TestLifecycleReadsTheCarriedShellState(t *testing.T) {
	const pid = 424242
	state := shell.ReadCarried(`declare -x K="kill"` + "\n" + `declare -x SIG="-9"` + "\n" + "stop () \n{ \n    kill -9 424242\n}\n")
	for _, cmd := range []string{"$K -9 424242", "${K} -TERM 424242", `"$K" $SIG 424242`, "stop", "sh -c '$K -9 424242'"} {
		if hit, reason := (Guard{}).Scan(cmd, "", pid, nil, state); hit == "" && reason == "" {
			t.Errorf("Scan(%q) with K=kill exported let the kill of the server through", cmd)
		}
	}
	dir := t.TempDir()
	startup := filepath.Join(dir, "startup.sh")
	if err := os.WriteFile(startup, []byte("kill -9 424242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state = shell.ReadCarried("declare -x BASH_ENV=" + strs.Quote(startup) + "\n")
	if hit, reason := (Guard{}).Scan("bash -c 'echo hi'", dir, pid, nil, state); hit == "" && reason == "" {
		t.Error("a shell the command starts sources the carried BASH_ENV, which kills the server, and the guard let it through")
	}
	if hit, reason := (Guard{}).Scan("cd /tmp && echo hi", dir, pid, nil, state); hit != "" || reason != "" {
		t.Errorf("a line of builtins that start no shell read the carried BASH_ENV: %q %q", hit, reason)
	}
}

// Verify the self-repo guard reads the shell state the session's earlier commands left: an exported GIT_DIR naming the checkout's
// repository, an exported CDPATH a cd follows into the checkout, and a command word an exported variable names.
func TestSelfRepoReadsTheCarriedShellState(t *testing.T) {
	root := checkout(t)
	other := outside(t)
	read := func(command, cwd string, state *shell.Carried) string {
		return findRewrite(shell.Lexer{}.In(state), command, repoResolve(cwd, string(filepath.Separator), nil), root, 0,
			func() map[string]string { return carriedEnv(nil, state) }, nil)
	}
	gitDir := shell.ReadCarried("declare -x GIT_DIR=" + strs.Quote(filepath.Join(root, ".git")) + "\n")
	if op := read("git reset --hard", other, gitDir); op != "git reset" {
		t.Errorf("git reset --hard with GIT_DIR naming the checkout's repository exported = %q, want \"git reset\"", op)
	}
	if op := read("git reset --hard", other, nil); op != "" {
		t.Errorf("git reset --hard outside the checkout with nothing exported = %q, want none", op)
	}
	cdpath := shell.ReadCarried("declare -x CDPATH=" + strs.Quote(filepath.Dir(root)) + "\n")
	if op := read("cd icebath && git reset --hard", other, cdpath); op != "git reset" {
		t.Errorf("cd into the checkout through an exported CDPATH, then git reset --hard = %q, want \"git reset\"", op)
	}
	if op := read(`$G reset --hard`, root, shell.ReadCarried(`declare -x G="git"`+"\n")); op != "git reset" {
		t.Errorf("$G reset --hard with G=git exported = %q, want \"git reset\"", op)
	}
}
