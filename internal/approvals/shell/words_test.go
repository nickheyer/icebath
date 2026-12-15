package shell

import (
	"slices"
	"strings"
	"testing"
)

// walkedWords collects command-position words yielded by CommandWords.
func walkedWords(text string) []string {
	var out []string
	for s := range (Lexer{}).CommandWords(text) {
		out = append(out, s.Word)
	}
	return out
}

// Verify Starts finds command starts across separators, substitutions, subshells, and transitions.
func TestStarts(t *testing.T) {
	run := "echo a" + strings.Repeat("\n", 40000) + "rm -rf /tmp/x"
	for text, want := range map[string][]int{
		"coproc sudo -S whoami":     {0, 7},
		"a; b && c || d | e & f":    {0, 3, 8, 13, 17, 21},
		"echo $(rm -rf /) `reboot`": {0, 7, 18},
		"if true; then reboot; fi":  {0, 9, 22, 3, 14},
		"echo a # ; b\nc":           {0, 13},
		"{ reboot; }":               {0, 2, 10},
		"${IFS}x":                   {0},
		"(a)|b":                     {0, 1, 4},
		"a & # b":                   {0},
		"echo \"$(a)\" '$(b)'":      {0, 8},
		"a\n\n\n  b":                {0, 6},
		run:                         {0, strings.Index(run, "rm")},
	} {
		if got := slices.Collect((Lexer{}).Starts(text)); !slices.Equal(got, want) {
			t.Errorf("%.40q starts at %v, want %v", text, got, want)
		}
	}
	var first []int
	for start := range (Lexer{}).Starts("a; b; c") {
		first = append(first, start)
		if len(first) == 2 {
			break
		}
	}
	if !slices.Equal(first, []int{0, 3}) {
		t.Errorf("first two starts = %v, want [0 3]", first)
	}
}

// Verify Mark inserts markers at command starts outside skip spans.
func TestMark(t *testing.T) {
	for _, c := range []struct {
		text, marker string
		skip         [][2]int
		want         string
	}{
		{"a; b; c", "|", nil, "a; |b; |c"},
		{"a; b; c", "|", [][2]int{{2, 4}}, "a; b; |c"},
		{"a; b; c", "|", [][2]int{{2, 3}}, "a; |b; |c"},
		{"a; b; c", "|", [][2]int{{0, 1}, {5, 7}}, "a; |b; c"},
		{"a", "|", nil, "a"},
		{"x | y", "\n", nil, "x | \ny"},
	} {
		if got := (Lexer{}).Mark(c.text, c.marker, c.skip); got != c.want {
			t.Errorf("Mark(%q, %q, %v) = %q, want %q", c.text, c.marker, c.skip, got, c.want)
		}
	}
}

// Verify Deobfuscate resolves quotes, escapes, substitutions, and brace alternations.
func TestDeobfuscate(t *testing.T) {
	for word, want := range map[string]string{
		"{rm,-rf,/}":                  "rm -rf /",
		"{rm}":                        "{rm}",
		`{a,"b"}`:                     "{a,b}",
		"'r'm":                        "rm",
		`r\m`:                         "rm",
		`"r"m`:                        "rm",
		"$(echo rm)":                  "rm",
		"`printf %s rm`":              "rm",
		"$(echo -n rm)":               "rm",
		"$(rm -rf /)":                 "$(rm -rf /)",
		"${x:-rm}":                    "rm",
		"${x/a/rm}":                   "rm",
		`"$(echo r)"m`:                "rm",
		`$(echo "a b")`:               "$(echo a b)",
		"$(echo re\\\nboot)":          "reboot",
		"plain":                       "plain",
		"{rm,-rf,/}x":                 "{rm,-rf,/}x",
		"{a,b\u00e9}":                 "{a,b\u00e9}",
		"$(printf %s 'r')$(echo m)":   "rm",
		"$(echo $(echo rm))":          "rm",
		"\\$(echo rm)":                "rm",
		"${x:-$(echo r)}m":            "rm",
		"${a b:-rm}":                  "${a b:-rm}",
		"${a\u3000b:-rm}":             "${a\u3000b:-rm}",
		"${a/b/c d}":                  "c d",
		"`echo a``echo b`":            "ab",
		"$(echo 'unclosed)":           "unclosed",
		"$(printf %s r m)":            "$(printf %s r m)",
		"$(ECHO rm)":                  "rm",
		"$(echo -nE rm)":              "rm",
		"$(echo -x rm)":               "$(echo -x rm)",
		"$(echo r;m)":                 "$(echo r;m)",
		"$(printf %s rm/x.y:z@1+2=3)": "rm/x.y:z@1+2=3",
	} {
		if got := (Lexer{}).Deobfuscate(word); got != want {
			t.Errorf("Deobfuscate(%q) = %q, want %q", word, got, want)
		}
	}
}

