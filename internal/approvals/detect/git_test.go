package detect

import (
	"regexp"
	"strings"
	"testing"

	"github.com/dlclark/regexp2/v2"
)

// The git rows of the dangerous table, as the table builds them from the text of git.go
var gitRows = []string{
	gitPrefix + `reset\s+--h(?:a(?:r(?:d)?)?)?\b`,
	gitPush + gitPushArgs + gitPushArgStart + `--forc[a-z]*\b`,
	gitPush + gitPushArgs + gitPushArgStart + `-(?!-)[a-np-z]*f[a-z]*\b`,
	gitPush + gitPushArgs + `(?<!\s)(?<!\s-o)(?<!\s--push-option)\s+["']?\+[^\s;&|\n]+`,
	gitPrefix + `clean\s+-[^\s]*f`,
	gitPrefix + `branch\s+(?-i:-D)\b`,
	gitPrefix + `branch\b[^;|&\n]*?(?:-d\b|--delete\b)[^;|&\n]*?(?:-f\b|--force\b)`,
	gitPrefix + `branch\b[^;|&\n]*?(?:-f\b|--force\b)[^;|&\n]*?(?:-d\b|--delete\b)`,
}

// An escaped character read as itself, as normalization reads it
var gitTestEscape = regexp.MustCompile(`\\([^\n])`)

// Whether a git row flags the command as written or its escaped-word variant, the two variants of it these rows decide on
func gitFlagged(t *testing.T, rows []*regexp2.Regexp, command string) bool {
	t.Helper()
	joined := gitTestEscape.ReplaceAllString(joinEscapedWordChars(command), "$1")
	for _, re := range rows {
		if pythonMatches(t, re, command) || pythonMatches(t, re, joined) {
			return true
		}
	}
	return false
}

func compiledGitRows(t *testing.T) []*regexp2.Regexp {
	t.Helper()
	rows := make([]*regexp2.Regexp, len(gitRows))
	for i, row := range gitRows {
		rows[i] = pythonRegexp(t, row)
	}
	return rows
}

func TestGitGlobalOptionsReachTheSubcommand(t *testing.T) {
	rows := compiledGitRows(t)
	for _, command := range []string{
		"git -C /tmp/x reset --hard",
		"git --work-tree /tmp/x reset --hard",
		"git -c core.pager=cat reset --hard",
		"git --git-dir /tmp/x/.git --work-tree /tmp/x reset --hard",
		"git --no-pager -C /tmp/x reset --hard",
		"git -C /tmp/x push --force origin main",
		"git -C /tmp/x push -f origin main",
		"git -C /tmp/x clean -fdx",
		"git -C /tmp/x branch -D feature",
		"git -C /tmp/x branch --delete --force feature",
		"git -c core.pager=cat branch --force --delete feature",
		`git -C "/tmp/g space" reset --hard`,
		`git -C "/tmp/g space" push --force origin main`,
		`git -C "/tmp/g space" clean -fdx`,
		`git -C "/tmp/g space" branch -D feature`,
		"git --work-tree '/tmp/g space' --git-dir '/tmp/g space/.git' reset --hard",
		`git --git-dir="/tmp/g space/.git" reset --hard`,
		`git -C my\ repo push --force`,
		`git -C /a\ b\ c reset --hard`,
		`git -c user.name=a\ b clean -fd`,
		"git -C /tmp/my\\\tdir branch -D old",
		`git -c user.name="John \"Big John\" Doe" reset --hard`,
		`git -c user.name=O\'Brien push --force`,
		`git -C 'a\' -c user.name=O\'Brien push --force`,
		`git -c user.name="O'Brien \"Big Jr\" O'Neil" reset --hard`,
		"git -C $(git rev-parse --show-toplevel) push --force",
		"git -C $(realpath $(pwd)) push --force origin main",
		"git -C $(dirname $(realpath $(pwd))) push --force origin main",
		"git -C $(a $(b $(c $(d)))) reset --hard",
		"git -C `git rev-parse --show-toplevel` reset --hard",
		"git --new-flag push --force",
		"git -q push -f",
		"git --config-env a.b=GIT reset --hard",
		"git --super-prefix x/ clean -fd",
		"git --attr-source HEAD branch -D old",
	} {
		if !gitFlagged(t, rows, command) {
			t.Errorf("not flagged: %q", command)
		}
	}
	for _, command := range []string{
		"git -C /tmp/x status",
		"git -C /tmp/x push origin main",
		"git -C /tmp/x branch -d feature",
		"git -C /tmp/x reset --soft HEAD~1",
		"git --no-pager log push --force",
		"git status && echo push --force",
		`git -C "/tmp/g space" status`,
		`git -C my\ repo push origin main`,
		"git -C $(git rev-parse --show-toplevel) push origin main",
		"git -C $(realpath $(pwd)) push origin main",
		"git --no-pager log --oneline push --force",
		"git -P log --oneline push --force",
		"git -q log push --force",
		"git -C $(dirname $(realpath $(pwd))) push origin main",
	} {
		if gitFlagged(t, rows, command) {
			t.Errorf("flagged: %q", command)
		}
	}
}

