package shell

import (
	"slices"
	"testing"
)

// Verify Argv drops every unquoted redirection with its target, wherever it stands and however it is attached, and keeps quoted
// operators and process substitutions as words.
func TestArgvDropsEveryRedirection(t *testing.T) {
	cases := []struct {
		line string
		want []string
		ok   bool
	}{
		{"sh -c >/dev/null 'x'", []string{"sh", "-c", "x"}, true},
		{"bash -c 2>/dev/null 'x'", []string{"bash", "-c", "x"}, true},
		{"bash </dev/null -c x", []string{"bash", "-c", "x"}, true},
		{"bash 2>&1 -c x", []string{"bash", "-c", "x"}, true},
		{"bash -c 2>&1 x", []string{"bash", "-c", "x"}, true},
		{"bash &>log -c x", []string{"bash", "-c", "x"}, true},
		{"bash &>> log -c x", []string{"bash", "-c", "x"}, true},
		{"x 2>> log y", []string{"x", "y"}, true},
		{"x >| f y", []string{"x", "y"}, true},
		{"x <> f y", []string{"x", "y"}, true},
		{"x 3<&0 y", []string{"x", "y"}, true},
		{"cat <<EOF x", []string{"cat", "x"}, true},
		{"cat <<- 'EOF' x", []string{"cat", "x"}, true},
		{"cat <<< 'hi there' x", []string{"cat", "x"}, true},
		{"echo '>' x", []string{"echo", ">", "x"}, true},
		{`echo a\>b`, []string{"echo", "a>b"}, true},
		{"echo 12abc", []string{"echo", "12abc"}, true},
		{"diff <(ls a) <(ls b)", []string{"diff", "<(ls a)", "<(ls b)"}, true},
		{"bash -c x; reboot", []string{"bash", "-c", "x"}, true},
		{"echo 'unclosed", nil, false},
	}
	for _, c := range cases {
		got, ok := Lexer{}.Argv(c.line, 0)
		if ok != c.ok || ok && !slices.Equal(got, c.want) {
			t.Errorf("Argv(%q) = %q, %v, want %q, %v", c.line, got, ok, c.want, c.ok)
		}
	}
}

// Verify SplitCommands keeps command separators as tokens, drops redirections with their targets, and never splits at the & of a
// redirection.
func TestSplitCommandsDropsRedirections(t *testing.T) {
	cases := []struct {
		line string
		want []string
	}{
		{"bash -c >/dev/null 'x'", []string{"bash", "-c", "x"}},
		{"bash -c 2>/dev/null 'x'", []string{"bash", "-c", "x"}},
		{"a 2>&1 | b", []string{"a", "|", "b"}},
		{"a &>f; b", []string{"a", ";", "b"}},
		{"a & b", []string{"a", "&", "b"}},
		{"a && b", []string{"a", "&&", "b"}},
		{"echo '>' x", []string{"echo", ">", "x"}},
		{"cat <<'EOF'", []string{"cat"}},
		{"x >a>b y", []string{"x", "y"}},
		{"x 2> 'my log' y", []string{"x", "y"}},
		{"(bash -c 'x' >out)", []string{"(", "bash", "-c", "x", ")"}},
	}
	for _, c := range cases {
		got, err := SplitCommands(c.line, true)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("SplitCommands(%q) = %q, %v, want %q", c.line, got, err, c.want)
		}
	}
}

// Verify Segments and Starts never split a command at the & or | of a redirection.
func TestRedirectionAmpersandsSeparateNothing(t *testing.T) {
	l := Lexer{}
	for _, c := range []struct {
		line string
		want []string
	}{
		{"bash 2>&1 -c x; y", []string{"bash 2>&1 -c x", " y"}},
		{"bash &>log -c x", []string{"bash &>log -c x"}},
		{"bash >|log -c x", []string{"bash >|log -c x"}},
		{"a & b", []string{"a ", " b"}},
	} {
		if got := slices.Collect(l.Segments(c.line)); !slices.Equal(got, c.want) {
			t.Errorf("Segments(%q) = %q, want %q", c.line, got, c.want)
		}
	}
	if got := slices.Collect(l.Starts("bash 2>&1 -c x")); !slices.Equal(got, []int{0}) {
		t.Errorf("Starts(bash 2>&1 -c x) = %v, want [0]", got)
	}
}
