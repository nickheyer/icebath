package approvals

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// blockedScripts returns the profile cache directory used for saved blocked scripts.
func blockedScripts(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "blocked-scripts")
}

// savedTo extracts the saved script path from a refusal message.
var savedTo = regexp.MustCompile(`saved to (\S+\.sh)`)

// shlexQuote quotes word using POSIX shell single-quoting rules.
func shlexQuote(word string) string {
	if word != "" && !shlexUnsafe.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'"
}

var shlexUnsafe = regexp.MustCompile(`[^\w@%+=:,./-]`)

// absent reports whether path does not exist.
func absent(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err != nil
}

func TestParserLimitBlockSavesThePayloadForTheUser(t *testing.T) {
	_, cfg, _ := approving(t, "")
	command := "python3 -c '" + strings.Repeat("x = 1; ", 900) + "'"
	refusal := hardlineRefusal(cfg, detect.ParserLimit, command)
	if refusal.Outcome != "hardline" || !strings.Contains(refusal.Message, "RECOVERY") || !strings.Contains(refusal.Message, "blocked-scripts") {
		t.Fatalf("the parser limit block is %+v", refusal)
	}
	found := savedTo.FindStringSubmatch(refusal.Message)
	if found == nil {
		t.Fatalf("refusal missing saved script path: %s", refusal.Message)
	}
	saved := found[1]
	if filepath.Dir(saved) != blockedScripts(cfg) || !strings.HasPrefix(filepath.Base(saved), "blocked-") {
		t.Fatalf("command saved to unexpected path %s", saved)
	}
	data, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.HasPrefix(body, "#!/usr/bin/env bash\n") || !strings.HasSuffix(body, "\n"+command+"\n") {
		t.Fatalf("unexpected saved script contents:\n%s", body)
	}
	if !strings.Contains(body, "# guard has not read it: review all of it before running it yourself.\n") {
		t.Fatalf("saved script missing review warning:\n%s", body)
	}
	// Neither the refusal nor the saved script should suggest executing the uninspected file.
	for _, text := range []string{refusal.Message, body} {
		if strings.Contains(text, "bash "+saved) || strings.Contains(text, "then run") {
			t.Fatalf("refusal or saved script suggests executing saved file:\n%s", text)
		}
	}
	if !strings.Contains(refusal.Message, "Your command was saved to "+saved+" for the user to review. ") ||
		!strings.Contains(refusal.Message, "Do not run the payload from a file") || !strings.HasSuffix(refusal.Message, recoverySteps) {
		t.Fatalf("unexpected refusal message: %s", refusal.Message)
	}
}

func TestSaveFailureStillGivesTheRecoverySteps(t *testing.T) {
	_, cfg, _ := approving(t, "")
	// Place a regular file at the cache path so saving the blocked script fails.
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache"), []byte("taken"), 0o600); err != nil {
		t.Fatal(err)
	}
	message := hardlineRefusal(cfg, detect.ParserLimit, "python3 -c 'x'").Message
	if !strings.Contains(message, "RECOVERY") || !strings.Contains(message, "smaller commands") || strings.Contains(message, "saved to") {
		t.Fatalf("unexpected refusal when save fails: %s", message)
	}
	for _, advice := range []string{"bash /path/script.sh", "write_file", "bash "} {
		if strings.Contains(message, advice) {
			t.Fatalf("unsaved refusal includes unexpected advice %q: %s", advice, message)
		}
	}
	if !strings.HasSuffix(message, recoveryPrefix+recoverySteps) {
		t.Fatalf("recovery steps missing after recovery prefix: %s", message)
	}
}

func TestRealHardlineBlockSavesNothing(t *testing.T) {
	_, cfg, _ := approving(t, "")
	refusal := hardlineRefusal(cfg, "recursive delete of root filesystem", "rm -rf --no-preserve-root /")
	if strings.Contains(refusal.Message, "RECOVERY") || !strings.Contains(refusal.Message, "unconditional blocklist") || refusal.Outcome != "hardline" {
		t.Fatalf("a hardline block is %+v", refusal)
	}
	if !absent(t, blockedScripts(cfg)) {
		t.Fatal("a hardline block saved its command")
	}
}

