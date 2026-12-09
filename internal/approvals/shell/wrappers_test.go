package shell

import (
	"iter"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Rules that read a command as it is written: the command itself as its one variant, the string of a leading sh -c or bash -c as its
// payload, and the end of each rm and its flags. A command spelled deeper goes to capped when it is read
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

func (writtenRules) RmOperands(variant string) []int {
	var ends []int
	for _, m := range writtenRm.FindAllStringIndex(variant, -1) {
		ends = append(ends, m[1])
	}
	return ends
}

func TestShortBundleWalksGetopt(t *testing.T) {
	cases := []struct {
		wrapper, word      string
		flags, owner, rest string
	}{
		{"xargs", "-IfooI", "", "-I", "fooI"},
		{"sudo", "-ul", "", "-u", "l"},
		{"sudo", "-nl", "nl", "", ""},
		{"env", "-viS/bin/sh", "vi", "-S", "/bin/sh"},
		{"env", "-uS", "", "-u", "S"},
		{"env", "-iv", "iv", "", ""},
		{"nice", "-n5", "", "-n", "5"},
		{"screen", "-dmS", "dm", "-S", ""},
		{"timeout", "-", "", "", ""},
		{"unknown", "-abc", "abc", "", ""},
	}
	for _, c := range cases {
		flags, owner, rest := ShortBundle(c.wrapper, c.word)
		if flags != c.flags || owner != c.owner || rest != c.rest {
			t.Errorf("ShortBundle(%q, %q) = %q, %q, %q, want %q, %q, %q", c.wrapper, c.word, flags, owner, rest, c.flags, c.owner, c.rest)
		}
	}
}

func TestLongOptionCompletesSudoAbbreviations(t *testing.T) {
	cases := []struct{ wrapper, word, want string }{
		{"sudo", "--chd=x", "--chdir=x"},
		{"sudo", "--us", "--user"},
		{"sudo", "--non", "--non-interactive"},
		{"sudo", "--user", "--user"},
		{"sudo", "--user=root", "--user=root"},
		// A prefix naming several options, and -- itself, stay as written
		{"sudo", "--l", "--l"},
		{"sudo", "--", "--"},
		{"sudo", "--nothing", "--nothing"},
		{"sudo", "-u", "-u"},
		{"env", "--chd", "--chd"},
	}
	for _, c := range cases {
		if got := LongOption(c.wrapper, c.word); got != c.want {
			t.Errorf("LongOption(%q, %q) = %q, want %q", c.wrapper, c.word, got, c.want)
		}
	}
}

func TestOptionOperandTellsValuesApart(t *testing.T) {
	cases := []struct {
		wrapper, word  string
		takes, numeric bool
	}{
		{"sudo", "-u", true, false},
		{"sudo", "-h", true, false},
		{"sudo", "-H", false, false},
		{"sudo", "-C", true, true},
		{"sudo", "--close-from", true, true},
		{"sudo", "-nu", true, false},
		{"nice", "-n", true, true},
		{"nice", "--adjustment", true, true},
		{"nice", "-10", false, false},
		{"xargs", "-IfooI", false, false},
		{"timeout", "--signal", true, false},
		{"timeout", "--preserve-status", false, false},
		{"ionice", "-c", true, false},
		{"ionice", "-n", true, true},
		{"env", "-i", false, false},
	}
	for _, c := range cases {
		takes, numeric := OptionOperand(c.wrapper, c.word)
		if takes != c.takes || numeric != c.numeric {
			t.Errorf("OptionOperand(%q, %q) = %v, %v, want %v, %v", c.wrapper, c.word, takes, numeric, c.takes, c.numeric)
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
		// A heredoc and a process substitution are no redirection
		{"<<EOF cat", 0, 0},
		{"<(cmd) x", 0, 0},
		{">(tee) x", 0, 0},
		// >>( reads as > before >(, whose target is no word
		{">>(x)", 0, 0},
		// No target: the walk ends before the operator
		{"2>", 0, 0},
		{"x >", 1, 1},
		// A redirection does not reach past a line break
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

func TestQueryAndSplitOptions(t *testing.T) {
	queries := []struct {
		wrapper, word string
		want          bool
	}{
		{"command", "-v", true},
		{"command", "-pv", true},
		{"command", "-p", false},
		{"sudo", "-l", true},
		{"sudo", "-nl", true},
		{"sudo", "-ln", true},
		{"sudo", "-ul", false},
		{"sudo", "-k", false},
		{"sudo", "--list", true},
		{"sudo", "--list=x", true},
		{"ionice", "-p", true},
		{"screen", "-r", true},
		{"screen", "-ls", true},
		{"screen", "-S", false},
		{"nice", "-l", false},
	}
	for _, c := range queries {
		if got := queryOption(c.wrapper, c.word); got != c.want {
			t.Errorf("queryOption(%q, %q) = %v, want %v", c.wrapper, c.word, got, c.want)
		}
	}
	splits := []struct {
		wrapper, word string
		want          bool
	}{
		{"env", "-S", true},
		{"env", "-iS", true},
		{"env", "-Secho", true},
		{"env", "--split-string", true},
		{"env", "--split-string=x", true},
		{"env", "-uS", false},
		{"env", "--split", false},
		{"sudo", "-S", false},
	}
	for _, c := range splits {
		if got := envSplitOption(c.wrapper, c.word); got != c.want {
			t.Errorf("envSplitOption(%q, %q) = %v, want %v", c.wrapper, c.word, got, c.want)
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
		// A query runs nothing: the chain ends where it began
		{"command -v reboot", 0, []int{0}},
		// env -S stays the program: the carrier walk reads its string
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
		{"timeout 5 5 reboot", " reboot"},
		{"timeout " + string(rune(0x131)) + "nf reboot", " reboot"},
		{"timeout -- 5 reboot", " reboot"},
		{"timeout -s KILL -- 5 reboot", " reboot"},
		{"timeout -- 5 echo reboot", " echo reboot"},
		// timeout -- with no duration after it errors on its next word, which is then read as the program
		{"timeout -- echo reboot", " echo reboot"},
		{"ls; nice reboot", "ls;  reboot"},
		{"echo $(nice reboot)", "echo $( reboot)"},
		// Command starts come out of offset order: an if body comes after later commands
		{"if nice true; nice reboot; then true; fi", "if  true;  reboot; then true; fi"},
		{"if nice true; then nice true; fi; nice reboot", "if  true; then  true; fi;  reboot"},
		// Chains that run nothing, and programs that are no wrapper, stay as written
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

func TestSuCommandFindsTheCarriedString(t *testing.T) {
	cases := []struct {
		args []string
		want string
		ok   bool
	}{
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
		{[]string{"-\nc", "reboot"}, "", false},
		{nil, "", false},
	}
	for _, c := range cases {
		if got, ok := suCommand(c.args); got != c.want || ok != c.ok {
			t.Errorf("suCommand(%q) = %q, %v, want %q, %v", c.args, got, ok, c.want, c.ok)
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
		// An escaped backslash ends the opener's line: the next line is body text
		{"cat <<'EOF' \\\\\nnice reboot\nEOF", [][2]int{{15, 27}}},
		{"cat <<'EOF'\nx\nEOF\ntrue; \"reboot\"", [][2]int{{12, 14}}},
		{"echo x; cat <<'EOF'\nbody\nEOF", [][2]int{{20, 25}}},
		{"/bin/CAT <<-'EOF'\n\tbody\n\tEOF", [][2]int{{18, 24}}},
		// A body that never ends runs to the end of the text
		{"cat <<'EOF'\nnice reboot", [][2]int{{12, 23}}},
		// An opener inside an earlier body is text
		{"cat <<'A'\n<<'B'\nA\ncat <<'B'\nb\nB", [][2]int{{10, 16}, {28, 30}}},
		// Bodies something may run stay out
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
		// A word already read is not read again for a later end
		{`rm "a" "b"`, []int{3, 7}, `rm a b`},
		// A quoted glob names a file, and a quoted operator or blank is part of one name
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
		// The peel shows a carrier the raw walk stops before
		{"xargs su -c 'nice reboot'", []string{"xargs su -c 'nice reboot'", " su -c 'nice reboot'", "nice reboot", " reboot"}},
		// Each variant holding rm is followed by its operands unquoted
		{`nice rm -rf "/"`, []string{`nice rm -rf "/"`, `nice rm -rf /`, ` rm -rf "/"`, ` rm -rf /`}},
		// A literal heredoc body is text to the peel and the carriers, an unquoted one is not
		{"cat <<'EOF'\nnice reboot\nEOF", []string{"cat <<'EOF'\nnice reboot\nEOF"}},
		{"cat <<EOF\nnice reboot\nEOF", []string{"cat <<EOF\nnice reboot\nEOF", "cat <<EOF\n reboot\nEOF"}},
		// Carried strings are read three levels deep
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
		t.Errorf("variants read up to a stop = %q, want %q", got, want)
	}
	// The carried string and its peeled form are both asked for, so the rules see deeper twice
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
