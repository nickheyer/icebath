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

	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Folder the profile's blocked commands are saved in
func blockedScripts(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "blocked-scripts")
}

// Where a refusal says the command was saved
var savedTo = regexp.MustCompile(`saved to (\S+\.sh)`)

// The word quoted as Python's shlex.quote quotes it, which the upstream cases are written with
func shlexQuote(word string) string {
	if word != "" && !shlexUnsafe.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'"
}

var shlexUnsafe = regexp.MustCompile(`[^\w@%+=:,./-]`)

// Whether nothing is at the path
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
		t.Fatalf("the refusal names no saved script: %s", refusal.Message)
	}
	saved := found[1]
	if filepath.Dir(saved) != blockedScripts(cfg) || !strings.HasPrefix(filepath.Base(saved), "blocked-") {
		t.Fatalf("the command was saved to %s", saved)
	}
	data, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.HasPrefix(body, "#!/usr/bin/env bash\n") || !strings.HasSuffix(body, "\n"+command+"\n") {
		t.Fatalf("the saved script reads\n%s", body)
	}
	if !strings.Contains(body, "# guard has not read it: review all of it before running it yourself.\n") {
		t.Fatalf("the saved script does not say the guard never read it:\n%s", body)
	}
	// Running the saved file runs a script the guard never read, so neither the refusal nor the file offers it
	for _, text := range []string{refusal.Message, body} {
		if strings.Contains(text, "bash "+saved) || strings.Contains(text, "then run") {
			t.Fatalf("the payload is offered to be run from its file:\n%s", text)
		}
	}
	if !strings.Contains(refusal.Message, "Your command was saved to "+saved+" for the user to review. ") ||
		!strings.Contains(refusal.Message, "Do not run the payload from a file") || !strings.HasSuffix(refusal.Message, recoverySteps) {
		t.Fatalf("the refusal says %s", refusal.Message)
	}
}

