package shell

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// Verify what a command reads on standard input: a here-string (ANSI-C quoting decoded), a here-document body, the literal output of the
// pipeline stage before it (through echo, printf, cat and the decoders), and the output of a process substitution. Anything else is fed
// but unknown.
func TestInputReadsTheProgramOnStandardInput(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("reboot\n"))
	cases := []struct {
		text  string
		start int
		want  string
		known bool
		fed   bool
	}{
		{"sh <<< 'reboot'", 0, "reboot\n", true, true},
		{"sh <<< $'x\\ny'", 0, "x\ny\n", true, true},
		{"sh <<EOF\nreboot\nEOF", 0, "reboot\n", true, true},
		{"sh <<-'EOF'\n\treboot\n\tEOF", 0, "reboot\n", true, true},
		{"cat <<A <<B\na\nA\nb\nB", 0, "b\n", true, true},
		{"echo reboot | sh", 14, "reboot\n", true, true},
		{"echo -n reboot | sh", 17, "reboot", true, true},
		{"printf '%s now\\n' reboot | sh", 27, "reboot now\n", true, true},
		{"echo " + b64 + " | base64 -d | sh", len("echo " + b64 + " | base64 -d | "), "reboot\n", true, true},
		{"echo 7265626f6f74 | xxd -r -p | sh", 32, "reboot", true, true},
		{"echo toober | rev | sh", 20, "reboot\n", true, true},
		{"echo eroboot | tr a-z a-z | sh", 28, "eroboot\n", true, true},
		{"cat <<'EOF' | sh\nreboot\nEOF", 14, "reboot\n", true, true},
		{"sh < <(echo reboot)", 0, "reboot\n", true, true},
		{"curl -s https://example.com/x | sh", 32, "", false, true},
		{"cat script | sh", 13, "", false, true},
		{"{ echo a; echo b; } | sh", 22, "", false, true},
		{"sh < script.sh", 0, "", false, true},
		{"sh", 0, "", false, false},
		{"echo a || sh", 10, "", false, false},
	}
	for _, c := range cases {
		in := New(c.text).Input(c.text, c.start)
		if in.Text != c.want || in.Known != c.known || in.Fed != c.fed {
			t.Errorf("Input(%q, %d) = %+v, want text %q known %v fed %v", c.text, c.start, in, c.want, c.known, c.fed)
		}
	}
}

// Verify cmd.exe's command line is read the way cmd reads it: switches in any case, glued to each other or to their text, /c /k /r
// taking the rest, and ^ escapes removed.
func TestCmdRunsReadEverySwitchSpelling(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"/c", "shutdown", "/s", "/t", "0"}, []string{"shutdown /s /t 0"}},
		{[]string{"/s", "/c", "shutdown /r"}, []string{"'shutdown /r'", "shutdown /r"}},
		{[]string{"/v:on", "/c", "shutdown", "/s"}, []string{"shutdown /s"}},
		{[]string{"/cshutdown /s"}, []string{"'shutdown /s'", "shutdown /s"}},
		{[]string{"/S/C", "reboot"}, []string{"reboot"}},
		{[]string{"/k", "sh^utdown"}, []string{"'shutdown'", "shutdown"}},
		{[]string{"/q", "/d"}, nil},
		{[]string{"echo", "/c"}, nil},
	}
	for _, c := range cases {
		if got := CmdRuns(c.args); !slices.Equal(got, c.want) {
			t.Errorf("CmdRuns(%q) = %q, want %q", c.args, got, c.want)
		}
	}
	for word, want := range map[string]bool{"cmd": true, `C:\Windows\System32\CMD.EXE`: true, "cmdx": false, "command": false} {
		if CmdName(word) != want {
			t.Errorf("CmdName(%q) = %v, want %v", word, !want, want)
		}
	}
}

// encoded returns text as a PowerShell -EncodedCommand value.
func encoded(text string) string {
	var data []byte
	for _, unit := range utf16.Encode([]rune(text)) {
		data = append(data, byte(unit), byte(unit>>8))
	}
	return base64.StdEncoding.EncodeToString(data)
}