// Verify literalOutput charges one budget step per rune in the script.
func TestLiteralOutputChargesItsScript(t *testing.T) {
	l := New("")
	left := l.b.left
	if out, ok := l.literalOutput("echo \u00e9t\u00e9"); ok || left-l.b.left != 8 {
		t.Fatalf("literalOutput = %q, %v (%d units), want \"\", false (8)", out, ok, left-l.b.left)
	}
}

// Verify ReadWord keeps quotes and substitutions intact and splits on Unicode whitespace.
func TestReadWord(t *testing.T) {
	for _, c := range []struct {
		text       string
		pos        int
		start, end int
	}{
		{"  rm -rf", 0, 2, 4},
		{`"a b"c d`, 0, 0, 6},
		{`$(a b)c d`, 0, 0, 7},
		{`${a b}c d`, 0, 0, 7},
		{"a;b", 0, 0, 1},
		{"a\u3000b", 0, 0, 1},
		{"a\x1cb", 0, 0, 1},
		{"a\\ b c", 0, 0, 4},
		{"x  ", 1, 3, 3},
		{"ls>out", 0, 0, 2},
		{"a(b)", 0, 0, 1},
		{"'a;b'c;d", 0, 0, 6},
	} {
		start, end, word := (Lexer{}).ReadWord(c.text, c.pos)
		if start != c.start || end != c.end || word != c.text[c.start:c.end] {
			t.Errorf("ReadWord(%q, %d) = %q (%d..%d), want %d..%d", c.text, c.pos, word, start, end, c.start, c.end)
		}
	}
}

// Verify CommandWords handles wrapper options, positionals, and query flags.
func TestCommandWords(t *testing.T) {
	for text, want := range map[string][]string{
		"sudo -nl su -c reboot":          {"sudo"},
		"sudo -ul su -c reboot":          {"sudo", "su"},
		"sudo -l su -c reboot":           {"sudo"},
		"sudo -ll su -c reboot":          {"sudo"},
		"sudo -ln su -c reboot":          {"sudo"},
		"sudo --list reboot":             {"sudo"},
		"sudo --validate reboot":         {"sudo"},
		"sudo -K reboot":                 {"sudo"},
		"sudo -k reboot":                 {"sudo", "reboot"},
		"sudo -u root reboot":            {"sudo", "reboot"},
		"sudo --user=root reboot":        {"sudo", "reboot"},
		"coproc sudo -S whoami":          {"coproc", "sudo", "whoami"},
		"FOO=1 nice -n 5 timeout 3 rm x": {"nice", "timeout", "rm"},
		"env -S 'rm -rf /' x":            {"env"},
		"env --split-string=x y":         {"env"},
		"env -iS x y":                    {"env"},
		"command -v rm":                  {"command"},
		"command -pv rm":                 {"command"},
		"command -p rm":                  {"command", "rm"},
		"2>/dev/null rm x":               {"rm"},
		"chroot /tmp sudo -u root rm":    {"chroot", "sudo", "rm"},
		"nice -- -rm":                    {"nice", "-rm"},
		"'r'm -rf /":                     {"'r'm"},
		"echo a; sudo reboot":            {"echo", "sudo", "reboot"},
		"timeout -s KILL 5 reboot":       {"timeout", "reboot"},
		"ionice -p 1 reboot":             {"ionice"},
		"taskset 1 reboot":               {"taskset", "reboot"},
		"sudo -h":                        {"sudo"},
		"echo $(sudo reboot)":            {"echo", "sudo", "reboot"},
		// Wrappers beyond the sudo family, abbreviated long options, and options the table does not know, read both ways.
		`find . -exec sh -c x \;`:         {"find", "sh"},
		"find . -name a -execdir rm {} +": {"find", "rm"},
		"watch -n 1 reboot":               {"watch"},
		"env --uns V sh -c x":             {"env", "sh"},
		"env --frob V sh -c x":            {"env", "V", "sh"},
		"strace -o /dev/null sh -c x":     {"strace", "sh"},
		"busybox sh -c x":                 {"busybox", "sh"},
		"docker exec -it c git push":      {"docker", "git"},
		"xargs -I{} rm {}":                {"xargs", "rm"},
		"timeout --kill 1 5 sh":           {"timeout", "sh"},
		"sudo --us root sh":               {"sudo", "sh"},
		"bash 2>&1 -c x":                  {"bash"},
		// A command inside backticks ends at the closing backtick, and {} is no group opener.
		"echo `eval 'printf ready'` '(reboot)'": {"echo", "eval"},
		"find . -exec rm {} \\; ; ls {}":        {"find", "rm", "ls"},
		// xargs --show-limits prints its limits and still runs the command, and env reads a lone - as -i.
		"xargs --show-limits sh -c x": {"xargs", "sh"},
		"env - sh -c x":               {"env", "sh"},
		// cmd's start may take a window title before its command, so both readings are followed.
		"start /wait title sh": {"start", "title", "sh"},
	} {
		if got := walkedWords(text); !slices.Equal(got, want) {
			t.Errorf("walkedWords(%q) = %q, want %q", text, got, want)
		}
	}
}

