package shell

import (
	"slices"
	"strings"
	"testing"
)

// Verify ReadCarried reads every statement export -p, declare -f and alias -p print: values in every quoting form, multi-line values,
// attributes, a reference, an array kept opaque, a name without a value and an assignment inside a function body left out, a function with
// its body and an alias; and that it keeps as statements whatever else the shell runs as it restores the state, including a function body
// the shell may end before the reader does.
func TestReadCarriedReadsWhatTheShellRestores(t *testing.T) {
	text := "__icebath_sgen=g1\n" + `declare -x CDPATH="/skills/ops"` + "\n" + `declare -x MULTI="line one` + "\nline two\"\n" +
		`declare -rx QUOTED="a \"b\" \$c \\ d"` + "\n" + `export POSIX='it'\''s'` + "\n" + `declare -x ANSI=$'tab\there'` + "\n" +
		"declare -x UNSET\n" + `declare -ix COUNT="5"` + "\n" + `declare -nx REF="CDPATH"` + "\n" + `declare -ax LIST=([0]="a" [1]="b")` + "\n" +
		"f () \n{ \n    export INSIDE=no;\n    if true; then\n        { echo in; }\n    fi\n}\ndeclare -fx f\n" +
		"alias ll='ls -alF'\nshopt -s expand_aliases\nset +e\nset +u\n"
	c := ReadCarried(text)
	for name, want := range map[string]string{"CDPATH": "/skills/ops", "MULTI": "line one\nline two", "QUOTED": `a "b" $c \ d`,
		"POSIX": "it's", "ANSI": "tab\there", "COUNT": "5", "REF": "/skills/ops"} {
		if got, ok := c.Variables[name]; !ok || got != want {
			t.Errorf("%s is carried as %q (%v), want %q", name, got, ok, want)
		}
	}
	for _, name := range []string{"UNSET", "INSIDE", "LIST"} {
		if value, ok := c.Variables[name]; ok {
			t.Errorf("%s is carried as %q, want no value", name, value)
		}
	}
	if !c.Opaque["LIST"] {
		t.Error("an exported array is not kept opaque")
	}
	if len(c.Functions) != 1 || c.Functions[0].Name != "f" || c.Functions[0].At != -1 || !strings.Contains(c.Functions[0].Body, "echo in") {
		t.Errorf("functions = %+v, want f with its body, defined before the line", c.Functions)
	}
	if c.Aliases["ll"] != "ls -alF" {
		t.Errorf("alias ll is carried as %q", c.Aliases["ll"])
	}
	if c.Statements != "" {
		t.Errorf("what export -p, declare -f and alias -p print left statements %q", c.Statements)
	}
	if ReadCarried("") != nil || ReadCarried(" \n") != nil {
		t.Error("an empty state is read as a state")
	}
	for state, statement := range map[string]string{
		"rm -rf ~\n":                                "rm -rf ~",
		`declare -x X="$(id)"` + "\n":               "id",
		`declare -ix N="a[$(id)]"` + "\n":           "declare -ix",
		"declare -x A=1 >/etc/x\n":                  ">/etc/x",
		"X=1 make\n":                                "make",
		"g () \n{ \n    echo {\n}\nrm -rf ~\n}\n":   "rm -rf ~",
		"h () \n{ \n    true\n    }\nrm -rf ~\n}\n": "rm -rf ~",
	} {
		if c := ReadCarried(state); c == nil || !strings.Contains(c.Statements, statement) {
			t.Errorf("ReadCarried(%q) kept statements %+v, want them to hold %q", state, c, statement)
		}
	}
	if c := ReadCarried(`declare -x X="$HOME/bin"` + "\n"); !c.Opaque["X"] {
		t.Error("a value the shell expands as it restores the state is not kept opaque")
	}
}

