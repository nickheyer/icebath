package shell

import (
	"iter"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Test helper implementing Rules with literal variants, sh/bash -c payloads, and rm operand offsets.
type writtenRules struct{}

var writtenRm = regexp.MustCompile(`(?:^|[\s;&|(])rm(?:\.exe)?\s+(?:-\S*\s+)*`)

func (writtenRules) Variants(_ Lexer, command string, capped *[]string) iter.Seq[string] {
	if command == "deeper" && capped != nil {
		*capped = append(*capped, command)
	}
	return slices.Values([]string{command})
}

func (writtenRules) Payloads(_ Lexer, command string) iter.Seq[string] {
	return func(yield func(string) bool) {
		words, err := strs.Shell(command)
		if err == nil && len(words) > 2 && (words[0] == "sh" || words[0] == "bash") && words[1] == "-c" {
			yield(words[2])
		}
	}
}

func (writtenRules) Local() bool {
	return false
}

func (writtenRules) RmOperands(variant string) []int {
	var ends []int
	for _, m := range writtenRm.FindAllStringIndex(variant, -1) {
		ends = append(ends, m[1])
	}
	return ends
}

// runStarts returns the first word of every argument-vector command Runs reads in line, and every command string it hands to a shell.
func runStarts(line string) (starts, codes []string) {
	words := strings.Fields(line)
	for _, run := range Runs(words[0], words[1:]) {
		if run.Shell {
			codes = append(codes, run.Code)
		} else {
			starts = append(starts, words[1+run.At])
		}
	}
	return starts, codes
}

// Verify a cluster of short wrapper options ends at the first letter taking a value, which takes the rest of its word or the next word.
func TestWrapperClustersReadGetopt(t *testing.T) {
	cases := []struct {
		line   string
		starts []string
		codes  []string
	}{
		{"xargs -IfooI echo x", []string{"echo"}, nil},
		{"sudo -ul reboot", []string{"reboot"}, nil},
		{"sudo -nl reboot", nil, nil},
		{"env -viS/bin/sh x", nil, []string{"/bin/sh x"}},
		{"env -uS x", []string{"x"}, nil},
		{"env -iv reboot", []string{"reboot"}, nil},
		{"nice -n5 reboot", []string{"reboot"}, nil},
		{"screen -dmS name reboot", []string{"reboot"}, nil},
		{"timeout - reboot", []string{"-", "reboot"}, nil},
		{"unknown -abc reboot", nil, nil},
	}
	for _, c := range cases {
		if starts, codes := runStarts(c.line); !slices.Equal(starts, c.starts) || !slices.Equal(codes, c.codes) {
			t.Errorf("Runs(%q) starts %q and codes %q, want %q and %q", c.line, starts, codes, c.starts, c.codes)
		}
	}
}

// Verify LongName spells out an exact or unambiguous abbreviation of a wrapper's long option and keeps any =value.
func TestLongNameCompletesAbbreviations(t *testing.T) {
	cases := []struct{ wrapper, word, want string }{
		{"sudo", "--chd=x", "--chdir=x"},
		{"sudo", "--us", "--user"},
		{"sudo", "--non", "--non-interactive"},
		{"sudo", "--user", "--user"},
		{"sudo", "--user=root", "--user=root"},
		// Ambiguous prefixes, unknown names, short options and -- stay unchanged.
		{"sudo", "--l", "--l"},
		{"sudo", "--", "--"},
		{"sudo", "--nothing", "--nothing"},
		{"sudo", "-u", "-u"},
		// Every GNU wrapper's long options abbreviate, not only sudo's.
		{"env", "--chd", "--chdir"},
		{"env", "--uns", "--unset"},
		{"timeout", "--kill=1", "--kill-after=1"},
		{"su", "--comm", "--command"},
		{"flock", "--time", "--timeout"},
		{"/usr/bin/chrt", "--sched-r", "--sched-runtime"},
		{"ls", "--al", "--al"},
	}
	for _, c := range cases {
		if got := LongName(c.wrapper, c.word); got != c.want {
			t.Errorf("LongName(%q, %q) = %q, want %q", c.wrapper, c.word, got, c.want)
		}
	}
}

// Verify which wrapper options take the next word, which need an integer, and that an option the table does not know is read both ways.
// A value strtol rejects makes the wrapper fail, but the reading is kept as a guess so the command behind it stays read; leading blanks
// are a number, as strtol reads them.
func TestWrapperOptionsTellValuesApart(t *testing.T) {
	cases := []struct {
		line   string
		starts []string
	}{
		{"sudo -u root reboot", []string{"reboot"}},
		{"sudo -h host reboot", []string{"host", "reboot"}},
		{"sudo -H reboot", []string{"reboot"}},
		{"sudo -C 3 reboot", []string{"reboot"}},
		{"sudo -C x reboot", []string{"reboot"}},
		{"sudo --close-from 3 reboot", []string{"reboot"}},
		{"sudo --close-from x reboot", []string{"reboot"}},
		{"sudo -nu root reboot", []string{"reboot"}},
		{"nice -n 5 reboot", []string{"reboot"}},
		{"nice -n x reboot", []string{"reboot"}},
		{"nice --adjustment 5 reboot", []string{"reboot"}},
		{"nice -10 reboot", []string{"reboot"}},
		{"xargs -IfooI echo", []string{"echo"}},
		{"timeout --signal KILL 5 reboot", []string{"reboot"}},
		{"timeout --preserve-status 5 reboot", []string{"reboot"}},
		{"ionice -c 3 reboot", []string{"reboot"}},
		{"ionice -n x reboot", []string{"reboot"}},
		{"env -i reboot", []string{"reboot"}},
		{"env - reboot", []string{"reboot"}},
		{"env -- - x", []string{"-"}},
		{"nocache -D f reboot", []string{"reboot"}},
		{"nsenter -t 1 -W reboot", []string{"reboot"}},
		{"chrt -o reboot", []string{"reboot"}},
		{"chrt -o 5 reboot", []string{"reboot"}},
		{"script -q /dev/null reboot", []string{"reboot"}},
		{"run0 -u root reboot", []string{"reboot"}},
		{"gosu root reboot", []string{"reboot"}},
		{"su-exec root reboot", []string{"reboot"}},
		{"s6-setuidgid app reboot", []string{"reboot"}},
		{"bwrap --ro-bind / / --dev /dev reboot", []string{"reboot"}},
		{"flatpak-spawn --host reboot", []string{"reboot"}},
		{"dbus-run-session -- reboot", []string{"reboot"}},
		{"xvfb-run -a -s x reboot", []string{"reboot"}},
		{"start /wait reboot", []string{"reboot"}},
		{"call reboot", []string{"reboot"}},
		{"env --frob V sh", []string{"V", "sh"}},
		{"chrt -T 1000 -P 2000 0 sh", []string{"sh"}},
		{"setpriv --ruid 0 sh", []string{"sh"}},
	}
	for _, c := range cases {
		starts, _ := runStarts(c.line)
		slices.Sort(starts)
		if want := slices.Sorted(slices.Values(c.starts)); !slices.Equal(starts, want) {
			t.Errorf("Runs(%q) starts %q, want %q", c.line, starts, want)
		}
	}
}

func TestSkipRedirectsStepsOverOperatorAndTarget(t *testing.T) {
	cases := []struct {
		text string
		pos  int
		want int
	}{
		{"2>/dev/null reboot", 0, 11},
		{">> log cmd", 0, 6},
		{"2>&1 cmd", 0, 4},
		{"&>log x", 0, 5},
		{"<<<word cmd", 0, 7},
		{"2>/dev/null >log x", 0, 16},
		{"  >log x", 0, 6},
		{"cmd >log", 0, 0},
		// Heredocs and process substitutions are not treated as redirections.
		{"<<EOF cat", 0, 0},
		{"<(cmd) x", 0, 0},
		{">(tee) x", 0, 0},
		// >>( is parsed as > before >(, leaving no target word.
		{">>(x)", 0, 0},
		// Missing target stops before the operator.
		{"2>", 0, 0},
		{"x >", 1, 1},
		// Redirections do not cross newlines.
		{"\n>log x", 0, 0},
		{"٢>log x", 0, len("٢>log")},
	}
	for _, c := range cases {
		if got := (Lexer{}).SkipRedirects(c.text, c.pos); got != c.want {
			t.Errorf("SkipRedirects(%q, %d) = %d, want %d", c.text, c.pos, got, c.want)
		}
	}
}

func TestTimeoutDurationReadsStrtod(t *testing.T) {
	for _, word := range []string{"5", ".5", "5.", "1.5", "+5", "+.5", "1e3", "1E-3", "2.5e+2s", "5s", "5m", "5h", "5d", "0x1F", "0x1fs", "0X10h",
		"inf", "INF", "infinity", "Infinity", "infs", "infinityd", string(rune(0x131)) + "nf", string(rune(0x130)) + "NF",
		string(rune(0x661)) + "s"} {
		if !timeoutDuration(word) {
			t.Errorf("timeoutDuration(%q) = false, want true", word)
		}
	}
	for _, word := range []string{"", "-5", "++5", ".", "e3", "5ms", "5x", "0x", "0xg", "inf5", "infinit", "echo", "reboot", "5 ", "1e", "5S"} {
		if timeoutDuration(word) {
			t.Errorf("timeoutDuration(%q) = true, want false", word)
		}
	}
}

func TestWholeNumberAndScreenLists(t *testing.T) {
	for word, want := range map[string]bool{"5": true, "-10": true, "+3": true, "007": true, "": false, "-": false, "+-1": false, "1.5": false,
		"echo": false, "'5'": false} {
		if got := wholeNumber(word); got != want {
			t.Errorf("wholeNumber(%q) = %v, want %v", word, got, want)
		}
	}
	for word, want := range map[string]bool{"-ls": true, "-list": true, "-wipe": true, "-dls": true, "-dli": true, "-lsx": true, "-l": false,
		"-S": false, "-Sls": false, "-dmS": false, "-r": false, "-wip": false, "-l5": false, "--ls": false, "ls": false} {
		if got := screenList(word); got != want {
			t.Errorf("screenList(%q) = %v, want %v", word, got, want)
		}
	}
}

// Verify a query or listing option makes a wrapper run nothing, and env -S (or an abbreviation of --split-string) hands its string to
// be split into the command.
func TestQueryAndSplitOptions(t *testing.T) {
	queries := []struct {
		line string
		runs bool
	}{
		{"command -v reboot", false},
		{"command -pv reboot", false},
		{"command -p reboot", true},
		{"sudo -l reboot", false},
		{"sudo -nl reboot", false},
		{"sudo -ln reboot", false},
		{"sudo -ul reboot", true},
		{"sudo -k reboot", true},
		{"sudo --list reboot", false},
		{"sudo --list=x reboot", false},
		{"ionice -p 1 reboot", false},
		{"screen -r name", false},
		{"screen -ls reboot", false},
		{"screen -S x reboot", true},
		{"nice -l reboot", true},
		{"xargs --show-limits reboot", true},
		{"screen -S s -X stuff reboot", true},
		{"screen -S s -X quit", false},
	}
	for _, c := range queries {
		words := strings.Fields(c.line)
		if runs := len(Runs(words[0], words[1:])) > 0; runs != c.runs {
			t.Errorf("Runs(%q) runs something = %v, want %v", c.line, runs, c.runs)
		}
	}
	splits := []struct {
		line string
		want bool
	}{
		{"env -S x", true},
		{"env -iS x", true},
		{"env -Secho", true},
		{"env --split-string x", true},
		{"env --split-string=x", true},
		{"env --split x", true},
		{"env -uS x", false},
		{"sudo -S reboot", false},
	}
	for _, c := range splits {
		if _, codes := runStarts(c.line); (len(codes) > 0) != c.want {
			t.Errorf("Runs(%q) splits a string = %v, want %v", c.line, len(codes) > 0, c.want)
		}
	}
}

func TestWrapperEndFindsTheProgramAndTheWrappers(t *testing.T) {
	cases := []struct {
		text     string
		want     int
		wrappers []int
	}{
		{"nice -n 5 sudo -S id", 18, []int{0, 10}},
		{"X=1 2>/dev/null nice timeout 5 reboot", 31, []int{16, 21}},
		{"ls -l", 0, nil},
		// Non-executing query options stop the wrapper chain at start.
		{"command -v reboot", 0, []int{0}},
		// Retains env -S in place so carriedVariants parses its split string.
		{"env -i -S 'echo' reboot", 0, []int{0}},
		{"sudo env -S reboot", 5, []int{0, 5}},
		{"nice", 0, []int{0}},
	}
	for _, c := range cases {
		var wrappers []int
		if got := (Lexer{}).WrapperEnd(c.text, 0, &wrappers); got != c.want || !slices.Equal(wrappers, c.wrappers) {
			t.Errorf("WrapperEnd(%q) = %d with wrappers %v, want %d with %v", c.text, got, wrappers, c.want, c.wrappers)
		}
	}
	if got := (Lexer{}).WrapperEnd("ls; nice reboot", 4, nil); got != 9 {
		t.Errorf("WrapperEnd from a later start = %d, want 9", got)
	}
}

func TestStripWrappersPutsTheVerbAtCommandPosition(t *testing.T) {
	cases := []struct{ text, want string }{
		{"nice reboot", " reboot"},
		{"timeout -s KILL 5 reboot", " reboot"},
		{"timeout --signal KILL 5 reboot", " reboot"},
		{"timeout -k 5s 10 reboot", " reboot"},
		{"sudo -u root reboot", " reboot"},
		{"sudo -h host reboot", " reboot"},
		{"sudo --host host reboot", " reboot"},
		{"sudo -H echo reboot", " echo reboot"},
		{"sudo --chd=/tmp reboot", " reboot"},
		{"sudo --us root reboot", " reboot"},
		{"sudo -C 3 reboot", " reboot"},
		{"sudo -ul reboot", " reboot"},
		{"sudo -k nice reboot", " reboot"},
		{"nice sudo -k reboot", " reboot"},
		{"X=1 nice reboot", " reboot"},
		{`nice busybox "reboot"`, ` "reboot"`},
		{`busybox "reboot"`, ` "reboot"`},
		{"/bin/busybox reboot", " reboot"},
		{"/usr/bin/nice reboot", " reboot"},
		{"usr/bin/env -i reboot", " reboot"},
		{`n\ice reboot`, " reboot"},
		{"'nice' reboot", " reboot"},
		{"nice -n 10 reboot", " reboot"},
		{"nice -n -10 reboot", " reboot"},
		{"nice -10 reboot", " reboot"},
		{"nice -n 5 -- echo reboot", " echo reboot"},
		{"ionice -c best-effort rm -rf /", " rm -rf /"},
		{"ionice -c3 cp big.iso /mnt/backup/", " cp big.iso /mnt/backup/"},
		{"stdbuf -o L rm -rf /", " rm -rf /"},
		{"stdbuf -oL rm -rf /", " rm -rf /"},
		{"env FOO=1 timeout --signal KILL 5 rm -rf /", " rm -rf /"},
		{"env -i FOO=1 reboot", " reboot"},
		{"env --unset=FOO rm -rf /", " rm -rf /"},
		{"env -- reboot", " reboot"},
		{"doas reboot", " reboot"},
		{"doas -u root rm -rf /", " rm -rf /"},
		{"xargs reboot", " reboot"},
		{"xargs -n1 reboot", " reboot"},
		{"xargs -IfooI echo reboot", " echo reboot"},
		{"xargs -I{} echo reboot", " echo reboot"},
		{"flock /tmp/x.lock reboot", " reboot"},
		{"flock -w 5 /tmp/x.lock reboot", " reboot"},
		{"flock -- /tmp/x.lock reboot", " reboot"},
		{"prlimit --pid 1 reboot", " reboot"},
		{"unbuffer reboot", " reboot"},
		{"screen -S name reboot", " reboot"},
		{"screen -dmS name reboot", " reboot"},
		{"command reboot", " reboot"},
		{"builtin reboot", " reboot"},
		{"exec -a name reboot", " reboot"},
		{"nohup setsid time -p reboot", " reboot"},
		{"2>/dev/null reboot", " reboot"},
		{"nice 2>/dev/null reboot", " reboot"},
		{"timeout .5 reboot", " reboot"},
		{"timeout infinity reboot", " reboot"},
		{"timeout 1e3 reboot", " reboot"},
		{"timeout +5 reboot", " reboot"},
		{"timeout +.5 reboot", " reboot"},
		{"timeout -s KILL .5s reboot", " reboot"},
		// timeout takes one duration, so the second 5 is the command it runs.
		{"timeout 5 5 reboot", " 5 reboot"},
		{"timeout " + string(rune(0x131)) + "nf reboot", " reboot"},
		{"timeout -- 5 reboot", " reboot"},
		{"timeout -s KILL -- 5 reboot", " reboot"},
		{"timeout -- 5 echo reboot", " echo reboot"},
		// timeout -- without a duration treats the next word as the command.
		{"timeout -- echo reboot", " echo reboot"},
		{"ls; nice reboot", "ls;  reboot"},
		{"echo $(nice reboot)", "echo $( reboot)"},
		// Command starts may arrive out of order (e.g., if bodies).
		{"if nice true; nice reboot; then true; fi", "if  true;  reboot; then true; fi"},
		{"if nice true; then nice true; fi; nice reboot", "if  true; then  true; fi;  reboot"},
		// Non-executing chains and non-wrappers remain unchanged.
		{"nice -n echo reboot", "nice -n echo reboot"},
		{"sudo -C x reboot", "sudo -C x reboot"},
		{"command -v reboot", "command -v reboot"},
		{"command -pv reboot", "command -pv reboot"},
		{"ionice -p 1 reboot", "ionice -p 1 reboot"},
		{"sudo -nl su -c reboot", "sudo -nl su -c reboot"},
		{"sudo -l su -c reboot", "sudo -l su -c reboot"},
		{"screen -ls reboot", "screen -ls reboot"},
		{"screen -dls reboot", "screen -dls reboot"},
		{"screen -r name", "screen -r name"},
		{"env -S 'echo' reboot", "env -S 'echo' reboot"},
		{"busybox --help reboot", "busybox --help reboot"},
		{"busybox --install", "busybox --install"},
		{"nice", "nice"},
		{"nice -n", "nice -n"},
		{"X=1", "X=1"},
		{"ls -la", "ls -la"},
		{"/home/user/nice-tool reboot-helper", "/home/user/nice-tool reboot-helper"},
	}
	for _, c := range cases {
		if got := (Lexer{}).StripWrappers(c.text); got != c.want {
			t.Errorf("StripWrappers(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

// Verify su hands its -c, --command or --session-command string to the user's shell however the options are clustered, attached,
// abbreviated or placed after the user, and that values of other options are never read as that string.
func TestSuRunsTheCarriedString(t *testing.T) {
	cases := []struct {
		args []string
		want string
		ok   bool
	}{
		{[]string{"--comm", "reboot"}, "reboot", true},
		{[]string{"--sess=reboot"}, "reboot", true},
		// An option letter su does not know is read both ways, so the string behind it stays in view.
		{[]string{"-\nc", "reboot"}, "reboot", true},
		{[]string{"-c", "reboot"}, "reboot", true},
		{[]string{"root", "-c", "reboot"}, "reboot", true},
		{[]string{"--command", "reboot", "root"}, "reboot", true},
		{[]string{"--command=reboot", "root"}, "reboot", true},
		{[]string{"--session-command", "reboot", "root"}, "reboot", true},
		{[]string{"--session-command=reboot", "root"}, "reboot", true},
		{[]string{"-c", "reboot", "-w", "--command", "root"}, "reboot", true},
		{[]string{"-c", "reboot", "--whitelist-environment", "--command", "root"}, "reboot", true},
		{[]string{"-c", "reboot", "-g", "--command", "root"}, "reboot", true},
		{[]string{"-c", "reboot", "--shell", "--command", "root"}, "reboot", true},
		{[]string{"-c", "reboot", "root"}, "reboot", true},
		{[]string{"-lc", "reboot"}, "reboot", true},
		{[]string{"-creboot"}, "reboot", true},
		{[]string{"-l", "-c", "nice reboot"}, "nice reboot", true},
		{[]string{"-u", "root", "-c", "systemctl poweroff"}, "systemctl poweroff", true},
		{[]string{"-s", "/bin/sh", "-c", "echo hi"}, "echo hi", true},
		{[]string{"--command", "echo reboot", "root"}, "echo reboot", true},
		{[]string{"--session-command=printf reboot", "root"}, "printf reboot", true},
		{[]string{"--command", "echo safe", "--command"}, "echo safe", true},
		{[]string{"--session-command", "echo safe", "-c"}, "echo safe", true},
		{[]string{"-c", ""}, "", true},
		{[]string{"--", "root", "--command", "reboot"}, "", false},
		{[]string{"-wFOO,creboot", "root"}, "", false},
		{[]string{"--whitelist-environment=FOO,creboot", "root"}, "", false},
		{[]string{"-s/bin/sh", "root"}, "", false},
		{[]string{"-u", "deploy", "--", "ls"}, "", false},
		{[]string{"-c"}, "", false},
		{[]string{"--command"}, "", false},
		{nil, "", false},
	}
	for _, c := range cases {
		var codes []string
		for _, run := range Runs("su", c.args) {
			if run.Shell {
				codes = append(codes, run.Code)
			}
		}
		if ok := slices.Contains(codes, c.want); ok != c.ok || !c.ok && len(codes) > 0 {
			t.Errorf("Runs(su %q) hands %q to the shell, want %q (%v)", c.args, codes, c.want, c.ok)
		}
	}
}

func TestLiteralHeredocsFindsBodiesCatAndTeeCopy(t *testing.T) {
	cases := []struct {
		text string
		want [][2]int
	}{
		{"cat <<'EOF'\ntrue; \"reboot\"\nEOF", [][2]int{{12, 27}}},
		{"cat <<'EOF' > notes.md\ntrue; \"reboot\"\nEOF", [][2]int{{23, 38}}},
		{"tee docs.md <<\"EOF\"\nls; \"shutdown\" -h now\nEOF", [][2]int{{20, 42}}},
		{"cat <<'EOF'\nnice reboot\nEOF", [][2]int{{12, 24}}},
		{"cat <<'EOF'\nsu -c reboot\nEOF", [][2]int{{12, 25}}},
		{"cat <<'EOF' \\\n> notes.md\nnice reboot\nEOF", [][2]int{{25, 37}}},
		// Escaped backslash ends the opener line so the next line is body text.
		{"cat <<'EOF' \\\\\nnice reboot\nEOF", [][2]int{{15, 27}}},
		{"cat <<'EOF'\nx\nEOF\ntrue; \"reboot\"", [][2]int{{12, 14}}},
		{"echo x; cat <<'EOF'\nbody\nEOF", [][2]int{{20, 25}}},
		{"/bin/CAT <<-'EOF'\n\tbody\n\tEOF", [][2]int{{18, 24}}},
		// Unclosed heredoc runs to end of text.
		{"cat <<'EOF'\nnice reboot", [][2]int{{12, 23}}},
		// Opener inside an earlier body is passive text.
		{"cat <<'A'\n<<'B'\nA\ncat <<'B'\nb\nB", [][2]int{{10, 16}, {28, 30}}},
		// Exclude bodies that may be executed.
		{"bash <<'EOF'\ntrue; \"reboot\"\nEOF", nil},
		{"cat <<'EOF' | sh\ntrue; \"reboot\"\nEOF", nil},
		{"ssh host <<'EOF'\ntrue; \"reboot\"\nEOF", nil},
		{"cat <<EOF\ntrue; \"reboot\"\nEOF", nil},
		{"cat <<'EOF' \\\n| sh\nnice reboot\nEOF", nil},
		{"cat <<'EOF' \\\n  \\\n| sh\nsu -c reboot\nEOF", nil},
		{"cat <<'EOF' " + strings.Repeat("\\\n", 10) + "| sh\nnice reboot\nEOF", nil},
		{"cat <<'EOF' >f; bash f\nbody\nEOF", nil},
		{"su -c \"cat <<'EOF'\nx\nEOF\nnice reboot\"", nil},
		{"cat <<'EOF' \\", nil},
	}
	for _, c := range cases {
		if got := LiteralHeredocs(c.text); !slices.Equal(got, c.want) {
			t.Errorf("LiteralHeredocs(%q) = %v, want %v", c.text, got, c.want)
		}
	}
	if got, want := blankLiteral("cat <<'EOF'\nnice reboot\nEOF"), "cat <<'EOF'\n           \nEOF"; got != want {
		t.Errorf("blankLiteral = %q, want %q", got, want)
	}
	if got, want := blankLiteral("cat <<'EOF'\na\nb\nEOF\nnice reboot"), "cat <<'EOF'\n \n \nEOF\nnice reboot"; got != want {
		t.Errorf("blankLiteral = %q, want %q", got, want)
	}
	if got := blankLiteral("cat <<EOF\nnice reboot\nEOF"); got != "cat <<EOF\nnice reboot\nEOF" {
		t.Errorf("blankLiteral changed an unquoted heredoc: %q", got)
	}
}

func TestDequoteRmUnquotesWholeOperands(t *testing.T) {
	cases := []struct {
		variant string
		ends    []int
		want    string
	}{
		{`rm -rf "/"`, []int{7}, `rm -rf /`},
		{`rm -rf "/"./*`, []int{7}, `rm -rf /./*`},
		{`rm -rf "/"etc/*`, []int{7}, `rm -rf /etc/*`},
		{`rm -rf "a" 'b'`, []int{7}, `rm -rf a b`},
		{`rm "a"; rm "b"`, []int{3, 11}, `rm a; rm b`},
		// Skip operands already processed by an earlier match.
		{`rm "a" "b"`, []int{3, 7}, `rm a b`},
		// Preserve quoted globs, operators, and whitespace.
		{`rm -rf "$HOME"/"*"`, []int{7}, `rm -rf "$HOME"/"*"`},
		{`rm -rf "/etc;backup"`, []int{7}, `rm -rf "/etc;backup"`},
		{`rm -rf "/etc|x"`, []int{7}, `rm -rf "/etc|x"`},
		{`rm -rf "/etc backup"`, []int{7}, `rm -rf "/etc backup"`},
		{`rm -rf '' x`, []int{7}, `rm -rf '' x`},
		{`rm -rf /`, []int{7}, `rm -rf /`},
		{`rm -rf "/"`, nil, `rm -rf "/"`},
	}
	for _, c := range cases {
		if got := (Lexer{}).dequoteRm(c.variant, c.ends); got != c.want {
			t.Errorf("dequoteRm(%q, %v) = %q, want %q", c.variant, c.ends, got, c.want)
		}
	}
	operands := "rm" + strings.Repeat(` "x"`, maxRmOperands+1)
	want := "rm" + strings.Repeat(" x", maxRmOperands) + ` "x"`
	if got := (Lexer{}).dequoteRm(operands, []int{3}); got != want {
		t.Errorf("dequoteRm read past %d operands: %q", maxRmOperands, got)
	}
}

func TestHardlineVariantsPeelsAndReadsCarriers(t *testing.T) {
	cases := []struct {
		command string
		want    []string
	}{
		{"nice reboot", []string{"nice reboot", " reboot"}},
		{"su -c 'nice reboot'", []string{"su -c 'nice reboot'", "nice reboot", " reboot"}},
		{"sh -c 'sudo reboot'", []string{"sh -c 'sudo reboot'", "sudo reboot", " reboot"}},
		{"env -S 'echo' reboot", []string{"env -S 'echo' reboot", "echo reboot"}},
		// Peel exposes carriers behind earlier wrappers.
		{"xargs su -c 'nice reboot'", []string{"xargs su -c 'nice reboot'", " su -c 'nice reboot'", "nice reboot", " reboot"}},
		// Each rm variant is followed by its unquoted-operand variant.
		{`nice rm -rf "/"`, []string{`nice rm -rf "/"`, `nice rm -rf /`, ` rm -rf "/"`, ` rm -rf /`}},
		// Literal heredoc bodies stay untouched by peel and carriers, whereas unquoted heredoc bodies do not.
		{"cat <<'EOF'\nnice reboot\nEOF", []string{"cat <<'EOF'\nnice reboot\nEOF"}},
		{"cat <<EOF\nnice reboot\nEOF", []string{"cat <<EOF\nnice reboot\nEOF", "cat <<EOF\n reboot\nEOF"}},
		// Nested carrier strings are followed up to 3 levels deep.
		{`su -c "su -c 'su -c \"su -c reboot\"'"`, []string{`su -c "su -c 'su -c \"su -c reboot\"'"`, `su -c 'su -c "su -c reboot"'`,
			`su -c "su -c reboot"`, `su -c reboot`}},
	}
	for _, c := range cases {
		if got := slices.Collect((Lexer{}).HardlineVariants(c.command, writtenRules{}, nil)); !slices.Equal(got, c.want) {
			t.Errorf("HardlineVariants(%q) = %q, want %q", c.command, got, c.want)
		}
	}
}

func TestHardlineVariantsStopsWhenAskedAndPassesCapped(t *testing.T) {
	var got []string
	for variant := range (Lexer{}).HardlineVariants("su -c 'nice reboot'", writtenRules{}, nil) {
		got = append(got, variant)
		if len(got) == 2 {
			break
		}
	}
	if want := []string{"su -c 'nice reboot'", "nice reboot"}; !slices.Equal(got, want) {
		t.Errorf("early-stopped HardlineVariants = %q, want %q", got, want)
	}
	// Both raw and wrapper-stripped payloads are evaluated, so deeper is appended twice.
	var capped []string
	got = slices.Collect((Lexer{}).HardlineVariants("su -c deeper", writtenRules{}, &capped))
	if want := []string{"su -c deeper", "deeper"}; !slices.Equal(got, want) {
		t.Errorf("HardlineVariants = %q, want %q", got, want)
	}
	if want := []string{"deeper", "deeper"}; !slices.Equal(capped, want) {
		t.Errorf("capped = %q, want %q", capped, want)
	}
}

func TestCarrierPayloadsBoundEachCarrierAtItsCommand(t *testing.T) {
	cases := []struct {
		command string
		want    []string
	}{
		{`echo "$(su -c 'reboot')"`, []string{"reboot"}},
		{"su -c reboot root # --command 'echo safe'", []string{"reboot"}},
		{"runuser -c reboot root\nrunuser --command 'echo safe' root", []string{"reboot", "echo safe"}},
		{"sudo env -S reboot", []string{"reboot"}},
		{"/usr/bin/env --split-string='nice reboot'", []string{"nice reboot"}},
		{"sh -c 'reboot'", []string{"reboot"}},
		{"env -S ''", nil},
		{"su -- root --command reboot", nil},
		{"echo su -c reboot", nil},
	}
	for _, c := range cases {
		if got := slices.Collect((Lexer{}).carrierPayloads(c.command, writtenRules{})); !slices.Equal(got, c.want) {
			t.Errorf("carrierPayloads(%q) = %q, want %q", c.command, got, c.want)
		}
	}
}

func TestWrappedTextOnWrapperRunWithoutWords(t *testing.T) {
	cmd := "make -f - <<< $'x:\\n\\treboot'"
	l := New(cmd)
	if got := l.WrappedText(cmd, 0); len(got) != 0 {
		t.Fatalf("WrappedText(%q) = %+v, want empty", cmd, got)
	}
	if got := l.Incomplete(); got != "" {
		t.Fatalf("Incomplete() = %q, want empty", got)
	}
}

func TestPipelineFindsSimpleChainAndStopsAtCompound(t *testing.T) {
	if got := New("a | b | sh").Pipeline("a | b | sh", 8); got != 0 {
		t.Errorf("Pipeline(%q, 8) = %d, want 0", "a | b | sh", got)
	}
	if got := New("sh").Pipeline("sh", 0); got != -1 {
		t.Errorf("Pipeline(%q, 0) = %d, want -1", "sh", got)
	}
	for _, compound := range []string{
		"{ a; b; } | sh",
		"(a; b) | sh",
		"if true; then a; fi | sh",
		"for x in 1; do a; done | sh",
		"case a in a) echo x;; esac | sh",
	} {
		if got := New(compound).Pipeline(compound, strings.Index(compound, "sh")); got != -1 {
			t.Errorf("Pipeline(%q, sh) = %d, want -1", compound, got)
		}
	}
}
