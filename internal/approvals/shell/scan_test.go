package shell

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// A $( nest depth levels deep around x
func substNest(depth int) string {
	return strings.Repeat("$(", depth) + "x" + strings.Repeat(")", depth)
}

// Scans the whole text under l's Run, its answer
func scanWhole(l Lexer, text string) error {
	return l.Run(func() {
		for range l.Scan(text, 0, -1, Options{}) {
		}
	})
}

// A detection call may take MaxScanUnits steps plus UnitsPerChar for each character of its command, and once spent it stays spent
func TestBudgetBoundsTheScan(t *testing.T) {
	if err := scanWhole(New(""), strings.Repeat("a", MaxScanUnits)); err != nil {
		t.Fatalf("a scan of %d characters under New(\"\") answers %v", MaxScanUnits, err)
	}
	l := New("")
	if err := scanWhole(l, strings.Repeat("a", MaxScanUnits+1)); !errors.Is(err, ErrSpent) {
		t.Fatalf("a scan of %d characters under New(\"\") answers %v, want ErrSpent", MaxScanUnits+1, err)
	}
	if err := scanWhole(l, "a"); !errors.Is(err, ErrSpent) {
		t.Fatalf("a spent budget scans again with %v, want ErrSpent", err)
	}
	command := strings.Repeat("é", 3)
	if err := scanWhole(New(command), strings.Repeat("a", MaxScanUnits+3*UnitsPerChar)); err != nil {
		t.Fatalf("three characters of command add %d units, a scan of them answers %v", 3*UnitsPerChar, err)
	}
	if err := scanWhole(New(command), strings.Repeat("a", MaxScanUnits+3*UnitsPerChar+1)); !errors.Is(err, ErrSpent) {
		t.Fatalf("one step past the units of a three-character command answers %v, want ErrSpent", err)
	}
	if err := scanWhole(Lexer{}, strings.Repeat("a", MaxScanUnits+1)); err != nil {
		t.Fatalf("the zero Lexer answers %v, want no bound", err)
	}
}

// Every step of a scan costs one unit, inside quotes and escapes too
func TestScanStepsCostOneUnitEach(t *testing.T) {
	l := New("")
	left := l.b.left
	steps := 0
	for range l.Scan(`a\bc'd'`, 0, -1, Options{}) {
		steps++
	}
	if steps != 6 || left-l.b.left != 6 {
		t.Fatalf("six steps cost %d units over %d steps", left-l.b.left, steps)
	}
}

// A substitution end is found once per detection call: the fresh search costs its steps and one more, a repeat one unit, an equal text
// built apart included
func TestSubstitutionEndsAreRemembered(t *testing.T) {
	l := New("")
	text := "$(ab)"
	left := l.b.left
	if end := l.parenEnd(text, 0); end != 5 || left-l.b.left != 4 {
		t.Fatalf("$(ab) ends at %d for %d units, want 5 for 4", end, left-l.b.left)
	}
	left = l.b.left
	if end := l.parenEnd(strings.Clone(text), 0); end != 5 || left-l.b.left != 1 {
		t.Fatalf("a repeat of $(ab) ends at %d for %d units, want 5 for 1", end, left-l.b.left)
	}
	for text, want := range map[string][2]int{
		"`a\\`b`": {6, 7},
		"`ab":     {-1, 4},
		"`a\\":    {-1, 4},
		"`a`b":    {3, 4},
	} {
		left = l.b.left
		if end := l.backtickEnd(text, 0); end != want[0] || left-l.b.left != want[1] {
			t.Errorf("the backtick of %q ends at %d for %d units, want %v", text, end, left-l.b.left, want)
		}
		left = l.b.left
		if end := l.backtickEnd(text, 0); end != want[0] || left-l.b.left != 1 {
			t.Errorf("a repeat of %q ends at %d for %d units, want %d for 1", text, end, left-l.b.left, want[0])
		}
	}
	var zero Lexer
	if end := zero.parenEnd("$(a $(b) c) d", 0); end != 11 {
		t.Fatalf("the zero Lexer ends the nest at %d, want 11", end)
	}
	if end := zero.backtickEnd("`a`", 0); end != 3 {
		t.Fatalf("the zero Lexer ends the backtick at %d, want 3", end)
	}
}