// Verify a lexer reads its command as starting in the carried state: a carried value counts as assigned before the line and stays among
// the values when the line assigns the variable too, references resolve to it, an unquoted value splits at a carried IFS, a carried
// function's body is read where it is called, and a variable the reader cannot take apart marks the scan incomplete.
func TestALineStartsInTheCarriedState(t *testing.T) {
	c := ReadCarried(`declare -x X="rm"` + "\n" + `declare -x Y="rmx-rfx/"` + "\n" + `declare -x IFS="x"` + "\n" + `declare -ax A=([0]="rm")` +
		"\n" + "wipe () \n{ \n    mkfs.ext4 \"$1\"\n}\n")
	l := NewIn("X=ls; $X -rf /", c)
	if variables, _ := l.Assigned("X=ls; $X -rf /"); !slices.Equal(variables["X"], []string{"rm", "ls"}) {
		t.Errorf("X may hold %q, want the carried rm and the line's ls", variables["X"])
	}
	for text, want := range map[string]string{"$X -rf /": "rm -rf /", "$Y": "rm -rf /", "wipe /dev/sda1": "mkfs.ext4 /dev/sda1",
		"${X:-ls} -rf /": "rm -rf /"} {
		if copies := NewIn(text, c).Resolved(text); !slices.ContainsFunc(copies, func(copy string) bool { return strings.TrimSpace(copy) == want }) {
			t.Errorf("Resolved(%q) = %q, want a copy %q", text, copies, want)
		}
	}
	if !New("$X -rf /").Expands("$X", map[string][]string{}) {
		t.Error("a variable nothing assigns is decided")
	}
	if NewIn("$X", c).Expands("$X", map[string][]string{"X": {"rm"}}) {
		t.Error("a carried variable is left to run time")
	}
	opaque := NewIn("${A[0]} -rf /", c)
	if !opaque.Expands("${A[0]}", map[string][]string{}) || opaque.Incomplete() == "" {
		t.Error("an array the reader does not take apart leaves the scan complete")
	}
	if statements := NewIn("ls", ReadCarried("shutdown -h now\n")); statements.Incomplete() == "" ||
		!slices.Contains(statements.Resolved("ls"), "shutdown -h now") {
		t.Error("a statement in the carried state is neither marked nor read as a command")
	}
}

// Verify the ${...} forms the reader works out for a variable's values, and the default word it reads for a variable nothing assigns.
func TestParameterFormsGiveTheValuesTheShellGives(t *testing.T) {
	variables := map[string][]string{"X": {"rm"}, "E": {""}, "P": {"/usr/bin/rm"}, "N": {"X"}}
	for form, want := range map[string][]string{
		"${X:-ls}": {"rm"}, "${E:-ls}": {"ls"}, "${E-ls}": {""}, "${X:+go}": {"go"}, "${E:+go}": {""}, "${X+go}": {"go"},
		"${#X}": {"2"}, "${X^}": {"Rm"}, "${X^^}": {"RM"}, "${X~~}": {"RM"}, "${X:1}": {"m"}, "${X: -1}": {"m"}, "${X:0:1}": {"r"},
		"${X/r/f}": {"fm"}, "${P//r/R}": {"/usR/bin/Rm"}, "${P#/usr/bin/}": {"rm"}, "${X%m}": {"r"}, "${!N}": {"rm"}, "${X[0]}": {"rm"},
		"${U:-ls}": {"ls"}, "${U=ls}": {"ls"},
	} {
		if got, _, _ := (Lexer{}).parameter(form, variables); !slices.Equal(got, want) {
			t.Errorf("%s gives %q, want %q", form, got, want)
		}
	}
	for _, form := range []string{"${X#*}", "${X@Q}", "${X//?/a}"} {
		if _, decided, named := (Lexer{}).parameter(form, variables); decided || !named {
			t.Errorf("%s is decided (%v) or not named (%v), want it left to the scan-incomplete mark", form, decided, named)
		}
	}
}

// Verify the commands the carried state makes a line's programs run are read once, with a line that runs a program, and not with one made
// only of builtins that run nothing or in a reading nested in one that read them.
func TestCarriedProgramsAreReadWithALineThatRunsAProgram(t *testing.T) {
	c := ReadCarried(`declare -x PAGER="less -R"` + "\n" + `declare -x GIT_CONFIG_KEY_0="core.pager"` + "\n" +
		`declare -x GIT_CONFIG_VALUE_0="most"` + "\n" + `declare -x LD_PRELOAD="/opt/lib/a.so"` + "\n")
	l := NewIn("git log", c)
	copies := l.Resolved("git log")
	if !slices.ContainsFunc(copies, func(copy string) bool { return strings.Contains(copy, "less -R") && strings.Contains(copy, "most") }) {
		t.Errorf("Resolved(git log) = %q, want the carried pager and git setting read", copies)
	}
	if l.Incomplete() != "" {
		t.Errorf("a library the environment preloads marked the scan incomplete: %s", l.Incomplete())
	}
	if copies := l.Resolved("man ls"); slices.ContainsFunc(copies, func(copy string) bool { return strings.Contains(copy, "less -R") }) {
		t.Error("the carried programs are read a second time in one detection call")
	}
	for _, text := range []string{"unset PAGER", "cd /tmp && echo hi"} {
		if copies := NewIn(text, c).Resolved(text); slices.ContainsFunc(copies, func(copy string) bool { return strings.Contains(copy, "less") }) {
			t.Errorf("a line of builtins that run nothing, %q, read the carried pager", text)
		}
	}
	if copies := NewIn("git log", c.Nested()).Resolved("git log"); len(copies) != 0 {
		t.Errorf("a nested reading read the carried programs again: %q", copies)
	}
}