// Verify CommandAt stops at separators, comments, ), and backticks while keeping redirection operators intact.
func TestCommandAt(t *testing.T) {
	if got := (Lexer{}).CommandAt("cmd 2>&1 | x", 0); got != "cmd 2>&1" {
		t.Fatalf("CommandAt = %q, want \"cmd 2>&1\"", got)
	}
	for _, redirect := range []string{"2>&1", ">&2", "&>/dev/null", ">& both", "2>& 1", ">| out", "<&3", "0</dev/null"} {
		command := "osascript -e 'get name of me' " + redirect + " -e 'x'"
		if got := (Lexer{}).CommandAt(command, 0); got != command {
			t.Errorf("CommandAt(%q) = %q, want unchanged", command, got)
		}
	}
	for _, suffix := range []string{" & echo quit", " && echo quit", "; echo quit", " | echo quit", "\necho quit", " # quit", ` \>& echo quit`,
		` &\> echo quit`, " '>'& echo quit", ` \>| echo quit`, " '>'| echo quit", ") echo quit", " `echo quit"} {
		command := "osascript -e 'get name of me'" + suffix
		if got := (Lexer{}).CommandAt(command, 0); strings.Contains(got, "quit") {
			t.Errorf("CommandAt(%q) = %q, leaked past separator", command, got)
		}
	}
	for _, c := range []struct {
		text  string
		start int
		want  string
	}{
		{"  a ; b", 0, "a"},
		{"echo $(a; b) c; d", 0, "echo $(a; b) c"},
		{"echo ${a;b} c; d", 0, "echo ${a;b} c"},
		{`echo "a;b" c`, 0, `echo "a;b" c`},
		{"a) b", 0, "a"},
		{"a `b` c", 0, "a `b` c"},
		{"a `b", 0, "a"},
		{"x\u3000; y", 0, "x"},
		{"a; b c; d", 3, "b c"},
		{"a\\; b", 0, "a\\; b"},
	} {
		if got := (Lexer{}).CommandAt(c.text, c.start); got != c.want {
			t.Errorf("CommandAt(%q, %d) = %q, want %q", c.text, c.start, got, c.want)
		}
	}
}

// Verify Segments splits top-level commands on unquoted separators and comments.
func TestSegments(t *testing.T) {
	for text, want := range map[string][]string{
		"a; b | c && d # e\nf": {"a", " b ", " c ", " d ", "f"},
		"'a;b' c":              {"'a;b' c"},
		"":                     nil,
		";;":                   nil,
		"a\\;b":                {"a\\;b"},
	} {
		if got := slices.Collect((Lexer{}).Segments(text)); !slices.Equal(got, want) {
			t.Errorf("Segments(%q) = %q, want %q", text, got, want)
		}
	}
}