func TestSaveFailureStillGivesTheRecoverySteps(t *testing.T) {
	_, cfg, _ := approving(t, "")
	// A file where the cache folder goes leaves nowhere to save the command
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache"), []byte("taken"), 0o600); err != nil {
		t.Fatal(err)
	}
	message := hardlineRefusal(cfg, detect.ParserLimit, "python3 -c 'x'").Message
	if !strings.Contains(message, "RECOVERY") || !strings.Contains(message, "smaller commands") || strings.Contains(message, "saved to") {
		t.Fatalf("a block whose command could not be saved says %s", message)
	}
	for _, advice := range []string{"bash /path/script.sh", "write_file", "bash "} {
		if strings.Contains(message, advice) {
			t.Fatalf("a block whose command could not be saved advises %q: %s", advice, message)
		}
	}
	if !strings.HasSuffix(message, recoveryPrefix+recoverySteps) {
		t.Fatalf("the steps do not follow the recovery note: %s", message)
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
	// Without a command nothing is saved, and the steps follow the note at once
	for _, description := range unread {
		if message := hardlineRefusal(cfg, description, "").Message; !strings.HasSuffix(message, recoveryPrefix+recoverySteps) {
			t.Fatalf("the block of %q says %s", description, message)
		}
	}
	if !absent(t, blockedScripts(cfg)) {
		t.Fatal("a block without a command saved one")
	}
	// With one, each saves it for the user
	for _, description := range unread {
		message := hardlineRefusal(cfg, description, "printf '%s' long").Message
		if !savedTo.MatchString(message) || !strings.Contains(message, recoveryPrefix+"Your command was saved to ") {
			t.Fatalf("the block of %q says %s", description, message)
		}
	}
	// A description that only mentions the re-read without ending in it is a real block
	if message := hardlineRefusal(cfg, detect.FallbackSuffix+" of the disk", "printf x").Message; strings.Contains(message, "RECOVERY") {
		t.Fatalf("a real block recovers: %s", message)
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
	// A newer one, another file and a folder stay as they are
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
	// A command the rules could not be checked against whole is refused with what to do instead, never as a match
	refusal = userDenyRefusal(detect.ParserLimit)
	if refusal.Outcome != "user_deny" || !strings.Contains(refusal.Message, "too deeply nested or too large for the approvals.deny rules") ||
		!strings.HasSuffix(refusal.Message, "Do NOT retry or rephrase it: run smaller, simpler commands.") ||
		strings.Contains(refusal.Message, "user-defined deny rule") {
		t.Fatalf("the parser limit deny refusal is %+v", refusal)
	}
}

// Reader of commands for the profile, as the gate reads them
func denyReader(cfg *config.Config) *detect.Reader {
	return detect.New(detect.Options{Profile: cfg.Profile()})
}

// Settings whose always-deny rules are the patterns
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

func TestDenyRulesReadEverySpelling(t *testing.T) {
	// No rules block nothing, not even what can't be read whole
	cfg := denying(t)
	for _, command := range []string{"git push --force origin main", strings.Repeat("env -S '${SYNTHETIC}' ", 60) + "ls"} {
		if got := userDeny(denyReader(cfg), cfg, command); got != "" {
			t.Fatalf("with no rules %q is blocked by %q", command, got)
		}
	}
	cfg = denying(t, "git push --force*")
	if got := userDeny(denyReader(cfg), cfg, `git pu""sh --force origin main`); got != "git push --force*" {
		t.Fatalf("a quoted spelling is blocked by %q", got)
	}
	// The shell takes quotes off before the program sees its words, so the rules do too. Quoted bytes stay data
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
	// Case is ignored on both sides, and the rule is said as written
	cfg = denying(t, "Git Status")
	if got := userDeny(denyReader(cfg), cfg, "GIT status"); got != "Git Status" {
		t.Fatalf("a rule written in capitals blocks by %q", got)
	}
}

func TestDenyRefusesWhatItCouldNotReadThrough(t *testing.T) {
	t.Setenv("SYNTHETIC", "")
	os.Unsetenv("SYNTHETIC")
	cfg := denying(t, "sudo", "sudo *")
	r := denyReader(cfg)
	unread := []string{
		// Nine eval levels behind a shell carrier are past the nesting limit
		"env -S '${SYNTHETIC} bash -c \"" + strings.Repeat("eval ", 9) + "sudo -n id -u\"'",
		// A chain of carriers that can't be resolved rescans the whole tail for each link, until the work bound is spent
		strings.Repeat("env -S '${SYNTHETIC}' ", 60) + "ls",
		// env -S options split again past the splitter's nesting limit
		"env " + strings.Repeat("-S '${SYNTHETIC}' ", 9) + "-S 'sudo -n id -u'",
	}
	for _, command := range unread {
		if got := userDeny(r, cfg, command); got != detect.ParserLimit {
			t.Fatalf("%.80q, which can't be read whole, gives %q", command, got)
		}
		if refusal := floor(r, cfg, command, "", true); refusal == nil || refusal.Outcome != "user_deny" ||
			refusal.Message != userDenyRefusal(detect.ParserLimit).Message {
			t.Fatalf("%.80q, which can't be read whole, is refused with %+v", command, refusal)
		}
	}
	// What can be read through is matched, eight eval levels behind a carrier included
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
	// Each read of the command has its own bound, scaled to the nesting it supports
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
		t.Fatalf("a hardline command is refused with %+v", refusal)
	}
	if refusal := floor(r, cfg, "ls -la", "", false); refusal == nil || refusal.Outcome != "user_deny" || !strings.Contains(refusal.Message, "'ls *'") {
		t.Fatalf("a blocked command is refused with %+v", refusal)
	}
	// A password piped to sudo is a guess unless the profile gives sudo its password
	if refusal := floor(r, cfg, "echo hunter2 | sudo -S whoami", "", false); refusal == nil || refusal.Outcome != "hardline" ||
		!strings.Contains(refusal.Message, "Do not pipe passwords to 'sudo -S'") {
		t.Fatalf("a guessed sudo password is refused with %+v", refusal)
	}
	if refusal := floor(r, cfg, "echo hunter2 | sudo -S whoami", "", true); refusal != nil {
		t.Fatalf("sudo given its password is refused with %+v", refusal)
	}
	if refusal := floor(r, cfg, "echo hello", "", false); refusal != nil {
		t.Fatalf("a harmless command is refused with %+v", refusal)
	}
}

