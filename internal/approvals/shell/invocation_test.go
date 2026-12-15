package shell

import (
	"slices"
	"strings"
	"testing"
)

// Verify each shell's command line is read the way that shell parses it: the command string under -c, the script operand otherwise,
// and standard input under -s or with no operand, for every grammar a name may follow.
func TestCallsReadEveryShellSpelling(t *testing.T) {
	cases := []struct {
		line    string
		codes   []string
		scripts []string
		stdin   bool
	}{
		// Options between -c and its string, and the end markers - and --.
		{"bash -c -- x", []string{"x"}, nil, false},
		{"bash -c -e x", []string{"x"}, nil, false},
		{"bash -c +e x", []string{"x"}, nil, false},
		{"bash -lc -- x", []string{"x"}, nil, false},
		{"bash -c -x -- x", []string{"x"}, nil, false},
		{"bash -c - x", []string{"x"}, nil, false},
		{"bash -c + x", []string{"x"}, nil, false},
		{"bash +c x", []string{"x"}, nil, false},
		// -o and -O take the next word, one each, wherever they stand in a cluster.
		{"bash -co errexit x", []string{"x"}, nil, false},
		{"bash -oc errexit x", []string{"x"}, nil, false},
		{"bash -cO extglob -- x", []string{"x"}, nil, false},
		{"bash -ooc errexit nounset x", []string{"x"}, nil, false},
		{"bash -c -o errexit x y z", []string{"x"}, nil, false},
		// Long options come first, -name is --name, and --rcfile takes the next word.
		{"bash -rcfile rc -c x", []string{"x"}, nil, false},
		{"bash -rcfile rc script", nil, []string{"script"}, false},
		{"bash --norc --login -c x", []string{"x"}, nil, false},
		{"bash --init-file rc script", nil, []string{"script"}, false},
		{"bash -restricted script", nil, []string{"script"}, false},
		// bash refuses --command and busybox ignores it, so its word is a script; an unknown long option is read as taking a word too.
		{"bash --command x", nil, []string{"x"}, true},
		{"bash --command=x", nil, nil, true},
		// -s reads standard input and its operands are positional parameters.
		{"bash -s script", nil, nil, true},
		{"bash", nil, nil, true},
		{"bash -o errexit", nil, nil, true},
		{"bash -- script a b", nil, []string{"script"}, false},
		{"dash -c -s x", []string{"x"}, nil, false},
		{"dash +s script", nil, []string{"script"}, false},
		{"ash +s script", nil, nil, true},
		{"ash --login -c x", []string{"x"}, nil, false},
		{"dash -ec -- x", []string{"x"}, nil, false},
		// zsh: -o takes the rest of its word, a trailing - ends the options, and b ends them after its word.
		{"zsh -c- x", []string{"x"}, nil, false},
		{"zsh -xc- -e", []string{"-e"}, nil, false},
		{"zsh -c -oerrexit x", []string{"x"}, nil, false},
		{"zsh -xoerrexit script", nil, []string{"script"}, false},
		{"zsh -xo errexit script", nil, []string{"script"}, false},
		{"zsh -gc x", []string{"x"}, nil, false},
		// b ends the options under native letters only, and zsh may switch to sh option letters on its own command line, so both count.
		{"zsh -cb -e x", []string{"-e", "x"}, nil, false},
		{"zsh -b -c x", []string{"x"}, []string{"-c"}, false},
		// zsh honours -o shoptionletters as soon as it reads it, so the -b after it is a flag and no reading runs a script named -c; a
		// switch back to native letters makes the next -b end the options again.
		{"zsh -o shoptionletters -b -c x", []string{"x"}, nil, false},
		{"zsh --sh-option-letters -b -c x", []string{"x"}, nil, false},
		{"zsh -o shoptionletters -b +o shoptionletters -b -c x", nil, []string{"-c"}, false},
		{"zsh -o SH_OPTION_LETTERS -b +o sh_option_letters -b -c x", nil, []string{"-c"}, false},
		{"zsh --no-sh-option-letters -b -c x", nil, []string{"-c"}, false},
		{"zsh --emulate rsh -b -c x", []string{"x"}, []string{"-c"}, false},
		{"zsh -cO x", []string{"x"}, nil, false},
		{"zsh --no-rcs -c x", []string{"x"}, nil, false},
		{"zsh --emulate sh -b -c x", []string{"x"}, []string{"-c"}, false},
		{"zsh -c + -e", []string{"-e"}, nil, false},
		{"zsh +s script", nil, []string{"script"}, false},
		// Korn shells: + clears c, -T (mksh) and -R (ksh93) take a word, and one lone - or + after the options is skipped.
		{"mksh -c -o errexit x", []string{"x"}, nil, false},
		{"mksh -cT tty x", []string{"x"}, nil, false},
		{"mksh +c script", nil, []string{"script"}, false},
		{"mksh -c - x", []string{"x"}, nil, false},
		{"mksh -c ++ x", []string{"x"}, nil, false},
		{"ksh93 -cR db x", []string{"x"}, nil, false},
		{"ksh93 --restricted -c x", []string{"x"}, nil, false},
		// ksh93 -o takes an optional value, so a following option word stays an option, and ++name is one long option.
		{"ksh93 -o -c x", []string{"x"}, nil, false},
		{"ksh93 +o -c x", []string{"x"}, nil, false},
		{"ksh93 -c ++trackall x", []string{"x"}, nil, false},
		{"ksh93 -co -x x", []string{"x"}, nil, false},
		{"ksh93 -o errexit -c x", []string{"x"}, nil, false},
		{"ksh -o -c x", []string{"x"}, []string{"x"}, false},
		// sh and ksh are read by every grammar installed under the name, so each reading's string is kept (yash takes a lone + as its
		// first operand).
		{"sh -c -e x", []string{"x"}, nil, false},
		{"sh -cO extglob x", []string{"x", "extglob"}, nil, false},
		{"sh -c + -e x", []string{"x", "-e", "+"}, nil, false},
		{"ksh -cT tty x", []string{"x", "tty"}, nil, false},
		{"/usr/bin/BASH.exe -c -- x", []string{"x"}, nil, false},
		// Versioned, static and restricted names are read by the shell they install.
		{"zsh-5.9.2 -c x", []string{"x"}, nil, false},
		{"/usr/bin/bash-static -c x", []string{"x"}, nil, false},
		{"rzsh -c x", []string{"x"}, nil, false},
		{"rksh93 -c x", []string{"x"}, nil, false},
		{"osh -c x", []string{"x"}, nil, false},
		{"hush -c x", []string{"x"}, nil, false},
		// yash: -o takes the rest of its word, long names are normalized and abbreviated, no negates, and a lone + is the first operand.
		{"yash --cmdline x", []string{"x"}, nil, false},
		{"yash --cm -- x", []string{"x"}, nil, false},
		{"yash --profile p script", nil, []string{"script"}, false},
		{"yash -oerrexit -c x", []string{"x"}, nil, false},
		{"yash -coerrexit x", []string{"x"}, nil, false},
		{"yash --CMDLINE x", []string{"x"}, nil, false},
		{"yash --cmd-line x", []string{"x"}, nil, false},
		{"yash --Cm x", []string{"x"}, nil, false},
		{"yash -s --no-stdin s", nil, []string{"s"}, false},
		{"yash + s", nil, []string{"+"}, false},
		// fish -c and -C take their string even when it starts with -, may repeat, and -C runs before the script or standard input.
		{"fish -c x", []string{"x"}, nil, false},
		{"fish -c -e", []string{"-e"}, nil, false},
		{"fish --command=x -c y", []string{"x", "y"}, nil, false},
		{"fish --comm x", []string{"x"}, nil, false},
		{"fish -C init script", []string{"init"}, []string{"script"}, false},
		{"fish --init-command=x", []string{"x"}, nil, true},
		{"fish -Cx -c y", []string{"x", "y"}, nil, false},
		{"fish --init x", []string{"x"}, nil, true},
		{"fish -ic x", []string{"x"}, nil, false},
		// csh -c takes the next word at once, and -i, -s and -t read standard input instead of a script.
		{"csh -c x", []string{"x"}, nil, false},
		{"tcsh -fc x -i", []string{"x"}, nil, false},
		{"csh -b script", nil, []string{"script"}, false},
		{"tcsh -i x", nil, nil, true},
		{"tcsh -t x", nil, nil, true},
		// nushell, elvish and xonsh.
		{"nu -c x", []string{"x"}, nil, false},
		{"nu --commands x script", []string{"x"}, nil, false},
		{"nu -e x script", []string{"x"}, []string{"script"}, false},
		{"elvish -c x", []string{"x"}, nil, false},
		{"elvish -norc -c x", []string{"x"}, nil, false},
		{"elvish script", nil, []string{"script"}, false},
		{"xonsh -c x", []string{"x"}, nil, false},
		{"xonsh --no-rc -c x", []string{"x"}, nil, false},
		// sash reads every letter of each word starting with -: c takes the next whole word, f a script, p a word, and - is ignored.
		{"sash -p P -c x", []string{"x"}, nil, false},
		{"sash -cq x", []string{"x"}, nil, false},
		{"sash -- -c x", []string{"x"}, nil, false},
		{"sash -f s", nil, []string{"s"}, false},
		// An option letter the grammar does not know is read both as a flag and as taking the next word.
		{"bash -c -Z x y", []string{"x", "y"}, nil, false},
		{"dash -c -Z x y", []string{"x", "y"}, nil, false},
		{"tcsh -Z -c x", []string{"x"}, []string{"x"}, false},
	}
	for _, c := range cases {
		words := strings.Fields(c.line)
		args := words[1:]
		var codes, scripts []string
		stdin := false
		for _, call := range Calls(words[0], args) {
			if call.Has && !slices.Contains(codes, call.Code) {
				codes = append(codes, call.Code)
			}
			if script, ok := call.Script(args); ok && !slices.Contains(scripts, script) {
				scripts = append(scripts, script)
			}
			stdin = stdin || call.ReadsStdin(args)
		}
		slices.Sort(codes)
		slices.Sort(scripts)
		want, wantScripts := slices.Sorted(slices.Values(c.codes)), slices.Sorted(slices.Values(c.scripts))
		if !slices.Equal(codes, want) || !slices.Equal(scripts, wantScripts) || stdin != c.stdin {
			t.Errorf("Calls(%q) = codes %q, scripts %q, stdin %v, want %q, %q, %v", c.line, codes, scripts, stdin, want, wantScripts, c.stdin)
		}
	}
}