// Deobfuscate's answer is remembered: a repeat costs one unit
func TestDeobfuscateIsRemembered(t *testing.T) {
	l := New("")
	left := l.b.left
	if plain := l.Deobfuscate("'r'm"); plain != "rm" || left-l.b.left != 7 {
		t.Fatalf("'r'm reads %q for %d units, want rm for 7", plain, left-l.b.left)
	}
	left = l.b.left
	if plain := l.Deobfuscate("'r'm"); plain != "rm" || left-l.b.left != 1 {
		t.Fatalf("a repeat of 'r'm reads %q for %d units, want rm for 1", plain, left-l.b.left)
	}
	if plain := (Lexer{}).Deobfuscate("'r'm"); plain != "rm" {
		t.Fatalf("the zero Lexer reads 'r'm as %q", plain)
	}
}

// Run tells running out of steps from nesting too deep, answers an inner Run first, and lets every other panic go on
func TestRunTellsTheBoundsApart(t *testing.T) {
	l := New("")
	if err := l.Run(func() {
		for range MaxNesting {
			l.Enter()
		}
	}); err != nil {
		t.Fatalf("%d levels answer %v", MaxNesting, err)
	}
	l = New("")
	if err := l.Run(func() {
		for range MaxNesting + 1 {
			l.Enter()
		}
	}); !errors.Is(err, ErrDeep) {
		t.Fatalf("%d levels answer %v, want ErrDeep", MaxNesting+1, err)
	}
	if l.b.depth != 0 {
		t.Fatalf("Run left the depth at %d after ErrDeep", l.b.depth)
	}
	if err := l.Run(func() {
		for range 3 * MaxNesting {
			l.Enter()
			l.Leave()
		}
	}); err != nil {
		t.Fatalf("balanced levels answer %v", err)
	}
	var inner error
	l = New("")
	if outer := l.Run(func() {
		inner = l.Run(func() { l.spend(MaxScanUnits + 1) })
	}); outer != nil || !errors.Is(inner, ErrSpent) {
		t.Fatalf("an inner Run answers %v and the outer %v, want ErrSpent and nil", inner, outer)
	}
	var zero Lexer
	if err := zero.Run(func() {
		for range 3 * MaxNesting {
			zero.Enter()
		}
	}); err != nil {
		t.Fatalf("the zero Lexer nests with %v", err)
	}
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Errorf("Run passed the panic of its fn on as %v, want boom", r)
			}
		}()
		_ = New("").Run(func() { panic("boom") })
	}()
}

// Every walker of a substitution nests one level per substitution, so a nest deeper than MaxNesting ends the walk with ErrDeep
func TestStartsNestUnderTheBound(t *testing.T) {
	for depth, want := range map[int]error{MaxNesting - 1: nil, MaxNesting: ErrDeep} {
		text := substNest(depth)
		l := New(text)
		var starts []int
		err := l.Run(func() { starts = slices.Collect(l.Starts(text)) })
		if !errors.Is(err, want) {
			t.Fatalf("a nest %d deep answers %v, want %v", depth, err, want)
		}
		if want == nil && len(starts) != depth+1 {
			t.Fatalf("a nest %d deep has %d starts", depth, len(starts))
		}
	}
}