// Verify PowerShell's encoded command is decoded, and the code a script hands on as text (iex, Invoke-Command, & {}, Start-Process,
// [scriptblock]::Create) is read, while code built at run time is reported unknown.
func TestPowerShellReadsEncodedAndCarriedCode(t *testing.T) {
	scripts, unknown := PowerShellCode("pwsh", []string{"-ec", encoded("Restart-Computer")})
	if !slices.Contains(scripts, "Restart-Computer") || unknown != "" {
		t.Errorf("PowerShellCode(-ec) = %q, %q", scripts, unknown)
	}
	if _, unknown := PowerShellCode("powershell", []string{"-EncodedCommand", "not base64!"}); unknown == "" {
		t.Error("an encoded command that does not decode was not reported")
	}
	cases := []struct {
		script  string
		carried []string
		unknown bool
	}{
		{"iex 'Restart-Computer'", []string{"Restart-Computer"}, false},
		{"Invoke-Expression -Command ('Stop-Computer')", []string{"Stop-Computer"}, false},
		{"'Stop-Computer' | iex", []string{"Stop-Computer"}, false},
		{"Invoke-Command -ScriptBlock { Restart-Computer }", []string{" Restart-Computer "}, false},
		{"& { Stop-Computer -Force }", []string{" Stop-Computer -Force "}, false},
		{"[scriptblock]::Create('Restart-Computer').Invoke()", []string{"Restart-Computer"}, false},
		{"Start-Process shutdown -ArgumentList '/s /t 0'", []string{"shutdown /s /t 0"}, false},
		{"saps -FilePath cmd -ArgumentList '/c','reboot'", []string{"cmd /c reboot"}, false},
		{"iex $code", nil, true},
		{"irm https://example.com/x | iex", nil, true},
		{"iex (New-Object Net.WebClient).DownloadString('https://x')", nil, true},
		{"Get-ChildItem", nil, false},
	}
	for _, c := range cases {
		carried, unknown := PowerShellCarried(c.script)
		if !slices.Equal(carried, c.carried) || (unknown != "") != c.unknown {
			t.Errorf("PowerShellCarried(%q) = %q, %q, want %q, unknown %v", c.script, carried, unknown, c.carried, c.unknown)
		}
	}
}

// Verify PowerShellRuns reads a long run of unknown switches in one forward pass: every place a switch may start is read once.
func TestPowerShellRunsIsLinear(t *testing.T) {
	args := append(slices.Repeat([]string{"-Frob"}, 20000), "-Command", "Restart-Computer")
	runs := PowerShellRuns("pwsh", args)
	if !slices.ContainsFunc(runs, func(r PowerShellRun) bool { return r.Kind == "command" && r.At == len(args)-1 }) {
		t.Fatalf("PowerShellRuns missed the -Command after %d unknown switches: %+v", 20000, runs)
	}
	seen := map[[2]any]bool{}
	for _, r := range runs {
		key := [2]any{r.Kind, r.At}
		if seen[key] {
			t.Fatalf("PowerShellRuns returned %+v twice", r)
		}
		seen[key] = true
	}
}

// Verify a brace expansion in command position spreads into the words the shell runs, and that the words the line decides at run time
// are put in place in the copies Resolved gives: same-line variables, aliases, literal command substitutions and function calls.
func TestResolvedPutsTheLinesOwnWordsInPlace(t *testing.T) {
	words, ok := (Lexer{}).BraceWords(`{sh,-c,'mkfs.ext4 /dev/sda1'}`)
	if !ok || !slices.Equal(words, []string{"sh", "-c", "mkfs.ext4 /dev/sda1"}) {
		t.Errorf("BraceWords = %q, %v", words, ok)
	}
	if _, ok := (Lexer{}).BraceWords("echo"); ok {
		t.Error("BraceWords spread a word with no brace expansion")
	}
	cases := []struct {
		text string
		want string
	}{
		{"S=sh; $S -c 'mkfs.ext4 /dev/sda1'", "S=sh; sh -c 'mkfs.ext4 /dev/sda1'"},
		{`export S=bash; "$S" -c 'reboot'`, `export S=bash; "bash" -c 'reboot'`},
		{"S=git; ${S} push --force x", "S=git; git push --force x"},
		{"alias x=reboot; x", "alias x=reboot; reboot"},
		{"$(echo mkfs.ext4 /dev/sda1)", "mkfs.ext4 /dev/sda1"},
		{"`printf 'reboot now'`", "reboot now"},
		{"{sh,-c,reboot}", "sh -c reboot"},
		{`f(){ sh -c "$1"; }; f 'shutdown -h now'`, " sh -c 'shutdown -h now'; "},
		{`f(){ "$@"; }; f mkfs.ext4 /dev/sda1`, " mkfs.ext4 /dev/sda1; "},
		{"function g { $1; }; g reboot", " reboot; "},
	}
	for _, c := range cases {
		if got := (Lexer{}).Resolved(c.text); !slices.Contains(got, c.want) {
			t.Errorf("Resolved(%q) = %q, want it to hold %q", c.text, got, c.want)
		}
	}
	if got := (Lexer{}).Resolved("ls -la"); len(got) != 0 {
		t.Errorf("Resolved(ls -la) = %q, want nothing", got)
	}
	variables, _ := (Lexer{}).Assigned("S=sh; export T=x")
	for word, want := range map[string]bool{"$S": false, "${T}": false, "$PYTHON": true, `"$EDITOR"`: true, "${CC:-cc}": true,
		"$(echo x)": false, "$(curl x)": true, "'$X'": false, "plain": false} {
		if got := (Lexer{}).Expands(word, variables); got != want {
			t.Errorf("Expands(%q) = %v, want %v", word, got, want)
		}
	}
}