// Verify SegmentTokens keeps < and > as distinct tokens.
func TestSegmentTokens(t *testing.T) {
	for _, c := range []struct {
		segment string
		start   int
		want    []string
	}{
		{"2>&1", 0, []string{"2", ">", "&1"}},
		{">&2", 0, []string{">", "&2"}},
		{"&>/dev/null", 0, []string{"&", ">", "/dev/null"}},
		{"x echo a<<b", 2, []string{"echo", "a", "<<", "b"}},
	} {
		if got, ok := SegmentTokens(c.segment, c.start); !ok || !slices.Equal(got, c.want) {
			t.Errorf("SegmentTokens(%q, %d) = %q (%v), want %q", c.segment, c.start, got, ok, c.want)
		}
	}
	if _, ok := SegmentTokens(`echo "a`, 0); ok {
		t.Error("SegmentTokens succeeded on unclosed quote")
	}
}

// Verify SplitPunct follows POSIX splitting and strips non-single-quoted backslash-newlines.
func TestSplitPunct(t *testing.T) {
	for _, c := range []struct {
		text, punct string
		comments    bool
		want        []string
	}{
		{"bash -c \"re\\\nboot\"", "", false, []string{"bash", "-c", "reboot"}},
		{"re\\\nboot", "", false, []string{"reboot"}},
		{"a \\\n b", "", false, []string{"a", "b"}},
		{"'re\\\nboot'", "", false, []string{"re\\\nboot"}},
		{"\"a\\\n\"", "", false, []string{"a"}},
		{"\\\n", "", false, nil},
		{"echo a # b", "", true, []string{"echo", "a"}},
		{"echo a # b", "", false, []string{"echo", "a", "#", "b"}},
		{"echo a#b # c\nd", "", true, []string{"echo", "a#b", "d"}},
		{"a;b", ";", false, []string{"a", ";", "b"}},
		{"a;;b", ";", false, []string{"a", ";;", "b"}},
		{`"\$x \"y\" \\ \z"`, "", false, []string{`$x "y" \ \z`}},
		{`a\ b 'c d' "" ''`, "", false, []string{"a b", "c d", "", ""}},
		{"a\tb\rc\vd\fe", "", false, []string{"a", "b", "c", "d", "e"}},
	} {
		if got, err := SplitPunct(c.text, c.punct, c.comments); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("SplitPunct(%q) = %q, %v, want %q", c.text, got, err, c.want)
		}
	}
	for text, want := range map[string]error{`echo "open`: errUnclosed, "echo 'open": errUnclosed, `ends\`: errDangling, `"a\`: errUnclosed} {
		if _, err := SplitPunct(text, "", false); err != want {
			t.Errorf("SplitPunct(%q) err = %v, want %v", text, err, want)
		}
	}
}

// Verify MaskQuotedNewlines replaces quoted line breaks while preserving comment apostrophes and double-quoted substitutions.
func TestMaskQuotedNewlines(t *testing.T) {
	for text, want := range map[string]string{
		"echo hi # don't\nrm -rf /":    "echo hi # don't\nrm -rf /",
		"echo 'a\rb'":                  "echo 'a b'",
		"echo \"a\nb\"":                "echo \"a b\"",
		"echo 'a\r\nb'":                "echo 'a  b'",
		"echo \"$(grep x f\nreboot)\"": "echo \"$(grep x f\nreboot)\"",
		"echo \"`grep x f\nreboot`\"":  "echo \"`grep x f\nreboot`\"",
		"echo 'unclosed\nrm'":          "echo 'unclosed rm'",
		"echo 'open\nrm -rf /":         "echo 'open rm -rf /",
		"# it's\necho 'a\nb'":          "# it's\necho 'a b'",
		"a\nb":                         "a\nb",
		"echo hi":                      "echo hi",
		"echo \"$(echo 'a\nb')\"":      "echo \"$(echo 'a b')\"",
		"echo \\'\nrm":                 "echo \\'\nrm",
	} {
		if got := (Lexer{}).MaskQuotedNewlines(text); got != want {
			t.Errorf("MaskQuotedNewlines(%q) = %q, want %q", text, got, want)
		}
	}
}