func TestEveryBlockOfAnUnreadPayloadRecovers(t *testing.T) {
	_, cfg, _ := approving(t, "")
	unread := []string{detect.ParserLimit, detect.MalformedExec, "recursive delete of root filesystem" + detect.FallbackSuffix}
	// Without a command string, skip saving and append recovery steps immediately.
	for _, description := range unread {
		if message := hardlineRefusal(cfg, description, "").Message; !strings.HasSuffix(message, recoveryPrefix+recoverySteps) {
			t.Fatalf("block for %q returned %s", description, message)
		}
	}
	if !absent(t, blockedScripts(cfg)) {
		t.Fatal("empty command unexpectedly created a saved script")
	}
	// With a command string, save it for user review.
	for _, description := range unread {
		message := hardlineRefusal(cfg, description, "printf '%s' long").Message
		if !savedTo.MatchString(message) || !strings.Contains(message, recoveryPrefix+"Your command was saved to ") {
			t.Fatalf("block for %q returned %s", description, message)
		}
	}
	// Descriptions that only contain the fallback suffix mid-string are not treated as parser-limit blocks.
	if message := hardlineRefusal(cfg, detect.FallbackSuffix+" of the disk", "printf x").Message; strings.Contains(message, "RECOVERY") {
		t.Fatalf("normal hardline block unexpectedly included recovery steps: %s", message)
	}
}