// codes returns the shell runs of a table entry's reading of line, and whether one runs a program the line does not show.
func codes(line string) ([]string, bool) {
	words := strings.Fields(line)
	if quoted, err := SplitPunct(line, "", false); err == nil {
		words = quoted
	}
	var out []string
	unknown := false
	for _, run := range Runs(words[0], words[1:]) {
		switch {
		case run.Unknown != "":
			unknown = true
		case run.Shell:
			out = append(out, run.Code)
		}
	}
	return out, unknown
}

// Verify the ordinary programs that run a command through an option or their own script language hand it to every floor: tar, rsync,
// git, trap, complete, bind, make, sed, awk and vim, and that a command such a program builds at run time is reported.
func TestOrdinaryProgramsHandTheirCommandsOn(t *testing.T) {
	cases := []struct {
		line    string
		want    []string
		unknown bool
	}{
		{"tar -cf /dev/null --checkpoint=1 '--checkpoint-action=exec=mkfs.ext4 /dev/sda1' /etc", []string{"mkfs.ext4 /dev/sda1"}, false},
		{"tar -xf a.tar --to-command=reboot", []string{"reboot"}, false},
		{"tar -x --to-c reboot -f a.tar", []string{"reboot"}, false},
		{"tar -I 'sh -c reboot' -cf x.tar .", []string{"sh -c reboot"}, false},
		{"tar xIf 'sh -c reboot' a.tar", []string{"sh -c reboot"}, false},
		{"tar -cf a.tar --checkpoint=10 dir", nil, false},
		{"rsync -e 'sh -c reboot' a b:", []string{"sh -c reboot"}, false},
		{"rsync -avze 'sh -c reboot' a b:", []string{"sh -c reboot"}, false},
		{"git -c core.sshCommand=reboot fetch", []string{"reboot"}, false},
		{"git -c alias.x=!reboot x", []string{"reboot"}, false},
		{"git -c alias.x=!reboot status", nil, false},
		{"git -c credential.helper=!reboot push", []string{"reboot"}, false},
		{"git -c core.fsmonitor=true status", nil, false},
		{"git config core.pager reboot", []string{"reboot"}, false},
		{"git commit -m 'reboot the box'", nil, false},
		{"trap reboot EXIT", []string{"reboot"}, false},
		{"trap -- 'rm -f $tmp' EXIT", []string{"rm -f $tmp"}, false},
		{"trap - EXIT", nil, false},
		{"complete -C reboot x", []string{"reboot"}, false},
		{`bind -x '"\C-x":reboot'`, []string{"reboot"}, false},
		{"make --eval='x:;reboot' x", []string{"reboot"}, false},
		{"sed -n '1e reboot' f", []string{"reboot"}, false},
		{"sed 'e' f", nil, true},
		{"sed 's/.*/reboot/e' f", []string{"reboot"}, false},
		{"sed --sandbox '1e reboot' f", nil, false},
		{"sed -i 's/a/b/' f", nil, false},
		{`awk 'BEGIN{system("reboot")}'`, []string{"reboot"}, false},
		{`awk '{print | "sh"}' f`, []string{"sh"}, false},
		{`awk 'BEGIN{"reboot" | getline}'`, []string{"reboot"}, false},
		{`awk '{system($0)}' f`, nil, true},
		{`awk '/a|b/{print $1}' f`, nil, false},
		{"vim -c '!reboot' -c q", []string{"reboot"}, false},
		{"nvim +'silent !reboot' f", []string{"reboot"}, false},
		{"vim -c 'wq!' f", nil, false},
		{"bindkey -s '^x' 'reboot\\n'", []string{"reboot\n"}, false},
	}
	for _, c := range cases {
		got, unknown := codes(c.line)
		if !slices.Equal(got, c.want) || unknown != c.unknown {
			t.Errorf("Runs(%q) codes %q, unknown %v, want %q, %v", c.line, got, unknown, c.want, c.unknown)
		}
	}
}

// Verify the commands inline interpreter code runs through its language's process calls are read, and a call whose command is built at
// run time is reported.
func TestCodeCommandsReadProcessCalls(t *testing.T) {
	cases := []struct {
		family, code string
		want         []string
		unknown      bool
	}{
		{"python", `import os; os.system("mkfs.ext4 /dev/sda1")`, []string{"mkfs.ext4 /dev/sda1"}, false},
		{"python", `import subprocess; subprocess.run(["shutdown", "-h", "now"])`, []string{"shutdown", "shutdown -h now"}, false},
		{"python", `os.popen('reboot').read()`, []string{"reboot"}, false},
		{"python", `import os; os.system(cmd)`, nil, true},
		{"python", `print("the system is fine")`, nil, false},
		{"perl", `system "reboot"`, []string{"reboot"}, false},
		{"perl", "print `reboot`", []string{"reboot"}, false},
		{"ruby", `exec("shutdown -h now")`, []string{"shutdown -h now"}, false},
		{"ruby", `%x(reboot)`, []string{"reboot"}, false},
		{"node", `require("child_process").execSync("reboot")`, []string{"reboot"}, false},
		{"node", "const m = /x/.exec(s)", nil, false},
		{"php", `shell_exec('reboot');`, []string{"reboot"}, false},
		{"php", `system($argv[1]);`, nil, true},
	}
	for _, c := range cases {
		got, unknown := CodeCommands(c.family, c.code)
		if !slices.Equal(got, c.want) || (unknown != "") != c.unknown {
			t.Errorf("CodeCommands(%s, %q) = %q, %q, want %q, unknown %v", c.family, c.code, got, unknown, c.want, c.unknown)
		}
	}
}