// Verify MaskProse blanks quoted characters while keeping quotes and double-quoted substitutions.
func TestMaskProse(t *testing.T) {
	for text, want := range map[string]string{
		`echo "cat f > /dev/sda"`:  `echo "` + strings.Repeat(" ", 16) + `"`,
		`echo "$(reboot)" 'x y'`:   `echo "$(reboot)" '   '`,
		`echo 'ab`:                 `echo '  `,
		"echo \"\u00e9\"":          `echo " "`,
		"echo \"`id`\"":            "echo \"`id`\"",
		`echo "a\"b" c`:            `echo "    " c`,
		"echo a b":                 "echo a b",
		`echo "x $(a "b") y" 'z'`:  `echo "  $(a "b")  " ' '`,
		"echo \"`a\\`b`\" c":       "echo \"`a\\`  \" c",
		`printf '%s' "\$(reboot)"`: `printf '  ' "` + strings.Repeat(" ", 10) + `"`,
	} {
		if got := (Lexer{}).MaskProse(text); got != want {
			t.Errorf("MaskProse(%q) = %q, want %q", text, got, want)
		}
	}
}

// Verify SpannedTokens tracks token spans and marks wholly single-quoted tokens inert.
func TestSpannedTokens(t *testing.T) {
	for _, c := range []struct {
		segment string
		start   int
		want    []Token
	}{
		{"grep -e 'x y' f | cut", 0, []Token{{"grep", 0, 4, false}, {"-e", 5, 7, false}, {"x y", 8, 13, true}, {"f", 14, 15, false}}},
		{"a=' b' c", 0, []Token{{"a= b", 0, 6, true}, {"c", 7, 8, false}}},
		{"x $(a)b) y", 0, []Token{{"x", 0, 1, false}, {"$(a)b", 2, 7, false}}},
		{"a \"b c\"d e", 0, []Token{{"a", 0, 1, false}, {"b cd", 2, 8, false}, {"e", 9, 10, false}}},
		{"echo `x` y", 0, []Token{{"echo", 0, 4, false}, {"`x`", 5, 8, false}, {"y", 9, 10, false}}},
		{"a `b", 0, []Token{{"a", 0, 1, false}}},
		{"a\\ b c", 0, []Token{{"a b", 0, 4, false}, {"c", 5, 6, false}}},
		{"x; y", 3, []Token{{"y", 3, 4, false}}},
		{"x", 1, nil},
		{"a\u3000b", 0, []Token{{"a", 0, 1, false}, {"b", 4, 5, false}}},
	} {
		got, ok := (Lexer{}).SpannedTokens(c.segment, c.start)
		if !ok || !slices.Equal(got, c.want) {
			t.Errorf("SpannedTokens(%q, %d) = %v (%v), want %v", c.segment, c.start, got, ok, c.want)
		}
	}
	for _, segment := range []string{"x \\", "x 'open", `x "open`} {
		if got, ok := (Lexer{}).SpannedTokens(segment, 0); ok {
			t.Errorf("SpannedTokens(%q) = %v, want failure", segment, got)
		}
	}
}

// Verify GrepSafe blanks single-quoted grep -P patterns and leaves malformed commands unchanged.
func TestGrepSafe(t *testing.T) {
	for _, c := range []struct {
		command, want string
		malformed     bool
	}{
		{`grep -P '(?<=x)rm -rf /' f`, "grep -P " + strings.Repeat(" ", 16) + " f", false},
		{`grep -Pe 'rm -rf /' f`, "grep -Pe " + strings.Repeat(" ", 10) + " f", false},
		{`grep --regexp='x y' -P f`, "grep " + strings.Repeat(" ", 14) + " -P f", false},
		{`ls; sudo grep -P 'x;y' f`, "ls; sudo grep -P " + strings.Repeat(" ", 5) + " f", false},
		{`egrep --perl-regexp 'a b' f`, "egrep --perl-regexp " + strings.Repeat(" ", 5) + " f", false},
		{`grep -P "rm -rf /" f`, `grep -P "rm -rf /" f`, false},
		{`grep 'rm -rf /' f`, `grep 'rm -rf /' f`, false},
		{`grep -P -e 'x' 'rm -rf /'`, "grep -P -e " + strings.Repeat(" ", 3) + " 'rm -rf /'", false},
		{`grep -P 'open`, `grep -P 'open`, true},
		{`grep -e`, `grep -e`, true},
		{`grep --regexp`, `grep --regexp`, true},
		{`grep -P`, `grep -P`, true},
		{`grep`, `grep`, false},
		{`rg -P 'x y' f`, `rg -P 'x y' f`, false},
	} {
		got, malformed := (Lexer{}).GrepSafe(c.command)
		if got != c.want || malformed != c.malformed {
			t.Errorf("GrepSafe(%q) = %q (%v), want %q (%v)", c.command, got, malformed, c.want, c.malformed)
		}
	}
}