// Verify a program name or path is read by the shell it installs, whatever its folder, case, .exe, -static, version or restricted r.
func TestShellNameReadsEveryInstalledName(t *testing.T) {
	cases := []struct {
		word, want string
		ok         bool
	}{
		{"zsh-5.9.2", "zsh", true}, {"BASH-STATIC.EXE", "bash", true}, {"rksh93", "ksh93", true}, {"/bin/rzsh", "zsh", true},
		{"rksh", "ksh", true}, {"ksh93", "ksh93", true}, {"mksh-static", "mksh", true}, {"bash5.2", "bash", true},
		{`C:\Program Files\Git\bin\sh.exe`, "sh", true}, {"rbash", "rbash", true}, {"fish", "fish", true}, {"tcsh", "tcsh", true},
		{"python3", "python", false}, {"shasum", "shasum", false}, {"rsh", "rsh", false},
	}
	for _, c := range cases {
		if got, ok := ShellName(c.word); got != c.want || ok != c.ok {
			t.Errorf("ShellName(%q) = %q, %v, want %q, %v", c.word, got, ok, c.want, c.ok)
		}
	}
}

// Verify flock carries the -c string that follows its lock file, past flock's own options.
func TestFlockCommandFindsTheCarriedString(t *testing.T) {
	cases := []struct {
		args []string
		want string
		ok   bool
	}{
		{[]string{"/tmp/lock", "-c", "reboot"}, "reboot", true},
		{[]string{"-w", "5", "/tmp/lock", "--command", "reboot"}, "reboot", true},
		{[]string{"-nw", "5", "/tmp/lock", "-c", "reboot"}, "reboot", true},
		{[]string{"--timeout=5", "/tmp/lock", "-c", "reboot"}, "reboot", true},
		{[]string{"--time", "5", "/tmp/lock", "-c", "reboot"}, "reboot", true},
		{[]string{"/tmp/lock", "reboot"}, "", false},
		{[]string{"/tmp/lock", "-c"}, "", false},
	}
	for _, c := range cases {
		got, ok := "", false
		for _, run := range Runs("flock", c.args) {
			if run.Shell {
				got, ok = run.Code, true
			}
		}
		if got != c.want || ok != c.ok {
			t.Errorf("Runs(flock %q) hands %q (%v) to the shell, want %q, %v", c.args, got, ok, c.want, c.ok)
		}
	}
}

// Verify past six unknown options every later word is read as a possible command string once, whatever the number of readings, and that
// reading is charged to the budget so a long line ends in ErrSpent rather than running unbounded.
func TestCallsAddTheFallbackOnce(t *testing.T) {
	args := append(slices.Repeat([]string{"-Z"}, 10000), "x")
	fallback := map[int]int{}
	seen := map[Call]bool{}
	for _, call := range Calls("sh", args) {
		key := call
		key.Guess = false
		if seen[key] {
			t.Fatalf("Calls returned %+v twice", call)
		}
		seen[key] = true
		if call.Command && call.Has && call.Code == args[call.Operand] {
			fallback[call.Operand]++
		}
	}
	for i := range args {
		if fallback[i] != 1 {
			t.Fatalf("word %d is read as a command string %d times, want once", i, fallback[i])
		}
	}
	command := "sh " + strings.Repeat("-Z ", 42000) + "-c x"
	l := New(command)
	if err := l.Run(func() { l.Calls("sh", strings.Fields(command)[1:]) }); err != ErrSpent {
		t.Fatalf("reading %d unknown options gave %v, want ErrSpent", 42000, err)
	}
}