func TestDeleteOfTheRunningProgramIsBlocked(t *testing.T) {
	_, cfg, _ := approving(t, "")
	if program == "" {
		t.Fatal("the test binary has no path")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(exe)
	for _, command := range []string{"rm -f '" + exe + "'", "rm -rf '" + dir + "'", "PROGRAM_DIR='" + dir + "'; rm -rf \"$PROGRAM_DIR\"",
		"export PROGRAM_DIR='" + dir + "' && rm -rf $PROGRAM_DIR", "sudo rm -rf '" + dir + "'", "find '" + dir + "' -delete"} {
		if got := deletesRuntime(cfg, command, ""); got != "this runtime's own icebath binary" {
			t.Fatalf("%q deletes %q", command, got)
		}
	}
	other := filepath.Join(t.TempDir(), "elsewhere")
	for _, command := range []string{"rm -rf '" + other + "'", "ls '" + dir + "'", "", "find '" + dir + "' -name x"} {
		if got := deletesRuntime(cfg, command, ""); got != "" {
			t.Fatalf("%q deletes %q", command, got)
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
			t.Errorf("%q evaluates a subscript: %v", command, got)
		}
	}
}

// Probe strings assembled at run time, as upstream assembles them
var (
	sub  = "$(" + "id" + ")"
	tick = "`" + "id" + "`"
)

func TestSimpleCommandsStaySimple(t *testing.T) {
	for _, command := range []string{
		"git status",
		"cargo bench --manifest-path layers/layer3/Cargo.toml --bench standardized_criterion -- '^layer3/write/file-wal/batch-(10|1000|10000)$'",
		`grep -r "a|b;c" src`, "grep foo\\;bar file.txt", "echo $HOME", "pytest -k (a and b)", "python -c 'import sys'",
		// Literal operands of builtins that would evaluate a subscript
		"test -f foo", "test -v SHELL", "test -v 'a[x]'", "[[ -v 'a[1]' ]]", "test -n '" + sub + "'", "printf '%s' '" + sub + "'",
		"cargo bench -- '^a(b|c)$'",
		// Common forms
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
		// Operators outside quotes
		"git status; rm -rf /tmp/x", "git status && make", "git status || make", "cat foo | grep bar", "echo hi > /etc/passwd", "cat < seed",
		"echo `rm x`", "echo $(rm x)", "git status\nrm x", "git status & disown",
		// Expansion stays active inside double quotes, and a quote left open can't be read
		`echo "$(rm x)"`, "echo \"`rm x`\"", `echo "$HOME"`, "echo 'unterminated",
		// Quoted payloads an option hands to another interpreter
		"sh -c 'rm -rf /tmp/x; echo done'", `bash -c "make | tee log"`, "git -c alias.x='!touch /tmp/pwn; printf ok' x",
		`git -c alias.x="!touch /tmp/pwn; printf ok" x`, `node --eval 'require("child_process").exec("id")>1'`, `perl -e 'system("id");'`,
		"python -c 'print(1)'",
		// Builtins that evaluate a quoted operand as a subscript
		"test -v 'a[" + sub + "]'", "test -v 'a[" + tick + "]'", "[ -v 'a[" + sub + "]' ]", "[[ -v 'a[" + sub + "]' ]]", "[[ 1 -eq 'a[" + sub + "]' ]]",
		"printf -v 'a[" + sub + "]' x", "unset 'a[" + sub + "]'", "read 'a[" + sub + "]'", "declare 'a[" + sub + "]=1'", "local 'a[" + sub + "]=1'",
		"let 'b=a[" + sub + "]'", "printf -v'a[" + sub + "]' x", "builtin test -v 'a[" + sub + "]'", "LC_ALL=C test -v 'a[" + sub + "]'",
		// Spellings that re-expand the quoted text: dequoted names and options, prefixes, ${...}, $[...] and brace expansion, ANSI-C quotes
		"test '-v' 'a[" + sub + "]'", `test "-v" 'a[` + sub + `]'`, "test \\-v 'a[" + sub + "]'", "[ '-v' 'a[" + sub + "]' ]",
		"printf '-v' 'a[" + sub + "]' x", "'test' -v 'a[" + sub + "]'", `t"es"t -v 'a[` + sub + `]'`, "\\test -v 'a[" + sub + "]'",
		"VAR='a b' test -v 'a[" + sub + "]'", "time test -v 'a[" + sub + "]'", "! test -v 'a[" + sub + "]'", "command -p test -v 'a[" + sub + "]'",
		"x='a[" + sub + "]' declare -i y=x", "a['" + sub + "']=1", "ls ${a['" + sub + "']}", "ls ${#a['" + sub + "']}", "echo ${x:0:'a[" + sub + "]'}",
		"echo $['a[" + sub + "]']", "builtin -- test -v 'a[" + sub + "]'", "test -\\\nv 'a[" + tick + "]'", "test $'-v' 'a[" + sub + "]'",
		`test $"-v" 'a[` + sub + `]'`, "test -$'v' 'a[" + sub + "]'", "test {-v,} 'a[" + sub + "]'", "test -? 'a[" + sub + "]'",
		"test -[v] 'a[" + sub + "]'",
		// An escaped quote inside ANSI-C quoting can't hide a separator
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
		// The entry as written, a ${NAME} kept, for a quoted regex filter that is literal to the shell
		"cargo bench --bench standardized_criterion -- '^layer3/write/file-wal/batch-(10|1000|10000)$'": "${ALLOWED_TOOL} *",
		"  make test  ": "make test", "test -f /etc/hostname": "test *", "ls ${HOME}": "ls *",
		// Compound commands and quoted payloads that run again match no entry
		"cargo build && rm -rf /tmp/x": "", "git -c alias.x='!touch /tmp/pwn; printf ok' x": "",
		"test -v 'a[" + sub + "]'": "", "[[ -v 'a[" + tick + "]' ]]": "", "test '-v' 'a[" + sub + "]'": "", "'test' -v 'a[" + sub + "]'": "",
		"ls ${a['" + sub + "']}": "", "echo $['a[" + sub + "]']": "",
		// An exact entry is no glob, and nothing matches nothing
		"make test all": "", "   ": "", "npm test": "",
	} {
		if got := allowlistEntry(cfg, command); got != want {
			t.Errorf("%q is let through by %q", command, got)
		}
	}
}
