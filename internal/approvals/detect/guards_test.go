package detect

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Commands that make sudo read its password from stdin, in every spelling a shell runs
var sudoStdinRefused = []string{
	"sudo -S whoami",
	"echo hunter2 | sudo -S whoami",
	"sudo -S -u root whoami",
	"sudo -S apt-get install foo",
	"echo password | sudo -S systemctl restart nginx",
	"sudo -k && sudo -S whoami",
	// sudo reached through another command still reads stdin
	"env sudo -S whoami",
	"env FOO=1 sudo -S whoami",
	"time sudo -S whoami",
	"nohup sudo -S whoami",
	"nice sudo -S whoami",
	"timeout 60 sudo -S whoami",
	"command sudo -S whoami",
	"sudo sudo -S whoami",
	// Command positions no separator marks
	"(sudo -S whoami)",
	"{ sudo -S whoami; }",
	"if true; then sudo -S whoami; fi",
	"x=$(sudo -S whoami)",
	// Options between sudo and -S
	"sudo -E -S whoami",
	"sudo -u root -S whoami",
	"sudo --user=root -S whoami",
	"sudo -p 'pw: ' -S whoami",
	"sudo -ES whoami",
	"sudo --stdin whoami",
	// Code a shell carrier runs
	"bash -c 'sudo -S whoami'",
	"sh -c 'echo pw | sudo -S whoami'",
	"env -S 'sudo -S whoami'",
	"eval 'sudo -S whoami'",
	"builtin eval 'sudo -S whoami'",
	// Redirections before and among the options still reach sudo's argv
	"sudo </tmp/in -S whoami",
	"sudo 2>/dev/null -S whoami",
	"sudo -S </tmp/in whoami",
	"sudo 2>&1 -S whoami",
	"sudo &>/dev/null -S whoami",
	"sudo &>>/dev/null -S whoami",
	"sudo <&0 -S whoami",
	"sudo >/dev/null 2>&1 -S whoami",
	// sudoedit is the sudo program too
	"sudoedit -S /etc/hosts",
	"/usr/bin/sudoedit -S /etc/hosts",
	"sudo -u >/dev/null root -S whoami",
	// sudo reads its options through NAME=value words
	"sudo FOO=1 -S whoami",
	// Options that take a value, ahead of -S
	"sudo -C 3 -S whoami",
	"sudo -D /tmp -S whoami",
	"sudo -R /tmp -S whoami",
	"sudo -T 5 -S whoami",
	"sudo -a auth -S whoami",
	"sudo -r role -S whoami",
	"sudo -t type -S whoami",
	"sudo -U root -S whoami",
	"sudo --chdir /tmp -S whoami",
	"sudo --chroot=/tmp -S whoami",
	"sudo --command-timeout 5 -S whoami",
	"sudo --role role -S whoami",
	"sudo --type type -S whoami",
	"sudo --other-user root -S whoami",
	"sudo --login-class cls -S whoami",
	"sudo --auth-type a -S whoami",
	// getopt_long takes an unambiguous prefix of a long option
	"sudo --st whoami",
	"sudo --stdi whoami",
	"sudo --u root -S whoami",
	// -l is a plain flag: list mode still reads the password from stdin
	"sudo -l -S whoami",
	"sudo -lS whoami",
	// Carriers inside env and eval code
	`eval 'bash -c "sudo -S whoami"'`,
	`env -S 'bash -c "sudo -S whoami"'`,
	// An expansion env -S cannot resolve fails closed; bundles work
	"env -S 'F=-S sudo ${F} whoami'",
	"env -S 'sudo -S ${DUMMY}x'",
	"env -iS'sudo -S whoami'",
	// ANSI-C quoting is decoded first
	"eval $'sudo -S whoami'",
	"bash -c $'sudo -S whoami'",
	`$'s\165do' -S whoami`,
	"sudo $'-S' whoami",
	// case bodies are command positions
	"case a in a) sudo -S whoami;; esac",
	"case a in (a) sudo -S whoami;; esac",
	"(case a in a) sudo -S whoami;; esac)",
	"bash -c 'case a in a) sudo -S whoami;; esac'",
	// env -S splits at \_ around an expansion it cannot resolve
	`env -S 'sudo\_-S whoami${V}'`,
	// Spellings of the sudo word or its flag
	`s\udo -S whoami`,
	`"sudo" -S whoami`,
	"/usr/bin/sudo -S whoami",
	"sudo -''S whoami",
	"sudo -u root sudo -S whoami",
	"chroot /tmp sudo -S whoami",
	// Wrappers the command word walk has no grammar for still run sudo
	"xargs sudo -S whoami",
	"nice -n 5 xargs -n1 sudo -S whoami",
	"coproc sudo -S whoami",
}

// Commands whose sudo reads no password from stdin, or that only mention sudo
var sudoStdinAllowed = []string{
	"sudo whoami",
	"sudo apt-get update",
	"sudo -u root whoami",
	"echo -S hello",
	"some_tool -S thing",
	"echo 'use sudo -S to pipe passwords'",
	"echo sudo -S hello",
	"git commit -m 'ran sudo -S yesterday'",
	"echo '$(sudo -S whoami)'",
	// -s starts a root shell; -S reads stdin
	"sudo -s",
	"sudo -s whoami",
	// -uS is -u with the value S; -p takes its value
	"sudo -uS whoami",
	"sudo -p 'pw: ' whoami",
	"sudo --verbose -s whoami",
	"eval 'echo sudo -S'",
	"env -S 'echo hi'",
	// -u takes -S as its value here
	"sudo -u >/dev/null -S whoami",
	"env -S 'echo sudo $V'",
	// A remote sudo is the remote host's own
	"ssh host sudo -S whoami",
	// A wrapper's option value is no program
	"/usr/bin/time -o sudo -f -S true",
	"xargs -E sudo -I -S echo",
}

// A reader of commands as the gate builds one for a guard pass
func reader() *Reader {
	return New(Options{Profile: "default"})
}