// The steps a scan takes under each option
func TestScanSteps(t *testing.T) {
	for _, c := range []struct {
		text string
		o    Options
		want []Step
	}{
		{`a "b $(c) d" 'e' # f`, Options{Quoted: true, Comments: true}, []Step{{Char, 0, 1, 0}, {Char, 1, 2, 0}, {QuoteMark, 2, 3, 0},
			{Char, 3, 4, '"'}, {Char, 4, 5, '"'}, {Subst, 5, 9, '"'}, {Char, 9, 10, '"'}, {Char, 10, 11, '"'}, {QuoteMark, 11, 12, '"'},
			{Char, 12, 13, 0}, {QuoteMark, 13, 14, 0}, {Char, 14, 15, '\''}, {QuoteMark, 15, 16, '\''}, {Char, 16, 17, 0},
			{Comment, 17, 20, 0}}},
		{"a $(b", Options{Unquoted: true, StopUnclosed: true}, []Step{{Char, 0, 1, 0}, {Char, 1, 2, 0}, {Subst, 2, -1, 0}}},
		{"a $(b", Options{Unquoted: true}, []Step{{Char, 0, 1, 0}, {Char, 1, 2, 0}, {Char, 2, 3, 0}, {Char, 3, 4, 0}, {Char, 4, 5, 0}}},
		{`'a\b'`, Options{}, []Step{{QuoteMark, 0, 1, 0}, {Char, 1, 2, '\''}, {Char, 2, 3, '\''}, {Char, 3, 4, '\''}, {QuoteMark, 4, 5, '\''}}},
		{`"a\"b"`, Options{}, []Step{{QuoteMark, 0, 1, 0}, {Char, 1, 2, '"'}, {Escape, 2, 4, '"'}, {Char, 4, 5, '"'}, {QuoteMark, 5, 6, '"'}}},
		{"`a\\`b`", Options{Unquoted: true, NaiveBacktick: true}, []Step{{Subst, 0, 4, 0}, {Char, 4, 5, 0}, {Char, 5, 6, 0}}},
		{"`a\\`b`", Options{Unquoted: true}, []Step{{Subst, 0, 6, 0}}},
		{"${a}b", Options{Unquoted: true, Brace: true}, []Step{{Subst, 0, 4, 0}, {Char, 4, 5, 0}}},
		{"${a}", Options{Unquoted: true}, []Step{{Char, 0, 1, 0}, {Char, 1, 2, 0}, {Char, 2, 3, 0}, {Char, 3, 4, 0}}},
		{"\"$(a)\"", Options{Unquoted: true}, []Step{{QuoteMark, 0, 1, 0}, {Char, 1, 2, '"'}, {Char, 2, 3, '"'}, {Char, 3, 4, '"'},
			{Char, 4, 5, '"'}, {QuoteMark, 5, 6, '"'}}},
		{`a\`, Options{}, []Step{{Char, 0, 1, 0}, {Char, 1, 2, 0}}},
		{"é\\é", Options{}, []Step{{Char, 0, 2, 0}, {Escape, 2, 5, 0}}},
		{"a#b #c\nd", Options{Comments: true}, []Step{{Char, 0, 1, 0}, {Char, 1, 2, 0}, {Char, 2, 3, 0}, {Char, 3, 4, 0},
			{Comment, 4, 6, 0}, {Char, 6, 7, 0}, {Char, 7, 8, 0}}},
	} {
		got := slices.Collect((Lexer{}).Scan(c.text, 0, -1, c.o))
		if !slices.Equal(got, c.want) {
			t.Errorf("%q under %+v steps %v, want %v", c.text, c.o, got, c.want)
		}
	}
	if got := slices.Collect((Lexer{}).Scan("ab$(c)d", 1, 3, Options{Unquoted: true})); !slices.Equal(got, []Step{{Char, 1, 2, 0}, {Subst, 2, 6, 0}}) {
		t.Errorf("a bounded scan steps %v", got)
	}
}

// A # starts a comment at the start of the text or after whitespace or a separator that no backslash escapes
func TestCommentAt(t *testing.T) {
	for text, want := range map[string]bool{
		"#x":                 true,
		"a #x":               true,
		"a#x":                false,
		"a;#x":               true,
		"a)#x":               true,
		"a\\;#x":             false,
		"a\\\\;#x":           true,
		`echo \ #`:           false,
		`echo \\ #`:          true,
		`echo \\\ #`:         false,
		"echo　#":             true,
		"echo \\　#":          false,
		"echo\x1c#":          true,
		"echo #":             true,
		"a\t#":               true,
		"é#":                 false,
		"echo $'\\x41' #  y": true,
	} {
		if got := CommentAt(text, strings.LastIndexByte(text, '#')); got != want {
			t.Errorf("the # of %q starts a comment: %v, want %v", text, got, want)
		}
	}
	if CommentAt("a b", 1) {
		t.Error("a space starts a comment")
	}
}

// The real $( nesting under shell quoting: comments, quoted heredoc bodies, quoted parens and escapes are data, and a single-quoted
// stretch is measured as a script of its own on top of its level
func TestSubstitutionDepth(t *testing.T) {
	notes := make([]string, 33)
	for i := range notes {
		notes[i] = "- item: the shell form `$(` opens a substitution"
	}
	note := strings.Join(notes, "\n")
	lines := func(line string, n int) string { return strings.TrimSuffix(strings.Repeat(line+"\n", n), "\n") }
	for text, want := range map[string]int{
		"echo " + substNest(33):                  33,
		"echo " + substNest(32):                  32,
		"echo " + substNest(2000):                2000,
		"echo " + strings.Repeat("$(date)", 200): 1,
		"echo " + strings.Repeat("$(printf ')'; ", 120) + "true" + strings.Repeat(")", 120):   120,
		"echo " + strings.Repeat(`$(printf ")"; `, 120) + "true" + strings.Repeat(")", 120):   120,
		"echo " + strings.Repeat("$(", 120) + "x" + strings.Repeat(")", 120):                  120,
		"echo " + strings.Repeat(`\$\(`, 120) + "x" + strings.Repeat(")", 120):                0,
		"echo " + strings.Repeat(`$(printf \")\"; `, 120) + "true" + strings.Repeat(")", 120): 1,
		"echo " + strings.Repeat("$\\\n(", 120) + "x" + strings.Repeat(")", 120):              0,
		"echo " + strings.Repeat("`\") \\')$(", 40) + "x" + strings.Repeat(")", 40):           40,
		lines("x=$(tr -d '\"' < f)", 40):                                                      1,
		lines(`v=$(jq '.name' d.json | sed 's/\"//g')`, 40):                                   1,
		lines(`v=$(grep -o "[^\"]*" f)`, 40):                                                  1,
		lines(`v=$(echo "$x" | sed "s/\"//g")`, 40):                                           1,
		lines("n=$(grep -Fc '$(' script.sh || :)", 40):                                        2,
		"$($('$($($(x)))'))":                          5,
		"cat <<'EOF' > NOTES.md\n" + note + "\nEOF":   0,
		"cat <<\"EOF\" > NOTES.md\n" + note + "\nEOF": 0,
		"cat <<-\\EOF > NOTES.md\n" + strings.ReplaceAll(note, "- ", "\t- ") + "\n\tEOF":           0,
		lines("echo 1  # handle $( here", 33):                                                      0,
		"# " + strings.Repeat("$(", 40) + "\nls":                                                   0,
		"python3 - <<'EOF'\n" + lines(`if line.startswith("$("): n += 1`, 33) + "\nEOF":            0,
		"cat <<EOF\n" + substNest(40) + "\nEOF":                                                    40,
		"cat <<'A' <<B\nx\nA\n" + substNest(40) + "\nB":                                            40,
		"cat <<'EOF'\nhi\nEOF\necho " + substNest(40):                                              40,
		"cat <<<'x'\necho " + substNest(40):                                                        40,
		"echo $((1<<'E'))\n" + substNest(40) + "\nE":                                               40,
		"echo a#" + substNest(40):                                                                  40,
		"echo $(echo x)#" + strings.Repeat("$(", 40) + "$'\\x72'eboot" + strings.Repeat(")", 40):   40,
		"echo $(echo x)#" + strings.Repeat("$(", 300) + "$'\\x72'eboot" + strings.Repeat(")", 300): 300,
		"(echo x)#" + strings.Repeat("$(", 300) + "$'\\x72'eboot" + strings.Repeat(")", 300):       300,
		"cat <<DATA <<'CODE'\nplain\nDATA\n" + substNest(40) + "\nCODE":                            0,
		"cat <<DATA <<'CODE'\n" + substNest(40) + "\nDATA\nplain\nCODE":                            40,
		"cat <<D <<'C'\na\\\nD\n" + substNest(40) + "\nD\nlit\nC":                                  40,
		"cat <<'C' <<D <<'E'\nlit\\\nC\na\\\nD\n" + substNest(40) + "\nD\nx\nE":                    40,
		"cat <<'E'\nx\nE\r\n" + substNest(40):                                                      0,
		"cat <<-'E'\n\t" + substNest(40) + "\n\t\tE\n" + substNest(3):                              3,
		"cat <<'E'\n" + substNest(40):                                                              0,
		"cat <<'E'":                                                                                0,
		"echo \"$(a \"$(b)\")\"":                                                                   2,
		"echo \"(\" $(a)":                                                                          1,
		"(a) $(b (c) d)":                                                                           1,
		"$(a))))$(b)":                                                                              1,
	} {
		if got := SubstitutionDepth(text); got != want {
			t.Errorf("%.60q nests %d deep, want %d", text, got, want)
		}
	}
}