// Verify find fills {} with the starting point only when the tests before its action can match it, and reads -delete as rm -rf of the
// same path.
func TestFindFillsOnlyAStartingPointItCanMatch(t *testing.T) {
	cases := []struct {
		line string
		want []string
	}{
		{"find / -exec rm -rf {} +", []string{"rm -rf /"}},
		{"find /etc -delete", []string{"rm -rf -- /etc"}},
		{"find /etc -name '*.bak' -delete", []string{"rm -rf -- /etc/" + FindPlaceholder}},
		{"find ~ -name .DS_Store -exec rm {} ;", []string{"rm '~/" + FindPlaceholder + "'"}},
		{"find / -name core -exec rm -f {} ;", []string{"rm -f /" + FindPlaceholder}},
		{"find /etc -mindepth 1 -exec rm {} +", []string{"rm /etc/" + FindPlaceholder}},
		{"find /etc -name etc -exec rm -r {} +", []string{"rm -r /etc"}},
		{"find /x -name a -o -exec rm {} +", []string{"rm /x"}},
		{"find /x ! -name a -exec rm {} +", []string{"rm /x"}},
	}
	for _, c := range cases {
		words, err := SplitPunct(c.line, "", false)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, run := range Runs("find", words[1:]) {
			if run.Shell {
				got = append(got, run.Code)
			} else {
				got = append(got, Join(run.Argv(words[1:])...))
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("Runs(%q) = %q, want %q", c.line, got, c.want)
		}
	}
}

// Verify container runs carry their bind mounts, ssh runs their destination, and the ssh settings that run a command here are read.
func TestRemoteRunsKeepWhereTheyReach(t *testing.T) {
	runs := Runs("docker", []string{"run", "--rm", "-v", "/home/u/.icebath:/d", "--mount", "type=bind,src=/srv,dst=/s", "alpine", "rm", "-rf", "/d"})
	if !slices.ContainsFunc(runs, func(r Run) bool {
		return r.Remote && slices.Equal(r.Mounts, []Mount{{From: "/home/u/.icebath", To: "/d"}, {From: "/srv", To: "/s"}})
	}) {
		t.Errorf("docker run mounts = %+v", runs)
	}
	runs = Runs("ssh", []string{"-p", "22", "localhost", "rm", "-rf", "/x"})
	if !slices.ContainsFunc(runs, func(r Run) bool { return r.Remote && r.Host == "localhost" && r.Code == "rm -rf /x" }) {
		t.Errorf("ssh runs = %+v", runs)
	}
	got, _ := codes("ssh -o KnownHostsCommand=reboot h true")
	if !slices.Contains(got, "reboot") {
		t.Errorf("ssh -o KnownHostsCommand codes = %q", got)
	}
	got, _ = codes("scp -S reboot a b:")
	if !slices.Contains(got, "reboot") {
		t.Errorf("scp -S codes = %q", got)
	}
}

// Verify the wrapper reader past six unknown options still reads where the command may start, and that one wrapper reading returning a
// run per word dedupes in linear time and charges the budget.
func TestWrapperReadingsStayBoundedAndComplete(t *testing.T) {
	podman := strings.Fields("run --tz UTC --umask 022 --variant v8 --secret s --timeout 60 --personality LINUX --pidfile /tmp/p " +
		"--preserve-fds 0 alpine git push --force x")
	if starts := slices.Collect(func(yield func(string) bool) {
		for _, run := range Runs("podman", podman) {
			if !run.Shell && run.At < len(podman) && !yield(podman[run.At]) {
				return
			}
		}
	}); !slices.Contains(starts, "git") {
		t.Errorf("podman run past eight unknown options starts %q, want git among them", starts)
	}
	words := append([]string{"exec", "pod"}, slices.Repeat([]string{"w"}, 40000)...)
	runs := Runs("kubectl", words)
	if len(runs) != 40000 {
		t.Fatalf("kubectl exec without -- read %d runs, want %d", len(runs), 40000)
	}
	nested := "true"
	for range 6 {
		nested = "if -Z " + Join("true", nested)
	}
	words, err := SplitPunct("tmux "+nested, "", false)
	if err != nil {
		t.Fatal(err)
	}
	runs = Runs("tmux", words[1:])
	if len(runs) == 0 {
		t.Fatal("tmux if-shell nesting read nothing")
	}
	// parallel joins the words after its options into one command per reading, and past six unknown options every word may start it:
	// each of those readings is charged for the words it joins, so the line runs out of budget instead of costing quadratic time.
	line := "parallel " + strings.Repeat("-Z ", 42000) + "x"
	l := New(line)
	budget := l.b.left
	err = l.Run(func() { l.Runs("parallel", strings.Fields(line)[1:]) })
	if err != ErrSpent || l.b.left >= 0 || budget-l.b.left > budget+len(line) {
		t.Fatalf("reading parallel's 42000 unknown options gave %v after %d of %d units", err, budget-l.b.left, budget)
	}
}

// Verify sed and awk runs classify unknown commands and FeedCommands correctly (X431 items 1 & 2).
func TestSedAndAwkUnknownAndFeedRuns(t *testing.T) {
	sedUnknownOnly := [][]string{
		{"-n", "e", "x"},
		{"-e", "e", "-e", "p"},
		{"-e", "e", "-f", "s.sed"},
		{"e", "--", "f"},
		{"--frob", "e"},
	}
	for _, args := range sedUnknownOnly {
		runs := Runs("sed", args)
		if !slices.ContainsFunc(runs, func(r Run) bool { return r.Unknown != "" && r.Feed == "" }) {
			t.Errorf("Runs(sed, %q) = %+v, want Unknown != \"\" with Feed == \"\"", args, runs)
		}
	}
	sedFed := [][]string{
		{"e"},
		{"-n", "e"},
		{"-ne", "e"},
		{"--expression=e"},
	}
	for _, args := range sedFed {
		runs := Runs("sed", args)
		if !slices.ContainsFunc(runs, func(r Run) bool { return r.Unknown != "" && r.Feed == FeedCommands }) {
			t.Errorf("Runs(sed, %q) = %+v, want Unknown != \"\" with Feed == FeedCommands", args, runs)
		}
	}

	if runs := Runs("awk", []string{"{system($0)}"}); !slices.ContainsFunc(runs, func(r Run) bool { return r.Feed == FeedCommands }) {
		t.Errorf("Runs(awk, {system($0)}) = %+v, want Feed == FeedCommands", runs)
	}
	for _, args := range [][]string{{"{system($0)}", "f"}, {"-F:", "{system($0)}"}} {
		runs := Runs("awk", args)
		if !slices.ContainsFunc(runs, func(r Run) bool { return r.Unknown != "" && r.Feed == "" }) {
			t.Errorf("Runs(awk, %q) = %+v, want Unknown != \"\" with Feed == \"\"", args, runs)
		}
	}

	for _, script := range []string{"e", "1e", "e\ne"} {
		if _, _, fed := sedCommands(script); !fed {
			t.Errorf("sedCommands(%q) fed = false, want true", script)
		}
	}
	for _, script := range []string{"e;p", "s/a/b/;e", "e ls"} {
		if _, _, fed := sedCommands(script); fed {
			t.Errorf("sedCommands(%q) fed = true, want false", script)
		}
	}
	if _, _, fed := awkCommands("{system($0)}"); !fed {
		t.Error("awkCommands({system($0)}) fed = false, want true")
	}
	if _, _, fed := awkCommands("{print; system($0)}"); fed {
		t.Error("awkCommands({print; system($0)}) fed = true, want false")
	}
}

// Verify ExCommands, ExScript, and KeyCommands extract shell commands and flag dynamic/unknown editor actions (X431 items 3, 4, 5).
func TestExCommandsAndScriptAndKeys(t *testing.T) {
	exCases := []struct {
		text    string
		want    []string
		unknown bool
	}{
		{"!reboot", []string{"reboot"}, false},
		{"silent !reboot", []string{"reboot"}, false},
		{"%!sort", []string{"sort"}, false},
		{"w !tee x", []string{"tee x"}, false},
		{"r!date", []string{"date"}, false},
		{"w! out.txt", nil, false},
		{"wq!", nil, false},
		{"set nu", nil, false},
		{"%s/a/b/g | w", nil, false},
		{"g/^$/d", nil, false},
		{"normal ggdG", nil, false},
		{"e +10 f", nil, false},
		{"e +!reboot f", []string{"reboot"}, false},
		{`call system("reboot")`, []string{"reboot"}, false},
		{"let x = system(c)", nil, true},
		{"call Fn()", nil, true},
		{"PlugInstall", nil, true},
		{"terminal", nil, true},
		{"shell", nil, true},
		{"normal :!reboot", []string{"reboot"}, true},
		{"set foldexpr=F()", nil, true},
		{"autocmd BufRead * !reboot", []string{"reboot"}, true},
		{"@a", nil, true},
		{`exe "!" . c`, nil, true},
		{"put =system(c)", nil, true},
		{`s!a!\=system(c)!`, nil, true},
		{`exe "!reboot"`, []string{"reboot"}, false},
		{"set makeprg=reboot", []string{"reboot"}, true},
		{`py3 vim.command("!reboot")`, []string{`python3 -c 'vim.command("!reboot")'`}, true},
		{"make all", []string{"make all"}, false},
		{"grep x *", []string{"grep -n x *"}, false},
		{"e `reboot`", []string{"reboot"}, false},
	}
	for _, c := range exCases {
		got, unknown := ExCommands(c.text)
		if !slices.Equal(got, c.want) || (unknown != "") != c.unknown {
			t.Errorf("ExCommands(%q) = (%q, %q), want (%q, unknown=%v)", c.text, got, unknown, c.want, c.unknown)
		}
	}

	if cmds, _ := ExCommands(`py3 import os; os.system("reboot")`); len(cmds) != 1 || !strings.HasPrefix(cmds[0], "python3 -c ") {
		t.Errorf("ExCommands(py3) = %q, want one command starting with \"python3 -c \"", cmds)
	}
	if cmds, _ := ExCommands(`lua os.execute("reboot")`); len(cmds) != 1 || !strings.HasPrefix(cmds[0], "lua -e ") {
		t.Errorf("ExCommands(lua) = %q, want one command starting with \"lua -e \"", cmds)
	}

	// ExScript skips text entered into append/insert blocks while ExCommands checks every line.
	appendScript := "/x/a\n!not a command\n.\n!reboot\n"
	if cmds, unknown := ExScript(appendScript); unknown != "" || !slices.Equal(cmds, []string{"reboot"}) {
		t.Errorf("ExScript(append) = (%q, %q), want [\"reboot\"]", cmds, unknown)
	}
	if cmds, _ := ExCommands(appendScript); len(cmds) != 2 {
		t.Errorf("ExCommands(append) = %q, want 2 commands", cmds)
	}
	if cmds, unknown := ExScript("python3 << EOF\nimport os\nos.system('reboot')\nEOF\n"); unknown != "" || len(cmds) != 1 || !strings.HasPrefix(cmds[0], "python3 -c ") {
		t.Errorf("ExScript(python3 heredoc) = (%q, %q), want one python3 -c command", cmds, unknown)
	}

	if cmds, unknown := KeyCommands(":!reboot\n"); unknown != "" || !slices.Equal(cmds, []string{"reboot"}) {
		t.Errorf("KeyCommands(:!reboot) = (%q, %q), want [\"reboot\"]", cmds, unknown)
	}
	for _, benign := range []string{":%s/a/b/\n:wq\n", "ddZZ"} {
		if cmds, unknown := KeyCommands(benign); len(cmds) != 0 || unknown != "" {
			t.Errorf("KeyCommands(%q) = (%q, %q), want none", benign, cmds, unknown)
		}
	}
	for _, unk := range []string{"!!reboot\n", "K", "@q", "Q", "gx", "i\x12=system('x')\n"} {
		if _, unknown := KeyCommands(unk); unknown == "" {
			t.Errorf("KeyCommands(%q) returned empty unknown, want non-empty", unk)
		}
	}
}

// Verify vim/ex/nvim Runs feeds, WrapperName aliases, CommandWords, WrapperEnd, and Lua CodeCommands (X431 items 6, 7, 8).
func TestVimFeedsAndWrappersAndLua(t *testing.T) {
	if runs := Runs("vim", []string{"f"}); len(runs) != 1 || runs[0].Feed != FeedKeys || runs[0].At != 1 || runs[0].End != 1 || runs[0].Unknown != "" || runs[0].Shell {
		t.Errorf("Runs(vim, [f]) = %+v", runs)
	}
	if runs := Runs("vim", []string{"-", "f"}); len(runs) != 0 {
		t.Errorf("Runs(vim, [- f]) = %+v, want none", runs)
	}
	if runs := Runs("vim", []string{"-es"}); len(runs) != 1 || runs[0].Feed != FeedEx {
		t.Errorf("Runs(vim, [-es]) = %+v, want FeedEx only", runs)
	}
	if runs := Runs("ex", []string{"-s", "f"}); len(runs) != 1 || runs[0].Feed != FeedEx {
		t.Errorf("Runs(ex, [-s f]) = %+v, want FeedEx", runs)
	}
	if runs := Runs("ex", []string{"-v"}); len(runs) != 1 || runs[0].Feed != FeedKeys {
		t.Errorf("Runs(ex, [-v]) = %+v, want FeedKeys", runs)
	}
	if runs := Runs("nvim", []string{"f"}); len(runs) != 0 {
		t.Errorf("Runs(nvim, [f]) = %+v, want none", runs)
	}
	if runs := Runs("nvim", []string{"-s", "-"}); len(runs) != 1 || runs[0].Feed != FeedKeys {
		t.Errorf("Runs(nvim, [-s -]) = %+v, want FeedKeys", runs)
	}
	if runs := Runs("nvim", []string{"-es"}); len(runs) != 1 || runs[0].Feed != FeedEx {
		t.Errorf("Runs(nvim, [-es]) = %+v, want FeedEx", runs)
	}
	for _, args := range [][]string{{"-d", "-c", "!reboot", "a", "b"}, {"-o", "-c", "!reboot"}} {
		if runs := Runs("vim", args); !slices.ContainsFunc(runs, func(r Run) bool { return r.Code == "reboot" }) {
			t.Errorf("Runs(vim, %q) = %+v, want Code reboot", args, runs)
		}
	}
	for _, c := range []struct {
		name string
		args []string
	}{
		{"vim", []string{"-u", "-c", "!reboot"}},
		{"vim", []string{"--", "-c", "!reboot"}},
		{"nvim", []string{"-l", "s.lua", "-c", "!reboot"}},
	} {
		if runs := Runs(c.name, c.args); slices.ContainsFunc(runs, func(r Run) bool { return r.Code == "reboot" }) {
			t.Errorf("Runs(%s, %q) = %+v, should not hold Code reboot", c.name, c.args, runs)
		}
	}

	for name, want := range map[string]string{
		"gvim": "vim", "vimdiff": "vim", "view": "vim", "rvim": "vim", "nvi": "vim",
		"nex": "ex", "nview": "nvim",
	} {
		if got, ok := WrapperName(name); !ok || got != want {
			t.Errorf("WrapperName(%q) = (%q, %v), want (%q, true)", name, got, ok, want)
		}
	}

	var cw []string
	for ws := range New("make reboot -f -").CommandWords("make reboot -f -") {
		cw = append(cw, ws.Word)
	}
	if !slices.Equal(cw, []string{"make"}) {
		t.Errorf("CommandWords(\"make reboot -f -\") = %q, want [\"make\"]", cw)
	}
	text := "X=1 vim -c '!reboot'"
	end := New(text).WrapperEnd(text, 0, nil)
	if !strings.HasPrefix(text[end:], "vim") {
		t.Errorf("WrapperEnd(%q) = %d (%q), want start of vim", text, end, text[end:])
	}

	for _, code := range []string{`os.execute("reboot")`, `io.popen("reboot")`} {
		if cmds, unknown := CodeCommands("lua", code); unknown != "" || !slices.Equal(cmds, []string{"reboot"}) {
			t.Errorf("CodeCommands(lua, %q) = (%q, %q), want [\"reboot\"]", code, cmds, unknown)
		}
	}
	if _, unknown := CodeCommands("lua", `os.execute(c)`); unknown == "" {
		t.Error("CodeCommands(lua, os.execute(c)) returned empty unknown, want non-empty")
	}
}

// Verify package runners and environment wrappers extract their inner commands cleanly (X432 items 1 & 6).
func TestPackageRunnersRunTheCommandAfterThem(t *testing.T) {
	argvLines := []string{
		"npx -y sh -c X",
		"npx -p pkg-a -- sh -c X",
		"pnpx sh -c X",
		"bunx --bun sh -c X",
		"uvx --from pkg-a sh -c X",
		"npm exec -- sh -c X",
		"npm x --yes -- sh -c X",
		"pnpm dlx sh -c X",
		"pnpm --filter pkg-a exec sh -c X",
		"pnpm sh -c X",
		"yarn dlx -p pkg-a sh -c X",
		"yarn exec sh -c X",
		"yarn workspace pkg-a exec sh -c X",
		"bun x sh -c X",
		"bun run sh -c X",
		"pipx run --spec pkg-a sh -c X",
		"uv run --with pkg-a sh -c X",
		"uv tool run sh -c X",
		"poetry run sh -c X",
		"hatch run sh -c X",
		"pdm run sh -c X",
		"rye run sh -c X",
		"conda run -n env-a sh -c X",
		"mamba run -p /opt/env-a sh -c X",
		"micromamba run sh -c X",
		"nix develop -c sh -c X",
		"nix shell nixpkgs#pkg-a --command sh -c X",
		"devbox run sh -c X",
		"mise exec tool-a@1 -- sh -c X",
		"mise x -- sh -c X",
		"asdf exec sh -c X",
		"direnv exec . sh -c X",
		"bundle exec sh -c X",
		"pixi exec sh -c X",
		"pyenv exec sh -c X",
		"rustup run nightly sh -c X",
		"volta run --node 20 sh -c X",
		"fnm exec --using 20 sh -c X",
		"dotenvx run -f .env -- sh -c X",
		"dotenv -e .env -- sh -c X",
		"dotenv run -- sh -c X",
		"cross-env A=1 sh -c X",
		"doppler run -- sh -c X",
		"op run --env-file .env -- sh -c X",
		"aws-vault exec profile-a -- sh -c X",
		"setarch x86_64 -R sh -c X",
		"linux32 sh -c X",
		"tini -- sh -c X",
		"dumb-init sh -c X",
		"torify sh -c X",
		"systemd-inhibit --what=idle sh -c X",
		"entr sh -c X",
	}
	wantArgv := []string{"sh", "-c", "X"}
	for _, line := range argvLines {
		words := strings.Fields(line)
		runs := Runs(words[0], words[1:])
		if !slices.ContainsFunc(runs, func(r Run) bool {
			return !r.Guess && !r.Shell && slices.Equal(r.Argv(words[1:]), wantArgv)
		}) {
			t.Errorf("Runs(%q) = %+v, want non-guess argv %q", line, runs, wantArgv)
		}
	}

	codeCases := []struct {
		line  string
		codes []string
		argv  []string
	}{
		{"npx -c X", []string{"X"}, nil},
		{"npm exec -c X", []string{"X"}, nil},
		{"npm exec sh -- -c X", []string{"sh -c X"}, nil},
		{"npm explore pkg-a -- X Y", []string{"X Y"}, nil},
		{"pnpm -c exec X Y", []string{"X Y"}, nil},
		{"bun exec X", []string{"X"}, nil},
		{"nix-shell -p pkg-a --run X", []string{"X"}, nil},
		{"nix run nixpkgs#bash -- -c X", []string{"bash -c X"}, nil},
		{"hatch run test:sh -c X", []string{"sh -c X"}, nil},
		{"uv run script.py a", []string{"python script.py a"}, nil},
		{"uv run -m mod-a a", []string{"python -m mod-a a"}, nil},
		{"pipx run --path tool.py", []string{"python tool.py"}, nil},
		{"mise x -c X", []string{"X"}, nil},
		{"entr -s X", []string{"X"}, nil},
		{"hyperfine X Y", []string{"X", "Y"}, nil},
		{"concurrently npm:build X", []string{"npm run build", "X"}, nil},
		{"nodemon -x X app.js", []string{"X"}, nil},
		{"devbox run X Y", []string{"X Y"}, []string{"X", "Y"}},
		{"watchexec -e go -- X Y", []string{"X Y"}, []string{"X", "Y"}},
		{"npx --script-shell /tmp/tool-a -c X", []string{"X", "/tmp/tool-a -c X"}, nil},
		{"npm config set script-shell /tmp/tool-a", []string{"/tmp/tool-a"}, nil},
	}
	for _, c := range codeCases {
		words := strings.Fields(c.line)
		runs := Runs(words[0], words[1:])
		for _, wantCode := range c.codes {
			if !slices.ContainsFunc(runs, func(r Run) bool { return !r.Guess && r.Shell && r.Code == wantCode }) {
				t.Errorf("Runs(%q) = %+v, want non-guess Shell Code %q", c.line, runs, wantCode)
			}
		}
		if c.argv != nil && !slices.ContainsFunc(runs, func(r Run) bool {
			return !r.Guess && !r.Shell && slices.Equal(r.Argv(words[1:]), c.argv)
		}) {
			t.Errorf("Runs(%q) = %+v, want non-guess argv %q", c.line, runs, c.argv)
		}
	}

	noRunLines := []string{
		"npm run build", "npm install pkg-a", "npm test", "pnpm i", "pnpm install pkg-a",
		"yarn build", "yarn add pkg-a", "bun install", "uv pip install pkg-a", "uv sync",
		"poetry add pkg-a", "conda install pkg-a", "nix build .#pkg-a", "mise install",
		"asdf install", "bundle install", "rustup update", "npx --help", "uv run --help",
	}
	for _, line := range noRunLines {
		words := strings.Fields(line)
		if runs := Runs(words[0], words[1:]); len(runs) != 0 {
			t.Errorf("Runs(%q) = %+v, want none", line, runs)
		}
	}

	// Unknown option keeps both candidate starts as Guess runs.
	unkWords := strings.Fields("uv run --not-an-option value sh -c X")
	unkRuns := Runs(unkWords[0], unkWords[1:])
	for _, start := range []string{"value", "sh"} {
		if !slices.ContainsFunc(unkRuns, func(r Run) bool {
			argv := r.Argv(unkWords[1:])
			return r.Guess && !r.Shell && len(argv) > 0 && argv[0] == start
		}) {
			t.Errorf("Runs(uv unknown option) = %+v, want Guess run starting at %q", unkRuns, start)
		}
	}

	// Verify Optioned, Prefix, and Ordinary classifiers (X432 item 6).
	if !Optioned("cross-env") {
		t.Error("Optioned(cross-env) = false, want true")
	}
	for _, name := range []string{"cross-env", "uvx", "bunx"} {
		if !Prefix(name) {
			t.Errorf("Prefix(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"npm", "pnpm", "yarn", "bun", "uv", "pipx", "poetry", "conda", "nix"} {
		if !Ordinary(name) {
			t.Errorf("Ordinary(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"npx", "uvx", "bunx"} {
		if Ordinary(name) {
			t.Errorf("Ordinary(%q) = true, want false", name)
		}
	}
}