func TestSudoReadingAPasswordFromStdinIsRefusedInEverySpellingTheShellRuns(t *testing.T) {
	r := reader()
	for _, command := range sudoStdinRefused {
		if got := r.SudoStdin(command, false); got != StdinPassword {
			t.Errorf("SudoStdin(%q) = %q, want %q", command, got, StdinPassword)
		}
	}
}

func TestSudoThatReadsNoPasswordFromStdinGoesThrough(t *testing.T) {
	r := reader()
	for _, command := range sudoStdinAllowed {
		if got := r.SudoStdin(command, false); got != "" {
			t.Errorf("SudoStdin(%q) = %q, want nothing", command, got)
		}
	}
}

// With a sudo password set for the profile, icebath hands sudo the password itself and the guard stays out of the way
func TestASudoPasswordSetForTheProfileTurnsTheGuardOff(t *testing.T) {
	r := reader()
	if got := r.SudoStdin("time sudo -S whoami", false); got != StdinPassword {
		t.Fatalf("with no password set, SudoStdin = %q, want %q", got, StdinPassword)
	}
	for _, command := range sudoStdinRefused {
		if got := r.SudoStdin(command, true); got != "" {
			t.Errorf("with a password set, SudoStdin(%q) = %q, want nothing", command, got)
		}
	}
}

// The linear re-read of a command too complex to scan whole: a sudo word, then in its simple command a blank and a bundle with S or a
// --st... option
func TestTheSudoReReadOfAnUnreadCommandFindsTheFlagInItsSimpleCommand(t *testing.T) {
	for command, want := range map[string]bool{
		"sudo -S x":                          true,
		"sudoedit -S /etc/hosts":             true,
		"echo; sudo -u root -S id":           true,
		"sudo '-S' id":                       true,
		"sudo --st id":                       true,
		"sudo\n-S id":                        true,
		"echo sudo -S":                       true,
		"sudo -s id":                         false,
		"sudo id; -S":                        false,
		"pseudo -S id":                       false,
		"sudos -S id":                        false,
		"\xc3\xa9sudo -S id":                 false,
		"sudo \xc3\xa9-S":                    false,
		"sudo sudo sudo x | y -S z":          false,
		strings.Repeat("sudo ", 20000) + "x": false,
		strings.Repeat("sudo x;", 20000) + "sudo -ES": true,
	} {
		if got := sudoFallback(command); got != want {
			t.Errorf("sudoFallback(%.40q) = %v, want %v", command, got, want)
		}
	}
}

func TestCaseBodiesArePutOnLinesOfTheirOwn(t *testing.T) {
	l := shell.Lexer{}
	for command, want := range map[string]string{
		"case a in a) x;; esac":        "case a in a)\n x;; esac",
		"(case a in (a) x;; esac)":     "(case a in (a)\n x;; esac)\n",
		"case a in a) echo ')';; esac": "case a in a)\n echo ')';; esac",
		"showcase a) x":                "showcase a) x",
		"(a) x":                        "(a) x",
	} {
		if got := caseBodiesMarked(l, command); got != want {
			t.Errorf("caseBodiesMarked(%q) = %q, want %q", command, got, want)
		}
	}
}

func TestTheEnvSplitOperandIsReadAsEnvReadsItsOptions(t *testing.T) {
	for _, c := range []struct {
		tokens []string
		want   string
	}{
		{[]string{"env", "-S", "a ${X}"}, "a ${X}"},
		{[]string{"env", "--split-string=b"}, "b"},
		{[]string{"env", "--split-string", "c"}, "c"},
		{[]string{"env", "-iSd"}, "d"},
		{[]string{"env", "-u", "FOO", "-S", "e"}, "e"},
		{[]string{"env", "--unset", "FOO", "-S", "f"}, "f"},
		{[]string{"env", "--unset=FOO", "-S", "g"}, "g"},
		{[]string{"env", "--", "-S", "x"}, ""},
		{[]string{"env", "echo", "-S", "x"}, ""},
		{[]string{"env", "-uS", "x"}, ""},
	} {
		if got := envSplitOperand(c.tokens); got != c.want {
			t.Errorf("envSplitOperand(%q) = %q, want %q", c.tokens, got, c.want)
		}
	}
}