func TestGitForcePushIsTheSegmentsOwn(t *testing.T) {
	rows := compiledGitRows(t)
	for _, command := range []string{
		"git push --force origin main",
		"git push --force-with-lease origin main",
		"git push --force-with-lease=refs/heads/main:refs/heads/main origin main",
		"git push -f origin main",
		"git push -qf origin main",
		"git push -fq origin main",
		"git push origin +main",
		"git push +HEAD:refs/heads/main origin",
		"git -C /repo push -f origin main",
		"git -c core.hooksPath=/dev/null push -f origin main",
		"git --no-pager push --force origin main",
		"cd /r && git push -f origin main",
		"git push -q && git push -f",
		"git push origin main; git push -f",
		`git push "-f" origin main`,
		"git push origin '+main'",
		"git push -o ci.skip origin +main",
		"git push origin topic--push-option +main",
		"git push origin  +main",
		"git push origin main 2>&1 --force",
		"git push origin main &>/dev/null -f",
		"git push origin main >|log --force",
		`git push origin it\'s -f`,
		`git push origin a\"b -f`,
		`git push origin a\\b -f`,
		"git --git-dir /x/.git push -f",
		"git -C/repo push -f",
		`git -C "/my repo" push -f`,
		"git --exec-path /usr/lib/git-core push -f",
		"git --attr-source HEAD push -f",
		"git push -o 'ci;skip' -f origin main",
		`git push -o "a&b" -f origin main`,
		"git push --push-option='x|y' --force origin main",
		"git push --receive-pack='a|b' -f origin main",
		`git push --exec="x;y" -f origin`,
		"git push origin main '&' -f",
		`git push "--force" origin main`,
		"git push -fo ci.skip origin main",
		`git push -o ci\;skip -f origin main`,
		`git push -o a\|b --force origin main`,
		`git push origin main \& -f`,
		"git --work-tree=/w/git push x.git --force -o x.git --force main-fix --mirror push",
		"git push /w/git --force -o /a/git --force feat push",
		"git push a=git https://h/r.git a=git --git-dir=/r/.git -f --git-dir=/r/.git push",
	} {
		if !gitFlagged(t, rows, command) {
			t.Errorf("not flagged: %q", command)
		}
	}
	for _, command := range []string{
		"git push origin main",
		"git push --dry-run origin main",
		"git push -u origin main",
		"git push --set-upstream origin main",
		"git push origin feature/foo-bar",
		"git push origin feature+f",
		"git push --follow-tags origin main",
		"git push --receive-pack=/usr/bin/git-receive-pack origin main",
		"git push -ofoo origin main",
		"git push -o 'note -f' origin main",
		"git push -o +foo origin main",
		"git push --push-option +foo origin main",
		"git push -o  +foo origin main",
		"git push --push-option \t+foo origin main",
		"git push -q origin HEAD:wo/x && grep -f patterns.txt log",
		"git push origin main; pkill -f stale-watcher",
		"git push origin main | grep -f patterns.txt",
		"git push origin main && grep -f patterns.txt log",
		"git push --quiet origin main && git log -f",
		"git push -q 2>&1 | grep -f patterns.txt",
		"git push origin main >| log; pkill -f stale-watcher",
		"git push -o 'a;b' origin main && grep -f patterns.txt",
		`git push -o a\;b origin main && grep -f patterns.txt`,
	} {
		if gitFlagged(t, rows, command) {
			t.Errorf("flagged: %q", command)
		}
	}
}

func TestGitOptionSpellingsGiveThePlainVerdict(t *testing.T) {
	rows := compiledGitRows(t)
	const repo = "/home/user/scratch/repo"
	options := [][2]string{{"--git-dir", repo + "/.git"}, {"--git-dir", repo}, {"--work-tree", repo}, {"-C", repo}, {"-C", "~/git"},
		{"-C", repo + "/.git"}, {"-c", "user.name=x"}, {"-c", "alias.lg=git"}, {"--namespace", "ns"}, {"--exec-path", "/usr/lib/git"},
		{"--config-env", "a.b=GIT"}, {"--attr-source", "HEAD"}}
	subcommands := []string{"reset --hard", "clean -fd", "branch -D old", "push --force origin x", "push origin +x", "push origin main",
		"push --all origin", "status", "log --oneline", "push origin feature-x", "reset --soft HEAD~1", "branch -d old"}
	for _, subcommand := range subcommands {
		want := gitFlagged(t, rows, "git "+subcommand)
		for _, o := range options {
			option, value := o[0], o[1]
			glued := option + value
			if strings.HasPrefix(option, "--") {
				glued = option + "=" + value
			}
			for _, spelling := range []string{option + " " + value, glued, option + " " + value + " " + option + " " + value, glued + " " + glued,
				option + " " + value + " --no-pager", "--no-pager " + glued} {
				if command := "git " + spelling + " " + subcommand; gitFlagged(t, rows, command) != want {
					t.Errorf("%q: flagged is %v, the plain command's is %v", command, !want, want)
				}
			}
		}
	}
}