// Verify JoinContinuations strips only unescaped backslash-newline continuations.
func TestJoinContinuations(t *testing.T) {
	for text, want := range map[string]string{
		"a\\\nb":         "ab",
		"a\\\\\nb":       "a\\\\\nb",
		"a\\\\\\\nb":     "a\\\\b",
		"a\\\r\nb":       "ab",
		"a\\\rb":         "a\\\rb",
		"a\\\\\r\nb":     "a\\\\\r\nb",
		"\\\n":           "",
		"x":              "x",
		"a\\b\\\nc":      "a\\bc",
		"a\\\n\\\nb":     "ab",
		"\\\\\\\\\\\n\n": "\\\\\\\\\n",
	} {
		if got := JoinContinuations(text); got != want {
			t.Errorf("JoinContinuations(%q) = %q, want %q", text, got, want)
		}
	}
	nested := "echo " + strings.Repeat("$\\\n(", 120) + "x" + strings.Repeat(")", 120)
	if raw, joined := SubstitutionDepth(nested), SubstitutionDepth(JoinContinuations(nested)); raw != 0 || joined != 120 {
		t.Fatalf("SubstitutionDepth raw=%d joined=%d, want 0 and 120", raw, joined)
	}
}

// Verify Assigns and Assignment distinguish prefix assignments from complete assignments.
func TestAssignments(t *testing.T) {
	for word, want := range map[string]bool{"A=1": true, "_x=": true, "a_1=v": true, "A=1\n2": true, "1A=": false, "A": false, "=x": false,
		"A-b=1": false, "": false, "-A=1": false, "\u00e9=1": false} {
		if got := Assigns(word); got != want {
			t.Errorf("Assigns(%q) = %v, want %v", word, got, want)
		}
	}
	for word, want := range map[string]bool{"A=1": true, "A=": true, "A=1\n2": false, "1A=1": false, "A": false, "x A=1": false} {
		if got := Assignment(word); got != want {
			t.Errorf("Assignment(%q) = %v, want %v", word, got, want)
		}
	}
}

// Verify Base, SpaceByte, Join, Splice, and executable sets.
func TestHelpers(t *testing.T) {
	for path, want := range map[string]string{"/usr/bin/rm": "rm", "rm": "rm", "a/": "", `a\b`: `a\b`} {
		if got := Base(path); got != want {
			t.Errorf("Base(%q) = %q, want %q", path, got, want)
		}
	}
	for _, b := range []byte(" \t\n\v\f\r\x1c\x1d\x1e\x1f") {
		if !SpaceByte(b) {
			t.Errorf("SpaceByte(%q) = false, want true", b)
		}
	}
	for _, b := range []byte{'a', '_', 0, 0x85, 0xa0} {
		if SpaceByte(b) {
			t.Errorf("SpaceByte(%q) = true, want false", b)
		}
	}
	if got := Join("a", "b c", "", "it's", "x/y=1@%+:,.-_"); got != `a 'b c' '' 'it'"'"'s' x/y=1@%+:,.-_` {
		t.Errorf("Join = %s", got)
	}
	if got := Splice("abcdef", []Edit{{1, 2, "X"}, {4, 4, "Y"}}); got != "aXcdYef" {
		t.Errorf("Splice = %q", got)
	}
	if !Shells["bash"] || !Shells["fish"] || Shells["rm"] || !DataSinks["rg"] || DataSinks["rm"] {
		t.Error("unexpected Shells or DataSinks membership")
	}
}