// Whether name matches the glob whole, as Python's fnmatch.fnmatchcase reads * and ?
func fnmatch(name, glob string) bool {
	var b strings.Builder
	b.WriteString(`(?s)\A`)
	for _, c := range glob {
		switch c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString(`\z`)
	return regexp.MustCompile(b.String()).MatchString(name)
}

// The always-deny glob the command matches under a spelling ReadDeny hands over, read as approvals.deny reads it (the spelling lowered
// and trimmed, the glob lowered, matched whole), ParserLimit when the command could not be read through, empty when no glob matches
func denied(r *Reader, command string, globs ...string) string {
	matched := ""
	complete := r.ReadDeny(command, func(variant string) bool {
		candidate := strings.ToLower(strings.TrimFunc(variant, strs.Space))
		for _, glob := range globs {
			if fnmatch(candidate, strings.ToLower(glob)) {
				matched = glob
				return false
			}
		}
		return true
	})
	if matched != "" {
		return matched
	}
	if !complete {
		return ParserLimit
	}
	return ""
}

func TestDenyRulesMeetTheCommandWithItsQuotesRemoved(t *testing.T) {
	r := reader()
	if got := denied(r, `git pu""sh --force origin main`, "git push --force*"); got == "" {
		t.Error(`git pu""sh --force escaped a git push --force* rule`)
	}
	for _, command := range []string{`git "status"`, "git 'status'", `git \status`, "git \"sta\\\ntus\"", `rm -rf "/important/data"`} {
		if got := denied(r, command, "git status", "rm -rf /important*"); got == "" {
			t.Errorf("%q escaped the deny rules", command)
		}
	}
	// Quoted bytes stay data: a quoted space is no argument boundary, and a backslash inside double quotes stays
	for _, command := range []string{`git "sta tus"`, `git "st\atus"`} {
		if got := denied(r, command, "git status", "rm -rf /important*"); got != "" {
			t.Errorf("%q met the rule %q", command, got)
		}
	}
}

func TestDenyRulesFollowTheProgramThroughPathsWrappersAndCarriers(t *testing.T) {
	r := reader()
	for _, command := range []string{
		"sudo -n id -u", "/usr/bin/sudo -n id -u", "./sudo -n id -u",
		`"/usr/bin/su"do -n id -u`, `/usr/bin/sud\o -n id -u`,
		"FOO=bar /usr/bin/sudo -n id -u", "env sudo -n id -u",
		"/usr/bin/env -i FOO=bar /usr/bin/sudo -n id -u",
		"env -u FOO -- /usr/bin/sudo -n id -u",
		"env -C /tmp /usr/bin/sudo -n id -u",
		"command -p /usr/bin/sudo -n id -u", "exec -a label /usr/bin/sudo -n id -u",
		"nohup /usr/bin/sudo -n id -u", "nice -n 5 /usr/bin/sudo -n id -u",
		"timeout 5 /usr/bin/sudo -n id -u",
		"setsid -f /usr/bin/sudo -n id -u", "time -p /usr/bin/sudo -n id -u",
		"stdbuf --output L /usr/bin/sudo -n id -u",
		"ionice --class 2 /usr/bin/sudo -n id -u",
		"chrt --fifo 20 /usr/bin/sudo -n id -u",
		"taskset --cpu-list 0 /usr/bin/sudo -n id -u",
		"chroot --userspec root:root /srv /usr/bin/sudo -n id -u",
		"true && /usr/bin/sudo -n id -u; echo ok",
		"echo ok | /usr/bin/sudo -n id -u", "(/usr/bin/sudo -n id -u)",
		`echo "$(/usr/bin/sudo -n id -u)"`,
		"bash -lc 'env -i /usr/bin/sudo -n id -u'",
		"env -S '/usr/bin/sudo -n id -u'",
		"env -S /usr/bin/sudo -n id -u",
		"env --split-string=/usr/bin/sudo -n id -u",
		`env -S "bash -c '/usr/bin/sudo -n id -u'"`,
		"echo ok # ignored\n bash -c '/usr/bin/sudo -n id -u'",
		"printf SAFE", "env -S printf SAFE", "env -Sprintf SAFE",
		"env --split-string=printf SAFE", "env -S 'printf' SAFE",
		`env -S 'printf\_SAFE'`, `env -S 'printf\_SAFE\c ignored'`,
		"env -S 'printf SAFE # ignored'", "env -S 'printf # ignored' SAFE",
		"env -a marker printf SAFE", "env --argv0 marker printf SAFE",
		"env --argv0=marker printf SAFE", "env -amarker printf SAFE",
		`env -a marker -S 'printf\_SAFE'`,
		`env -S '"printf"\_SAFE'`, `env -S "'printf' SAFE"`,
		`env -S 'printf\_\_SAFE'`, `env -S 'printf\c ignored' SAFE`,
		"2>/tmp/log FOO=bar /usr/bin/sudo -n id -u",
		"if true; then /usr/bin/sudo -n id -u; fi",
	} {
		if got := denied(r, command, "sudo *", "printf SAFE"); got == "" || got == ParserLimit {
			t.Errorf("%q: the deny rules gave %q, want a rule", command, got)
		}
	}
}

func TestDenyRulesProjectOnlyWhatRunsAndKeepPathsAndDataAsWritten(t *testing.T) {
	r := reader()
	if got := denied(r, "env /usr/bin/sudo -n id -u; true", "/usr/bin/sudo -n id -u"); got == "" {
		t.Error("a path rule missed its program behind env")
	}
	if got := denied(r, "/opt/bin/sudo -n id -u", "/usr/bin/sudo -n id -u"); got != "" {
		t.Errorf("a path rule met another path: %q", got)
	}
	for _, command := range []string{
		`echo "sudo -n id -u"`, "printf 'ok && sudo -n id -u'",
		`printf "%s" "$(printf safe) sudo -n id -u"`,
		"command -v sudo", "command -V sudo", "command -pv sudo",
		"env -u sudo printf ok", "exec -a sudo printf ok",
		"env -a sudo printf ok", "env --argv0 sudo printf ok",
		`env -S 'printf %s\_sudo\_-n\_id'`,
		`env -S 'printf %s "sudo\_-n\_id"'`,
		`env -S 'printf ok\c bash -c sudo'`,
		"env -S 'printf ok # bash -c sudo'",
		`env -S 'printf %s \${IGNORED}'`,
		"ionice --pid sudo", "chrt --pid sudo", "taskset --pid 1 sudo",
		"echo 'first\nsudo -n id -u'", "echo ok # ; sudo -n id -u",
		"env -S 'printf %s; sudo -n id'",
		"env -S 'printf %s' 'sudo -n id'",
		"env -S 'printf %s' '$(sudo -n id)'",
		"echo ok # ; bash -c '/usr/bin/sudo -n id'",
		"echo ok # unmatched '\n printf ok",
		"printf '%s' '# ; bash -c sudo'",
		"git log --grep='git status'", `printf "%s" "a\"; sudo -n id -u"`,
	} {
		if got := denied(r, command, "sudo", "sudo *", "git status"); got != "" {
			t.Errorf("%q met the rule %q", command, got)
		}
	}
	for _, command := range []string{"env git status; echo ok", "(git status)", "git\tstatus # comment", "env -S git status",
		"env -S 'git' status", "env -Sgit status", "env --split-string=git status", `env git st""atus`} {
		if got := denied(r, command, "sudo", "sudo *", "git status"); got != "git status" {
			t.Errorf("%q gave %q, want the rule git status", command, got)
		}
	}
	if got := denied(r, `env printf "a  b"`, `printf "a  b"`); got == "" {
		t.Error("quoted blanks kept as written missed their rule")
	}
	if got := denied(r, `env printf "a b"`, `printf "a  b"`); got != "" {
		t.Errorf("one quoted blank met a rule written with two: %q", got)
	}
	// The argv env -S projects keeps env's escapes as data, never as shell syntax
	for _, literal := range []string{
		`a\_b`, `"a\_b"`, `'a\_b'`, `a\cb ignored`, "a # ignored", "a#b", `\#a`, `\${NAME}`, "'${NAME}'", `'a\'b'`, `'a\\b'`, `a\"b`,
		`"" a`, `a\fb`, `a\nb`, `a\rb`, `a\tb`, `a\vb`,
	} {
		command := "env -S " + shell.Join("printf %s "+literal)
		if got := denied(r, command, "sudo *"); got != "" {
			t.Errorf("%q met the rule %q", command, got)
		}
	}
}

func TestDenyRulesReachEvalCodeAndEnvSplitStringsHoldingExpansions(t *testing.T) {
	r := reader()
	for _, command := range []string{
		"eval 'sudo -n id -u'", "eval sudo -n id -u", "eval -- 'sudo -n id -u'",
		"eval 'true; /usr/bin/sudo -n id -u'", `bash -c "eval 'sudo -n id -u'"`,
		"env -S '${SYNTHETIC} sudo -n id -u'", "env -S 'sudo -n id -u ${SYNTHETIC}'",
		"env -S '${SYNTHETIC}' sudo -n id -u",
		"env -S '${SYNTHETIC}sudo -n id -u'",
		"env -S '${SYNTHETIC}${OTHER}sudo -n id -u'",
		// env ignores a comment word and everything after \c, so a bare $ there does not stop it
		"env -S '${SYNTHETIC} sudo -n id -u # $IGNORED'", `env -S '${SYNTHETIC} sudo -n id -u \c $IGNORED'`,
		"env -S 'su${SYNTHETIC}do -n id -u'",
		// env reads on past an assignment, so the empty expansion after it leaves sudo the command
		"env -S 'A=${SYNTHETIC} ${OTHER} sudo -n id -u'",
		`env -S '"${SYNTHETIC}sudo" -n id -u'`,
		// zsh and dash run the rest after a missing first command such as -x
		"eval '-x; sudo -n id -u'", "eval -- '-x; sudo -n id -u'",
		`env -S '${SYNTHETIC}""sudo -n id -u'`,
		// A NUL, digit, NUL written in the string is data and indexes no expansion
		"env -S '${SYNTHETIC} sudo \x009\x00'",
		"env " + strings.Repeat("-S '${SYNTHETIC}' ", 8) + "-S 'sudo -n id -u'",
		// Eight eval levels behind a carrier are still read
		`env -S '${SYNTHETIC} bash -c "` + strings.Repeat("eval ", 8) + `sudo -n id -u"'`,
	} {
		if got := denied(r, command, "sudo", "sudo *"); got != "sudo *" {
			t.Errorf("%q gave %q, want the rule sudo *", command, got)
		}
	}
}

func TestDenyRulesLeaveTheDataOfEvalAndEnvSplitArgumentsAlone(t *testing.T) {
	r := reader()
	for _, command := range []string{
		"echo eval sudo -n id", "eval 'printf %s sudo'", "eval echo sudo",
		`printf '%s' "eval 'sudo -n id'"`, `"$HOME/bin/tool" sudo`,
		`env -S 'printf %s \${IGNORED} sudo'`,
		// env -S splits an argv: a separator after an expansion is data
		"env -S 'true ${SYNTHETIC}; sudo -n id'", "env -S '$SYNTHETIC sudo -n id'",
		`env -S '"${SYNTHETIC}" sudo -n id'`,
		`env -S '${SYNTHETIC}"" sudo -n id -u'`, `env -S "''${SYNTHETIC} sudo -n id -u"`,
		`env -S '${SYNTHETIC}""${OTHER} sudo -n id -u'`,
	} {
		if got := denied(r, command, "sudo", "sudo *"); got != "" {
			t.Errorf("%q met the rule %q", command, got)
		}
	}
}

// A command the deny walk could not read through is refused as such, never taken for matching no rule
func TestDenyRulesRefuseACommandTheyCouldNotReadThrough(t *testing.T) {
	r := reader()
	for _, command := range []string{
		// Nine eval levels behind a carrier are past the nesting limit
		`env -S '${SYNTHETIC} bash -c "` + strings.Repeat("eval ", 9) + `sudo -n id -u"'`,
		// A chain of carriers env cannot resolve reads the whole tail again per link, until the work bound is spent
		strings.Repeat("env -S '${SYNTHETIC}' ", 60) + "ls",
		// env -S options split again past the splitter's limit
		"env " + strings.Repeat("-S '${SYNTHETIC}' ", 9) + "-S 'sudo -n id -u'",
	} {
		if got := denied(r, command, "sudo", "sudo *"); got != ParserLimit {
			t.Errorf("%.60q gave %q, want %q", command, got, ParserLimit)
		}
	}
}

// Bash -c carriers of the payload, depth deep
func carriedBy(depth int, payload string) string {
	for range depth {
		payload = "bash -c " + shell.Join(payload)
	}
	return payload
}

// Each of the two reads has its own budget, scaled to the nesting the walk follows, so long benign nested commands read through
func TestDenyRulesReadLongBenignNestedCommandsThrough(t *testing.T) {
	r := reader()
	script := strings.Join(slices.Repeat([]string{"printf %s " + strings.Repeat("x", 90) + "; true"}, 400), "\n")
	for _, command := range []string{
		strings.Repeat("eval ", 5) + "printf %s " + strings.Repeat("x", 3000),
		strings.Repeat("eval ", 5) + shell.Join("printf %s "+strings.Repeat("x", 20000)+";"),
		carriedBy(5, "printf %s "+strings.Repeat("x", 3000)),
		strings.Repeat("eval ", 5) + shell.Join(script),
		"bash <<'EOF'\n" + script + "\n" + script[:20000] + "\nEOF",
	} {
		if got := denied(r, command, "sudo", "sudo *"); got != "" {
			t.Errorf("a benign command of %d characters gave %q", len(command), got)
		}
	}
}

func TestTheDenyWalkStopsAtTheFirstSpellingTheCallerTakes(t *testing.T) {
	r := reader()
	calls := 0
	if complete := r.ReadDeny("git status", func(string) bool { calls++; return false }); !complete || calls != 1 {
		t.Fatalf("ReadDeny = %v after %d spellings, want true after one", complete, calls)
	}
	var seen []string
	if complete := r.ReadDeny("git status", func(variant string) bool { seen = append(seen, variant); return true }); !complete {
		t.Fatal("a plain command was not read through")
	}
	if !slices.Contains(seen, "git status") {
		t.Fatalf("the spellings %q lack git status", seen)
	}
}

func TestDequotedEscapesAndProjectedArguments(t *testing.T) {
	for _, c := range []struct {
		char  string
		quote byte
		want  string
	}{
		{"\n", 0, ""}, {"\n", '"', ""}, {"a", 0, "a"}, {"$", '"', "$"}, {"`", '"', "`"}, {`"`, '"', `"`}, {`\`, '"', `\`},
		{"a", '"', `\a`},
	} {
		if got := dequotedEscape(c.char, c.quote); got != c.want {
			t.Errorf("dequotedEscape(%q, %q) = %q, want %q", c.char, c.quote, got, c.want)
		}
	}
	parts, bare := projectedTail(shell.Lexer{}, `  "a  b"   c\ d 'e'`)
	if parts != ` "a  b" c\ d 'e'` || bare != ` a  b c d e` {
		t.Fatalf("projectedTail = %q, %q", parts, bare)
	}
}

// Remote repository writes
var remoteWritesFound = []string{
	"gh pr merge 60 --squash --delete-branch", "gh -R o/r pr merge 5", "timeout 30 gh pr merge 1",
	"sh -c 'cd repo && gh pr merge 1'", "gh release create v1.0", "gh release delete v1 -y",
	"gh release edit v1 --draft=false", "gh -R o/r release edit v1 --tag v2",
	"gh api -X POST repos/o/r/merges", "gh api --method=DELETE repos/o/r/git/refs/heads/x",
	"gh api repos/o/r/issues -f title=x",
	`gh api graphql -f query='mutation { resolveReviewThread(input:{threadId:"x"}) { thread { id } } }'`,
	"git push origin main", "git push -u origin HEAD:main", "git push origin :master", "git push origin --delete main",
	"git -C /repo push origin refs/heads/main", "git push --all origin", "git push --mirror",
	// Text that only looks like an exemption: a field value, a comment, a push option's value
	"gh api repos/o/r/issues -f title=graphql", "git push origin main # --dry-run", "git push -o -n origin main",
	"git push origin main -o 'ci --dry-run'", "gh api repos/o/r/issues -f title=x # -X GET",
	"git push origin HEAD:main>/dev/null", "git push origin main 2>&1", "git push --repo=origin main",
	"git push -o ci.skip origin main", "git push origin 2>/dev/null main", "git push 2>&1 origin main",
	"git push origin>/dev/null main",
}

// Reads, and pushes of other branches
var remoteWritesNone = []string{
	"gh pr view 60", "gh pr list --search merge", "gh release list", "gh release view v1", "gh api repos/o/r/pulls",
	"gh api -X GET repos/o/r/issues -f state=open", "gh api graphql -f query='query { viewer { login } }'",
	"echo 'gh pr merge 5'", "git push origin feature-x", "git push -u origin fix/main-menu", "git push origin main-fix",
	"git push --dry-run origin main", "git pull origin main", "git checkout main", "grep -r 'git push origin main' docs",
	// A quoted graphql endpoint is still a read; a remote or option value named main is no branch
	"gh api 'graphql' -f query='query { viewer { login } }'", "git push main feature-x",
	"git push --push-option main origin feature-x", "git push origin -o main feature-x",
}

func TestRemoteRepositoryWritesAreFound(t *testing.T) {
	r := reader()
	for _, command := range remoteWritesFound {
		if got := r.RemoteWrites(command); len(got) == 0 || slices.Contains(got, ScanIncomplete) {
			t.Errorf("RemoteWrites(%q) = %q, want a write", command, got)
		}
	}
	for command, want := range map[string][]string{
		"gh pr merge 60 --squash":                                             {GhPrMerge},
		"gh release delete v1 -y":                                             {GhRelease},
		"gh release edit v1 --draft=false":                                    {GhReleaseEdit},
		"gh api -X PATCH repos/o/r":                                           {GhApiWrite},
		"gh api repos/o/r/issues -f title=x":                                  {GhApiWrite},
		"git push origin main":                                                {GitPushDefault},
		"git push --all origin":                                               {GitPushAll},
		"gh pr merge 1 && git push origin main":                               {GhPrMerge, GitPushDefault},
		"gh api -X POST x -f a=b && gh api graphql -f query='mutation { x }'": {GhApiWrite},
	} {
		if got := r.RemoteWrites(command); !slices.Equal(got, want) {
			t.Errorf("RemoteWrites(%q) = %q, want %q", command, got, want)
		}
	}
}

func TestReadsAndPushesOfOtherBranchesAreNoRemoteWrites(t *testing.T) {
	r := reader()
	for _, command := range remoteWritesNone {
		if got := r.RemoteWrites(command); len(got) != 0 {
			t.Errorf("RemoteWrites(%q) = %q, want none", command, got)
		}
	}
}

// Each 2>x has one reading, so a long run of them is read in one pass
func TestALongRunOfRedirectionsIsReadInOnePass(t *testing.T) {
	r := reader()
	run := strings.Repeat("2>x ", 200)
	if got := r.RemoteWrites("git push " + run + "origin feature-x"); len(got) != 0 {
		t.Errorf("a feature push behind redirections gave %q", got)
	}
	if got := r.RemoteWrites("git push " + run + "origin main"); !slices.Equal(got, []string{GitPushDefault}) {
		t.Errorf("a default branch push behind redirections gave %q", got)
	}
}

// Every spelling of git's global options reaches the same subcommand
func TestEveryGitOptionSpellingGetsThePlainPushesVerdict(t *testing.T) {
	r := reader()
	const repo = "/home/user/scratch/repo"
	options := [][2]string{
		{"--git-dir", repo + "/.git"}, {"--git-dir", repo}, {"--work-tree", repo}, {"-C", repo},
		{"-C", "~/git"}, {"-C", repo + "/.git"}, {"-c", "user.name=x"}, {"-c", "alias.lg=git"},
		{"--namespace", "ns"}, {"--exec-path", "/usr/lib/git"}, {"--config-env", "a.b=GIT"},
		{"--attr-source", "HEAD"},
	}
	subcommands := []string{"reset --hard", "clean -fd", "branch -D old", "push --force origin x", "push origin +x",
		"push origin main", "push --all origin", "status", "log --oneline", "push origin feature-x", "reset --soft HEAD~1", "branch -d old"}
	for _, subcommand := range subcommands {
		want := r.RemoteWrites("git " + subcommand)
		for _, o := range options {
			option, value := o[0], o[1]
			glued := option + value
			if strings.HasPrefix(option, "--") {
				glued = option + "=" + value
			}
			for _, spelling := range []string{option + " " + value, glued, option + " " + value + " " + option + " " + value,
				glued + " " + glued, option + " " + value + " --no-pager", "--no-pager " + glued} {
				command := "git " + spelling + " " + subcommand
				if got := r.RemoteWrites(command); !slices.Equal(got, want) {
					t.Errorf("RemoteWrites(%q) = %q, want %q", command, got, want)
				}
			}
		}
	}
	for _, command := range []string{"git --git-dir=" + repo + "/.git push origin main", "git --git-dir " + repo + "/.git push --all",
		"git -C ~/git --git-dir=" + repo + "/.git push origin HEAD:main", "git -C a/git -C b/git -C c/git push origin main",
		"git -C a/git -C b/git -C c/git push --mirror"} {
		if got := r.RemoteWrites(command); len(got) == 0 {
			t.Errorf("the push past the option words of %q was not seen", command)
		}
	}
	if got := r.RemoteWrites("git --git-dir=" + repo + "/.git push origin feature-x"); len(got) != 0 {
		t.Errorf("a feature push past --git-dir gave %q", got)
	}
	// Option words ending in a git word start searches of their own, each reading a few words only
	for _, unit := range []string{"-C a/git ", "-c git ", "--git-dir=" + repo + "/.git ", "--opt a/.git -q ", "-C a/git -c a -c a "} {
		command := "git " + strings.Repeat(unit, 3900/len(unit)) + "log"
		if got := r.RemoteWrites(command); len(got) != 0 {
			t.Errorf("a run of %q gave %q", unit, got)
		}
	}
}

// Scripts that run the scan out of its budget, although bash nests none of their lines
var unreadScripts = []string{
	strings.Join(slices.Repeat([]string{`v=$(grep -o "[^\"]*" f)`}, 600), "\n"),
	strings.Join(slices.Repeat([]string{`if [ -f "$f" ]; then v=$(grep -o "name=\"[^\"]*\"" "$f" | head -1); echo "$(date) $v" >> log.txt; fi`},
		300), "\n"),
}

// A command too complex to read to the end counts as a remote write, and the sudo guard refuses it only when its re-read finds sudo
func TestACommandTooComplexToReadCountsAsARemoteWrite(t *testing.T) {
	r := reader()
	for _, command := range unreadScripts {
		if got := r.RemoteWrites(command); !slices.Contains(got, ScanIncomplete) {
			t.Errorf("RemoteWrites of an unread script = %q, want %q in it", got, ScanIncomplete)
		}
		if got := r.SudoStdin(command, false); got != "" {
			t.Errorf("SudoStdin of an unread script without sudo = %q", got)
		}
		if got := r.SudoStdin(command+"\necho pw | sudo -S id", false); got != StdinPassword {
			t.Errorf("SudoStdin of an unread script ending in sudo -S = %q, want %q", got, StdinPassword)
		}
	}
	if got := r.SudoStdin("echo pw | sudo -S apt-get update", false); got != StdinPassword {
		t.Errorf("SudoStdin of the sudo representative = %q", got)
	}
	if got := r.RemoteWrites("echo pw | sudo -S apt-get update"); len(got) != 0 {
		t.Errorf("RemoteWrites of the sudo representative = %q", got)
	}
	if got := r.SudoStdin("git push origin main", false); got != "" {
		t.Errorf("SudoStdin of a push = %q", got)
	}
}

// A checkout standing in for the one icebath runs from
func checkout(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "icebath")
	for _, dir := range []string{".git", "agent"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return repoResolve(root, string(filepath.Separator))
}

// The rewrite of root the command makes when run in cwd, as SelfRepo reads it, with no session variables
func rewrite(command, cwd, root string) string {
	return findRewrite(shell.Lexer{}, command, repoResolve(cwd, string(filepath.Separator)), root, 0, func() map[string]string { return nil })
}

// A folder outside the checkout
func outside(t *testing.T) string {
	t.Helper()
	return repoResolve(t.TempDir(), string(filepath.Separator))
}

func TestCommandsThatRewriteTheCheckoutAreFound(t *testing.T) {
	repo := checkout(t)
	other := outside(t)
	slashed := filepath.ToSlash(repo)
	for _, sub := range []string{"checkout pr-51020", "switch main", "bisect start", "bisect good HEAD~10", "reset --hard origin/main",
		"reset --har origin/main", "rebase origin/main", "merge origin/main", "pull", "restore .", "stash", "stash pop", "clean -fd",
		"cherry-pick abc123", "revert HEAD"} {
		if op := rewrite("git "+sub, repo, repo); op == "" {
			t.Errorf("git %s in the checkout was not found", sub)
		}
	}
	for _, c := range []struct{ command, cwd string }{
		{"git checkout main", filepath.Join(repo, "agent")},
		{"git -C " + slashed + " checkout pr-51020", other},
		{"cd " + slashed + " && git checkout pr-51020", other},
		{"cd icebath && git pull", filepath.Dir(repo)},
		{"git status; git reset --hard HEAD~1", repo},
		{"sudo env GIT_PAGER=cat git checkout main", repo},
		{"sudo -u root git checkout main", repo},
		{"env -u GIT_PAGER git switch main", repo},
		{"/usr/bin/git checkout main", repo},
		{"sh -c 'git checkout main'", repo},
		{"bash -lc 'git switch main'", repo},
		{"bash -o pipefail -c 'git checkout main'", repo},
		{"bash +O extglob -c 'git checkout main'", repo},
		{"zsh -yc 'git checkout main'", repo},
		{"dash -Vc 'git checkout main'", repo},
		{"ksh -Gc 'git checkout main'", repo},
		{"gh pr checkout 51020", repo},
		{"hub pr checkout 51020", repo},
		{"git --git-dir=" + slashed + "/.git --work-tree=" + slashed + " checkout main", other},
		// The value of a global option is no subcommand, whichever of git's nine it is
		{"git --config-env a.b=X checkout main", repo},
		{"git --config-env a.b=HOME checkout main", repo},
		{"git --attr-source HEAD checkout main", repo},
		{"git --super-prefix x/ checkout main", repo},
		{"GIT_DIR=" + slashed + "/.git GIT_WORK_TREE=" + slashed + " git checkout main", other},
		{"git -c alias.co=checkout co main", repo},
		{"git -c 'alias.co=!git checkout main' co", repo},
		{`echo "$(git checkout main)"`, repo},
		{`echo "$(echo ready && git checkout main)"`, repo},
		{"echo `git checkout main`", repo},
		{"echo \"`git checkout main`\"", repo},
		{"bash <<'EOF'\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | bash\ngit checkout main\nEOF\n", repo},
		{"cat <<EOF | sudo bash -s\ngit reset --hard\nEOF\n", repo},
		{"cat <<'EOF' |& tee log | { echo; bash; }\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | (bash) # note\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' |\ngit checkout main\nEOF\nbash\n", repo},
		{"cat <<'EOF' | \\\nbash\ngit checkout main\nEOF\n", repo},
		{"bash \\\n<<'EOF'\ngit checkout main\nEOF\n", repo},
		{"(cat <<'EOF'; echo) | bash\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' 2>&1 | bash\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' &>/dev/null | bash\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | bash 2>/dev/null\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | bash 2>&1\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | bash >/dev/null\ngit checkout main\nEOF\n", repo},
		// A heredoc whose body holds characters of several bytes leaves the heredocs after it where they are
		{"cat <<'A' | grep x\nn\xc3\xa9\xe2\x80\xa8\nA\nbash <<'B'\ngit checkout main\nB\n", repo},
		{`git checkout "unterminated`, repo},
		{"VAL=$(git rev-parse HEAD) git checkout main", repo},
		{"git worktree remove .", repo},
		{"git worktree remove -f .", repo},
		{"git worktree remove --force .", repo},
		{"git worktree remove -- .", repo},
		{"git worktree move . " + filepath.ToSlash(filepath.Join(other, "moved")), repo},
		{"git worktree move -f . " + filepath.ToSlash(filepath.Join(other, "moved")), repo},
		{"git worktree remove " + slashed, other},
		{"git worktree remove -f " + slashed, other},
		{"git worktree remove --force " + slashed, other},
		{"git worktree move " + slashed + " " + filepath.ToSlash(filepath.Join(other, "moved")), other},
		{"git -C " + filepath.ToSlash(other) + " worktree remove " + slashed, other},
		{"git worktree remove ..", filepath.Join(repo, "agent")},
		{"git worktree remove ../icebath", repo},
	} {
		if op := rewrite(c.command, c.cwd, repo); op == "" {
			t.Errorf("%q run in %s was not found to rewrite the checkout", c.command, c.cwd)
		}
	}
}

func TestATildeInAGitFolderIsTheHomeFolder(t *testing.T) {
	repo := checkout(t)
	t.Setenv("HOME", filepath.Dir(repo))
	t.Setenv("USERPROFILE", filepath.Dir(repo))
	if op := rewrite("git -C ~/icebath checkout main", outside(t), repo); op == "" {
		t.Fatal("git -C ~/icebath checkout main was not found")
	}
}

func TestCommandsThatLeaveTheCheckoutAloneGoThrough(t *testing.T) {
	repo := checkout(t)
	other := outside(t)
	slashed := filepath.ToSlash(repo)
	for _, c := range []struct{ command, cwd string }{
		{"git status", repo}, {"git log --oneline -5", repo}, {"git diff main...HEAD", repo}, {"git branch --show-current", repo},
		{"git stash list", repo}, {"git stash show -p", repo}, {"git stash create", repo}, {"git stash store abc123", repo},
		{"git stash drop", repo}, {"git stash clear", repo}, {"git reset --soft HEAD~1", repo}, {"git reset --mixed HEAD~1", repo},
		{"git restore --staged pyproject.toml", repo}, {"git clean --dry-run -fd", repo}, {"git clean -nd", repo},
		{"git commit -m 'msg'", repo}, {"git add -A", repo}, {"git fetch origin main", repo},
		{"git worktree add /tmp/wt feature-branch", repo}, {"git push fork feature-branch", repo}, {"ls -la", repo},
		{"grep -rn checkout tools/", repo},
		{"git checkout main", other},
		{"git -C " + filepath.ToSlash(other) + " checkout main", repo},
		{"cd " + filepath.ToSlash(other) + " && git checkout main", repo},
		{"echo " + slashed + " && git checkout main", other},
		{"grep checkout file.txt", repo},
		{"gh api /repos/example/pr/checkout", repo},
		{`echo "safe | git checkout main"`, repo},
		{"echo '$(git checkout main)'", repo},
		{`printf '%s\n' 'git checkout main'`, repo},
		{"cat > script.sh <<'EOF'\ngit checkout main\nEOF\n", repo},
		{"python - <<'PY'\nprint('git checkout main')\nPY\n", repo},
		{"cat <<'EOF' | grep '| bash'\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | bash -c 'echo hi'\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | bash run.sh\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | python3\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' && bash\ngit checkout main\nEOF\n", repo},
		{"(cat <<'EOF'); bash\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' | grep x\ngit checkout main\nEOF\nbash\n", repo},
		{"cat <<'EOF' | bash run.sh 2>/dev/null\ngit checkout main\nEOF\n", repo},
		{"cat <<'EOF' > notes.md\ngit checkout main\nEOF\n", repo},
		{"(cd " + slashed + " && git status); git checkout main", filepath.Dir(repo)},
		{"cd " + slashed + " | cat; git checkout main", filepath.Dir(repo)},
		{"cd " + slashed + " || git checkout main", filepath.Dir(repo)},
		{"", repo},
		{"git worktree add " + filepath.ToSlash(filepath.Join(other, "wt")), repo},
		{"git worktree add -b feature " + filepath.ToSlash(filepath.Join(other, "wt")), repo},
		{"git worktree list", repo}, {"git worktree list --porcelain", repo}, {"git worktree prune", repo},
		{"git worktree lock " + filepath.ToSlash(filepath.Join(other, "wt")), repo},
		{"git worktree unlock " + filepath.ToSlash(filepath.Join(other, "wt")), repo},
		{"git worktree remove " + filepath.ToSlash(filepath.Join(other, "wt")), repo},
		{"git worktree move " + filepath.ToSlash(filepath.Join(other, "wt")) + " " + filepath.ToSlash(filepath.Join(other, "wt-dest")), repo},
		{"git worktree", repo}, {"git worktree remove", repo}, {"git worktree move", repo}, {"git worktree -f", repo},
	} {
		if op := rewrite(c.command, c.cwd, repo); op != "" {
			t.Errorf("%q run in %s was taken for %q", c.command, c.cwd, op)
		}
	}
}

// An alias the user's git config holds is read with the git of the session's search path
func TestAGitAliasTheUserConfiguredIsFollowed(t *testing.T) {
	repo := checkout(t)
	bin := t.TempDir()
	name, script := "git", "#!/bin/sh\necho checkout\n"
	if runtime.GOOS == "windows" {
		name, script = "git.bat", "@echo checkout\r\n"
	}
	if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	session := func() map[string]string { return map[string]string{"PATH": bin} }
	if op := findRewrite(shell.Lexer{}, "git co main", repo, repo, 0, session); op != "git checkout" {
		t.Fatalf("git co main with co configured as checkout gave %q", op)
	}
}

func TestTheRefusalNamesTheCheckoutAndADiskBackedScratchClone(t *testing.T) {
	text := rewriteRefusal("git rebase", "/src/icebath", "/home/me/.icebath/profiles/default/scratch")
	for _, want := range []string{"`git rebase`", "(/src/icebath)", "git clone --shared /src/icebath /home/me/.icebath/profiles/default/scratch/<task>"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal %q lacks %q", text, want)
		}
	}
}

func TestHeredocBodiesAreBlankedWithEveryOffsetKept(t *testing.T) {
	command := "cat <<'A' | grep x\nn\xc3\xa9 \xe2\x80\xa8 b\nA\nbash <<-B\n\tgit checkout main\n\tB\n"
	masked, heredocs := maskHeredocs(command)
	if len(masked) != len(command) {
		t.Fatalf("the masked command has %d bytes, the command %d", len(masked), len(command))
	}
	if len(heredocs) != 2 {
		t.Fatalf("found %d heredocs, want 2", len(heredocs))
	}
	for _, h := range heredocs {
		if masked[h.opener:h.opener+2] != "<<" {
			t.Errorf("the heredoc %q opens at %d, where the masked command holds %q", h.delimiter, h.opener, masked[h.opener:])
		}
	}
	if !heredocs[1].tabs || heredocs[1].delimiter != "B" || strings.Join(heredocs[1].body, "") != "\tgit checkout main\n" {
		t.Errorf("the second heredoc read as %+v", heredocs[1])
	}
	if strings.Contains(masked, "git checkout") || strings.Contains(masked, "\xc3\xa9") {
		t.Errorf("a body stayed in %q", masked)
	}
}

// The opener of a heredoc reads as its pattern does in a backtracking engine
func TestHeredocOpenersReadAsTheirPatternBacktracks(t *testing.T) {
	for _, c := range []struct {
		rest      string
		end       int
		tabs      bool
		delimiter string
		ok        bool
	}{
		{"<<EOF", 5, false, "EOF", true},
		{"<<EOF;x", 5, false, "EOF", true},
		{"<<-'E F'x", 8, true, "E F", true},
		{`<<"a"b`, 5, false, "a", true},
		{"<< \tEND |", 7, false, "END", true},
		// Before a quote that never closes, a blank reads as an empty word
		{"<< 'x", 2, false, "", true},
		{"<<- 'x", 3, true, "", true},
		// Right after the operator nothing else reads, and with a dash the dash starts a bare word
		{"<<'x", 0, false, "", false},
		{"<<-'x", 5, false, "-'x", true},
		{"<<'x\n'", 0, false, "", false},
		{"<<", 2, false, "", true},
	} {
		end, tabs, delimiter, ok := heredocOpener(c.rest)
		if end != c.end || tabs != c.tabs || delimiter != c.delimiter || ok != c.ok {
			t.Errorf("heredocOpener(%q) = %d %v %q %v, want %d %v %q %v", c.rest, end, tabs, delimiter, ok, c.end, c.tabs, c.delimiter, c.ok)
		}
	}
}

func TestPhysicalLinesSplitWherePythonSplitsLines(t *testing.T) {
	got := physicalLines("a\vb\r\nc\rd\xe2\x80\xa8e\x1cf\u0085g\fh")
	want := []string{"a\v", "b\r\n", "c\r", "d\xe2\x80\xa8", "e\x1c", "f\u0085", "g\f", "h"}
	if !slices.Equal(got, want) {
		t.Fatalf("physicalLines = %q, want %q", got, want)
	}
}

// The checkout found is the folder holding this package four folders down
func TestTheSourceCheckoutIsTheFolderThisPackageSitsIn(t *testing.T) {
	root := sourceRoot()
	if root != "" && !fsx.IsFile(filepath.Join(root, "internal", "approvals", "detect", "selfrepo.go")) {
		t.Fatalf("the checkout found, %s, does not hold this package", root)
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return
	}
	want := fsx.Resolved(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(file)))))
	if fsx.Exists(filepath.Join(want, ".git")) && root != want {
		t.Fatalf("the checkout found is %q, want %q", root, want)
	}
}