func TestGitAnchoredPushReadsPastOptionsEndingInGit(t *testing.T) {
	re := pythonRegexp(t, cmdPos+gitAnchored)
	for _, command := range []string{
		"git --git-dir=/home/user/scratch/repo/.git push origin main",
		"git --git-dir /home/user/scratch/repo/.git push --all",
		"git -C ~/git --git-dir=/home/user/scratch/repo/.git push origin HEAD:main",
		"git -C a/git -C b/git -C c/git push origin main",
		"git -C a/git -C b/git -C c/git push --mirror",
	} {
		if !pythonMatches(t, re, command) {
			t.Errorf("anchored push missed %q", command)
		}
	}
	if pythonMatches(t, re, "echo git push origin main") {
		t.Error("anchored push matched git as an argument")
	}
}

func TestGitRunsScanInLinearTime(t *testing.T) {
	rows := compiledGitRows(t)
	for _, option := range []string{"-c", "-c a=b", "-C '/a b'", "--git-dir x"} {
		run := "git " + strings.Repeat(option+" ", 60)
		if gitFlagged(t, rows, run+"x") {
			t.Errorf("%q run with no subcommand flagged", option)
		}
		if !gitFlagged(t, rows, run+"reset --hard") {
			t.Errorf("%q run before reset --hard not flagged", option)
		}
	}
	if !gitFlagged(t, rows, "git "+strings.Repeat("--opt val --flag=x -q - ", 58)+"-C /tmp/r push --force origin x") {
		t.Error("unlisted options with values hid push --force")
	}
	for _, prefix := range []string{"git", "git -C /tmp/r", "git --git-dir=/tmp/r/.git"} {
		for _, bulk := range []string{strings.Repeat("--exclude ", 58), strings.Repeat("--opt val ", 58), strings.Repeat("--opt=val ", 58),
			strings.Repeat("-C'/tmp/a b' -c 'k=v' ", 58), strings.Repeat(`-C /a\ b\ c -c k=v\ w `, 58), "-C " + strings.Repeat("$(pwd)", 58) + " "} {
			if gitFlagged(t, rows, prefix+" "+bulk+"log --oneline") {
				t.Errorf("%q %.40q... log flagged", prefix, bulk)
			}
		}
	}
	for _, value := range []string{strings.Repeat("$(", 30000), strings.Repeat("$(a ", 25000), "$(" + strings.Repeat("(a)", 30000),
		"$(" + strings.Repeat("((a)", 25000)} {
		if gitFlagged(t, rows, "git -C "+value+" log --oneline") {
			t.Errorf("unclosed substitution %.20q... flagged", value)
		}
	}
	for _, c := range [][2]string{{"", "git -c "}, {"", "git push "}, {"git push ", "-c git "}} {
		if gitFlagged(t, rows, c[0]+strings.Repeat(c[1], 3000)+"x;") {
			t.Errorf("repeated %q flagged", c[1])
		}
	}
	for _, unit := range []string{">&", "&>", ">|", "'a' ", `"a" `, "'", `"`, `\`, "-c "} {
		if gitFlagged(t, rows, "git push origin main "+strings.Repeat(unit, 200)) {
			t.Errorf("push followed by %q run flagged", unit)
		}
	}
	const repo = "/home/user/scratch/repo"
	for _, unit := range []string{"-C a/git ", "-c git ", "--git-dir=" + repo + "/.git ", "--opt a/.git -q ", "-C a/git -c a -c a "} {
		if gitFlagged(t, rows, "git "+strings.Repeat(unit, 3900/len(unit))+"log") {
			t.Errorf("%q run flagged", unit)
		}
	}
	for _, unit := range []string{"/a/git -o /b/git push ", "x.git -o y.git -q push "} {
		if gitFlagged(t, rows, "git push "+strings.Repeat(unit, 3900/len(unit))+"feature") {
			t.Errorf("push %q run flagged", unit)
		}
	}
}

func TestJoinEscapedWordChars(t *testing.T) {
	for _, c := range [][2]string{
		{`git -C my\ repo push`, `git -C my_repo push`},
		{"a\\;b a\\&b a\\|b a\\\tb a\\\"b a\\'b a\\`b", "a_b a_b a_b a_b a_b a_b a_b"},
		{`'a\;b' 'a\ b'`, `'a_b' 'a\ b'`},
		{`"a\ b" "x\"y" "c\nd"`, `"a_b" "x_y" "c\nd"`},
		{`a\nb \é`, `a\nb \é`},
		{"a\\\nb", "a\\\nb"},
		{`'unclosed\;`, `'unclosed_`},
	} {
		if got := joinEscapedWordChars(c[0]); got != c[1] {
			t.Errorf("joinEscapedWordChars(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}