func TestOldSavedPayloadsAreCleaned(t *testing.T) {
	_, cfg, _ := approving(t, "")
	dir := blockedScripts(cfg)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	long := time.Unix(1, 0)
	write := func(name string, old bool) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if old {
			if err := os.Chtimes(path, long, long); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	stale, fresh, other := write("blocked-1-dead.sh", true), write("blocked-2-live.sh", false), write("notes.txt", true)
	folder := filepath.Join(dir, "blocked-3-folder.sh")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(folder, long, long); err != nil {
		t.Fatal(err)
	}
	hardlineRefusal(cfg, detect.ParserLimit, "python3 -c 'y'")
	if !absent(t, stale) {
		t.Fatal("a saved script older than a week stays")
	}
	// Newer scripts, unrelated files, and directories remain untouched.
	for _, kept := range []string{fresh, other, folder} {
		if absent(t, kept) {
			t.Fatalf("%s was removed", kept)
		}
	}
}

func TestDenyRefusalSaysWhatBlockedIt(t *testing.T) {
	refusal := userDenyRefusal("rm -rf *")
	if refusal.Outcome != "user_deny" || !strings.Contains(refusal.Message, "user-defined deny rule 'rm -rf *' (approvals.deny in config.yaml)") ||
		!strings.Contains(refusal.Message, "explicitly forbidden") {
		t.Fatalf("the deny refusal is %+v", refusal)
	}
	// Unparseable commands refuse with guidance rather than claiming a specific rule match.
	refusal = userDenyRefusal(detect.ParserLimit)
	if refusal.Outcome != "user_deny" || !strings.Contains(refusal.Message, "too deeply nested or too large for the approvals.deny rules") ||
		!strings.HasSuffix(refusal.Message, "Do NOT retry or rephrase it: run smaller, simpler commands.") ||
		strings.Contains(refusal.Message, "user-defined deny rule") {
		t.Fatalf("the parser limit deny refusal is %+v", refusal)
	}
}

// denyReader creates a command detector configured for cfg's profile.
func denyReader(cfg *config.Config) *detect.Reader {
	return detect.New(detect.Options{Profile: cfg.Profile()})
}

// denying writes an approvals.deny config containing patterns and returns the loaded Config.
func denying(t *testing.T, patterns ...string) *config.Config {
	t.Helper()
	text := "approvals:\n  deny: []\n"
	if len(patterns) > 0 {
		text = "approvals:\n  deny:\n"
		for _, pattern := range patterns {
			text += "    - '" + strings.ReplaceAll(pattern, "'", "''") + "'\n"
		}
	}
	_, cfg, _ := approving(t, text)
	return cfg
}

// Spellings of git push --force x through a shell's name or option grammar, a redirection, or a wrapper, each of which the deny rules
// must see through.
var shellGrammarDenials = []string{
	// Shells installed under other names, shells outside the POSIX family, and multi-call binaries.
	"fish -c 'git push --force x'", "tcsh -c 'git push --force x'", "zsh-5.9.2 -c 'git push --force x'",
	"/usr/bin/bash-static -c 'git push --force x'", "rzsh -c 'git push --force x'", "fish --command='git push --force x'",
	"busybox sh -c 'git push --force x'", "toybox sh -c 'git push --force x'",
	// Redirections between the shell and its command string.
	"sh -c >/dev/null 'git push --force x'", "bash -c 2>&1 'git push --force x'", "bash 2>&1 -c 'git push --force x'",
	// Shell option grammars: zsh under sh option letters, ksh93 -o with an optional value, yash -o, fish -C, and unknown letters.
	"zsh --emulate rksh -b -c 'git push --force x'", "ksh -o -c 'git push --force x'", "yash -oerrexit -c 'git push --force x'",
	"fish -C 'git push --force x'", "bash -c -Q true 'git push --force x'",
	// Abbreviated long options of wrappers, and options a wrapper's table does not know.
	"sudo --us root sh -c 'git push --force x'", "timeout --kill 1 5 sh -c 'git push --force x'", "su --comm 'git push --force x'",
	"flock --time 5 /tmp/l -c 'git push --force x'", "env --uns V git push --force x", "env --frob V git push --force x",
	"chrt -T 1000 -P 2000 0 git push --force x",
	// Wrappers that run a command from an expression, through a shell, or on another machine or in a container.
	"watch -n 1 git push --force x", "ssh host git push --force x", "ssh -p 22 host 'git push --force x'",
	"script -qc 'git push --force x' /dev/null", "docker exec -it c git push --force x", "parallel ::: 'git push --force x'",
	`find . -maxdepth 0 -exec git push --force x \;`, "kubectl exec pod -- git push --force x", "tmux new-session -d 'git push --force x'",
	"sg wheel -c 'git push --force x'", "ssh -o RemoteCommand='git push --force x' host", "podman run --rm img git push --force x",
	"strace -f git push --force x", "wsl -e git push --force x", "su root -c 'git push --force x'",
}

func TestDenyRulesReadEverySpelling(t *testing.T) {
	// Empty deny rules block nothing, including commands exceeding parser limits.
	cfg := denying(t)
	for _, command := range []string{"git push --force origin main", strings.Repeat("env -S '${SYNTHETIC}' ", 60) + "ls"} {
		if got := userDeny(denyReader(cfg), cfg, command); got != "" {
			t.Fatalf("with no rules, %q was blocked by %q", command, got)
		}
	}
	cfg = denying(t, "git push --force*")
	if got := userDeny(denyReader(cfg), cfg, `git pu""sh --force origin main`); got != "git push --force*" {
		t.Fatalf("quoted command blocked by %q, want git push --force*", got)
	}
	// Options between -c and its string, shell option grammars, clustered wrapper options, and carried su and flock strings.
	for _, command := range []string{"bash -c -- 'git push --force origin main'", "sh -c -e 'git push --force x'", "zsh -c- 'git push --force x'",
		"bash -rcfile /dev/null -c 'git push --force x'", "ksh -c -o errexit 'git push --force x'", "sudo -Eu root git push --force x",
		"doas git push --force x", "su -lc 'git push --force x'", "runuser -u deploy -c 'git push --force x'",
		"flock /tmp/lock -c 'git push --force x'"} {
		if got := userDeny(denyReader(cfg), cfg, command); got != "git push --force*" {
			t.Errorf("%q blocked by %q, want git push --force*", command, got)
		}
	}
	for _, command := range shellGrammarDenials {
		if got := userDeny(denyReader(cfg), cfg, command); got != "git push --force*" {
			t.Errorf("%q blocked by %q, want git push --force*", command, got)
		}
	}
	// Shell quoting is stripped during rule matching, while literal whitespace/escapes inside quotes stay distinct.
	cfg = denying(t, "git status", "rm -rf /important*")
	for _, command := range []string{`git "status"`, "git 'status'", `git \status`, "git \"sta\\\ntus\"", `rm -rf "/important/data"`} {
		if got := userDeny(denyReader(cfg), cfg, command); got == "" {
			t.Fatalf("%q is not blocked", command)
		}
	}
	for _, command := range []string{`git "sta tus"`, `git "st\atus"`} {
		if got := userDeny(denyReader(cfg), cfg, command); got != "" {
			t.Fatalf("%q is blocked by %q", command, got)
		}
	}
	// Rule matching is case-insensitive and reports the configured pattern casing.
	cfg = denying(t, "Git Status")
	if got := userDeny(denyReader(cfg), cfg, "GIT status"); got != "Git Status" {
		t.Fatalf("case-folded rule match returned %q, want Git Status", got)
	}
}

func TestDenyRefusesWhatItCouldNotReadThrough(t *testing.T) {
	t.Setenv("SYNTHETIC", "")
	os.Unsetenv("SYNTHETIC")
	cfg := denying(t, "sudo", "sudo *")
	r := denyReader(cfg)
	unread := []string{
		// Nine eval levels inside a shell carrier exceed the nesting limit.
		"env -S '${SYNTHETIC} bash -c \"" + strings.Repeat("eval ", 9) + "sudo -n id -u\"'",
		// Unresolved carrier chains rescan the remaining arguments at each step until the budget is exhausted.
		strings.Repeat("env -S '${SYNTHETIC}' ", 60) + "ls",
		// Nested env -S splitting beyond the parser limit.
		"env " + strings.Repeat("-S '${SYNTHETIC}' ", 9) + "-S 'sudo -n id -u'",
	}
	for _, command := range unread {
		if got := userDeny(r, cfg, command); got != detect.ParserLimit {
			t.Fatalf("unreadable command %.80q returned %q, want %q", command, got, detect.ParserLimit)
		}
		if refusal := floor(r, cfg, command, "", true); refusal == nil || refusal.Outcome != "user_deny" ||
			refusal.Message != userDenyRefusal(detect.ParserLimit).Message {
			t.Fatalf("unreadable command %.80q returned refusal %+v", command, refusal)
		}
	}
	// Readable commands match rules, including eight eval levels inside a carrier.
	for _, command := range []string{"eval 'sudo -n id -u'", "eval -- '-x; sudo -n id -u'", "env -S '${SYNTHETIC} sudo -n id -u'",
		"env " + strings.Repeat("-S '${SYNTHETIC}' ", 8) + "-S 'sudo -n id -u'",
		"env -S '${SYNTHETIC} bash -c \"" + strings.Repeat("eval ", 8) + "sudo -n id -u\"'"} {
		if got := userDeny(r, cfg, command); got != "sudo *" {
			t.Fatalf("%.80q is blocked by %q", command, got)
		}
	}
}

func TestDenyReadsLongBenignCommandsThrough(t *testing.T) {
	cfg := denying(t, "sudo", "sudo *")
	r := denyReader(cfg)
	carriers := "printf %s " + strings.Repeat("x", 3000)
	for range 5 {
		carriers = "bash -c " + shlexQuote(carriers)
	}
	script := strings.Repeat("printf %s "+strings.Repeat("x", 90)+"; true\n", 400)
	script = script[:len(script)-1]
	// Each command scan gets a work budget proportional to supported nesting depth.
	for _, command := range []string{
		strings.Repeat("eval ", 5) + "printf %s " + strings.Repeat("x", 3000),
		strings.Repeat("eval ", 5) + shlexQuote("printf %s "+strings.Repeat("x", 20000)+";"),
		carriers,
		strings.Repeat("eval ", 5) + shlexQuote(script),
		"bash <<'EOF'\n" + script + "\n" + script[:20000] + "\nEOF",
	} {
		if got := userDeny(r, cfg, command); got != "" {
			t.Fatalf("%.80q is blocked by %q", command, got)
		}
	}
}

func TestFloorsRunInOrder(t *testing.T) {
	cfg := denying(t, "ls *")
	r := denyReader(cfg)
	if refusal := floor(r, cfg, "rm -rf /", "", false); refusal == nil || refusal.Outcome != "hardline" ||
		!strings.HasPrefix(refusal.Message, "BLOCKED (hardline): ") {
		t.Fatalf("hardline command refusal = %+v", refusal)
	}
	if refusal := floor(r, cfg, "ls -la", "", false); refusal == nil || refusal.Outcome != "user_deny" || !strings.Contains(refusal.Message, "'ls *'") {
		t.Fatalf("blocked command refusal = %+v", refusal)
	}
	// Piped password input to sudo is treated as guessing unless the profile sets a sudo password.
	if refusal := floor(r, cfg, "echo hunter2 | sudo -S whoami", "", false); refusal == nil || refusal.Outcome != "hardline" ||
		!strings.Contains(refusal.Message, "Do not pipe passwords to 'sudo -S'") {
		t.Fatalf("guessed sudo password refusal = %+v", refusal)
	}
	if refusal := floor(r, cfg, "echo hunter2 | sudo -S whoami", "", true); refusal != nil {
		t.Fatalf("configured sudo password unexpectedly refused: %+v", refusal)
	}
	if refusal := floor(r, cfg, "echo hello", "", false); refusal != nil {
		t.Fatalf("harmless command unexpectedly refused: %+v", refusal)
	}
}

func TestDeleteOfTheRunningProgramIsBlocked(t *testing.T) {
	_, cfg, _ := approving(t, "")
	if program == "" {
		t.Fatal("test binary path is empty")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(exe)
	for _, command := range []string{"rm -f '" + exe + "'", "rm -rf '" + dir + "'", "PROGRAM_DIR='" + dir + "'; rm -rf \"$PROGRAM_DIR\"",
		"export PROGRAM_DIR='" + dir + "' && rm -rf $PROGRAM_DIR", "sudo rm -rf '" + dir + "'", "find '" + dir + "' -delete"} {
		if got := deletesRuntime(cfg, command, ""); got != "this runtime's own icebath binary" {
			t.Fatalf("deletesRuntime(%q) = %q, want runtimeTarget", command, got)
		}
	}
	other := filepath.Join(t.TempDir(), "elsewhere")
	for _, command := range []string{"rm -rf '" + other + "'", "ls '" + dir + "'", "", "find '" + dir + "' -name x"} {
		if got := deletesRuntime(cfg, command, ""); got != "" {
			t.Fatalf("deletesRuntime(%q) = %q, want empty", command, got)
		}
	}
}

func TestQuotedSubscriptsAreEvaluated(t *testing.T) {
	for command, want := range map[string]bool{
		"test -v 'a[x]'": true, "test -f foo": false, "cargo test -v": false, "echo 'open": true, "a[0]=1": true, "builtin -- test -v x": true,
		"! test -v x": true, "time -p unset x": true, "X=1 Y=2 let x": true, "printf -vname x": true, "printf '%s' x": false, "test -? x": true,
		"test -[v] x": true, "[[ x ]]": true, "command -v ls": false, "test x\\\n -v": true, "printf x \\": true,
	} {
		if got := subscripted(command); got != want {
			t.Errorf("subscripted(%q) = %v, want %v", command, got, want)
		}
	}
}

// Package-level shell substitutions built dynamically to avoid triggering static scanners.
var (
	sub  = "$(" + "id" + ")"
	tick = "`" + "id" + "`"
)

func TestSimpleCommandsStaySimple(t *testing.T) {
	for _, command := range []string{
		"git status",
		"cargo bench --manifest-path layers/layer3/Cargo.toml --bench standardized_criterion -- '^layer3/write/file-wal/batch-(10|1000|10000)$'",
		`grep -r "a|b;c" src`, "grep foo\\;bar file.txt", "echo $HOME", "pytest -k '(a and b)'", "python -c 'import sys'",
		// Literal operands on builtins that evaluate subscripts.
		"test -f foo", "test -v SHELL", "test -v 'a[x]'", "[[ -v 'a[1]' ]]", "test -n '" + sub + "'", "printf '%s' '" + sub + "'",
		"cargo bench -- '^a(b|c)$'",
		// Common safe invocations.
		"read -r line", "printf -v x '%s' 1", "time test -f foo", "ls ${HOME}", "echo ${x:-'a b'}", "a[0]=1", "cargo bench \\\n  -- '^a(b|c)$'",
		"test -f foo -a -n '(x)'",
	} {
		if compound(command) {
			t.Errorf("%q is compound", command)
		}
	}
}

func TestCompoundCommandsAreRefused(t *testing.T) {
	for _, command := range []string{
		// Unquoted shell operators.
		"git status; rm -rf /tmp/x", "git status && make", "git status || make", "cat foo | grep bar", "echo hi > /etc/passwd", "cat < seed",
		"echo `rm x`", "echo $(rm x)", "git status\nrm x", "git status & disown", "(rm -rf /important --help)",
		// Active expansions inside double quotes and unclosed quotes.
		`echo "$(rm x)"`, "echo \"`rm x`\"", `echo "$HOME"`, "echo 'unterminated",
		// Quoted payloads passed to another interpreter via flags.
		"sh -c 'rm -rf /tmp/x; echo done'", `bash -c "make | tee log"`, "git -c alias.x='!touch /tmp/pwn; printf ok' x",
		`git -c alias.x="!touch /tmp/pwn; printf ok" x`, `node --eval 'require("child_process").exec("id")>1'`, `perl -e 'system("id");'`,
		"python -c 'print(1)'",
		// Builtins that evaluate quoted operands as subscripts.
		"test -v 'a[" + sub + "]'", "test -v 'a[" + tick + "]'", "[ -v 'a[" + sub + "]' ]", "[[ -v 'a[" + sub + "]' ]]", "[[ 1 -eq 'a[" + sub + "]' ]]",
		"printf -v 'a[" + sub + "]' x", "unset 'a[" + sub + "]'", "read 'a[" + sub + "]'", "declare 'a[" + sub + "]=1'", "local 'a[" + sub + "]=1'",
		"let 'b=a[" + sub + "]'", "printf -v'a[" + sub + "]' x", "builtin test -v 'a[" + sub + "]'", "LC_ALL=C test -v 'a[" + sub + "]'",
		// Re-expansion forms: quoted names/flags, prefixes, parameter/arithmetic/brace expansions, ANSI-C quotes.
		"test '-v' 'a[" + sub + "]'", `test "-v" 'a[` + sub + `]'`, "test \\-v 'a[" + sub + "]'", "[ '-v' 'a[" + sub + "]' ]",
		"printf '-v' 'a[" + sub + "]' x", "'test' -v 'a[" + sub + "]'", `t"es"t -v 'a[` + sub + `]'`, "\\test -v 'a[" + sub + "]'",
		"VAR='a b' test -v 'a[" + sub + "]'", "time test -v 'a[" + sub + "]'", "! test -v 'a[" + sub + "]'", "command -p test -v 'a[" + sub + "]'",
		"x='a[" + sub + "]' declare -i y=x", "a['" + sub + "']=1", "ls ${a['" + sub + "']}", "ls ${#a['" + sub + "']}", "echo ${x:0:'a[" + sub + "]'}",
		"echo $['a[" + sub + "]']", "builtin -- test -v 'a[" + sub + "]'", "test -\\\nv 'a[" + tick + "]'", "test $'-v' 'a[" + sub + "]'",
		`test $"-v" 'a[` + sub + `]'`, "test -$'v' 'a[" + sub + "]'", "test {-v,} 'a[" + sub + "]'", "test -? 'a[" + sub + "]'",
		"test -[v] 'a[" + sub + "]'",
		// Escaped quote inside ANSI-C quoting cannot hide a command separator.
		"echo $'\\'' ; touch x #'",
	} {
		if !compound(command) {
			t.Errorf("%q is simple", command)
		}
	}
}

func TestAllowlistEntryLetsThroughOnlySimpleCommands(t *testing.T) {
	t.Setenv("ALLOWED_TOOL", "cargo")
	_, cfg, _ := approving(t, "approvals:\n  allowlist:\n    - ${ALLOWED_TOOL} *\n    - git *\n    - test *\n    - '[[ *'\n    - ls *\n"+
		"    - echo *\n    - make test\n")
	for command, want := range map[string]string{
		// Preserve ${NAME} literally in the returned entry for a quoted literal regex filter.
		"cargo bench --bench standardized_criterion -- '^layer3/write/file-wal/batch-(10|1000|10000)$'": "${ALLOWED_TOOL} *",
		"  make test  ": "make test", "test -f /etc/hostname": "test *", "ls ${HOME}": "ls *",
		// Compound commands and re-evaluated quoted payloads must not match any entry.
		"cargo build && rm -rf /tmp/x": "", "git -c alias.x='!touch /tmp/pwn; printf ok' x": "",
		"test -v 'a[" + sub + "]'": "", "[[ -v 'a[" + tick + "]' ]]": "", "test '-v' 'a[" + sub + "]'": "", "'test' -v 'a[" + sub + "]'": "",
		"ls ${a['" + sub + "']}": "", "echo $['a[" + sub + "]']": "",
		// Exact entries are not globs, and empty commands match nothing.
		"make test all": "", "   ": "", "npm test": "",
	} {
		if got := allowlistEntry(cfg, command); got != want {
			t.Errorf("allowlistEntry(%q) = %q, want %q", command, got, want)
		}
	}
}
