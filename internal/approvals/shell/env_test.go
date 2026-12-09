package shell

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// Words of the command as the carrier walk hands them to EnvSplit
func envTokens(t *testing.T, command string) []string {
	t.Helper()
	tokens, ok := SegmentTokens(command, 0)
	if !ok {
		t.Fatalf("%q does not split into words", command)
	}
	return tokens
}

func TestSplitEnvReadsEnvsOwnQuotesAndEscapes(t *testing.T) {
	cases := []struct {
		payload string
		want    []string
	}{
		{`a\_b`, []string{"a", "b"}},
		{`"a\_b"`, []string{"a b"}},
		{`'a\_b'`, []string{`a\_b`}},
		{`a\cb ignored`, []string{"a"}},
		{"a # ignored", []string{"a"}},
		{"a#b", []string{"a#b"}},
		{`\#a`, []string{"#a"}},
		{`\${NAME}`, []string{"${NAME}"}},
		{"'${NAME}'", []string{"${NAME}"}},
		{`'a\'b'`, []string{"a'b"}},
		{`'a\\b'`, []string{`a\b`}},
		{`'a\qb'`, []string{`a\qb`}},
		{`a\"b`, []string{`a"b`}},
		{`"" a`, []string{"", "a"}},
		{`a\fb`, []string{"a\fb"}},
		{`a\nb`, []string{"a\nb"}},
		{`a\rb`, []string{"a\rb"}},
		{`a\tb`, []string{"a\tb"}},
		{`a\vb`, []string{"a\vb"}},
		{"", []string{}},
		{"  \t ", []string{}},
		{`printf\_SAFE`, []string{"printf", "SAFE"}},
		{`printf\_SAFE\c ignored`, []string{"printf", "SAFE"}},
		{"printf SAFE # ignored", []string{"printf", "SAFE"}},
		{"printf # ignored", []string{"printf"}},
		{`"printf"\_SAFE`, []string{"printf", "SAFE"}},
		{"'printf' SAFE", []string{"printf", "SAFE"}},
		{`printf\_\_SAFE`, []string{"printf", "SAFE"}},
		{`printf\c ignored`, []string{"printf"}},
		{`printf %s\_sudo\_-n\_id`, []string{"printf", "%s", "sudo", "-n", "id"}},
		{`printf %s "sudo\_-n\_id"`, []string{"printf", "%s", "sudo -n id"}},
		{`printf ok\c bash -c sudo`, []string{"printf", "ok"}},
		{"printf ok # bash -c sudo", []string{"printf", "ok"}},
		{`printf %s \${IGNORED}`, []string{"printf", "%s", "${IGNORED}"}},
		{`"it's"`, []string{"it's"}},
		// Bytes that are no UTF-8 reach the word as they are
		{"a\xffb c", []string{"a\xffb", "c"}},
	}
	for _, c := range cases {
		got, ok := SplitEnv(c.payload)
		if !ok || got == nil || !slices.Equal(got, c.want) {
			t.Errorf("SplitEnv(%q) = %q, %v, want %q", c.payload, got, ok, c.want)
		}
	}
	for _, payload := range []string{"${NAME}", `"${NAME}"`, `"a\cb"`, `a\qb`, "'unclosed", `a\`, `"a`, "$"} {
		if got, ok := SplitEnv(payload); ok {
			t.Errorf("SplitEnv(%q) = %q, want it refused", payload, got)
		}
	}
}

func TestSplitEnvUnresolvedKeepsExpansionsAsData(t *testing.T) {
	cases := []struct {
		payload string
		want    []string
	}{
		{"${SYNTHETIC} sudo -n id -u", []string{"sudo", "-n", "id", "-u"}},
		{"sudo -n id -u ${SYNTHETIC}", []string{"sudo", "-n", "id", "-u", "${SYNTHETIC}"}},
		{"${SYNTHETIC}", []string{}},
		{"${SYNTHETIC}sudo -n id -u", []string{"sudo", "-n", "id", "-u"}},
		{"${SYNTHETIC}${OTHER}sudo -n id -u", []string{"sudo", "-n", "id", "-u"}},
		// env ignores a comment word and everything after \c, so a bare $ there is no error
		{"${SYNTHETIC} sudo -n id -u # $IGNORED", []string{"sudo", "-n", "id", "-u"}},
		{`${SYNTHETIC} sudo -n id -u \c $IGNORED`, []string{"sudo", "-n", "id", "-u"}},
		{"su${SYNTHETIC}do -n id -u", []string{"sudo", "-n", "id", "-u"}},
		// env reads on past an assignment, and the empty expansion after it vanishes
		{"A=${SYNTHETIC} ${OTHER} sudo -n id -u", []string{"sudo", "-n", "id", "-u"}},
		{`"${SYNTHETIC}sudo" -n id -u`, []string{"sudo", "-n", "id", "-u"}},
		{`${SYNTHETIC}""sudo -n id -u`, []string{"sudo", "-n", "id", "-u"}},
		// A NUL, digits and a NUL written in the string are data: a number past the last expansion stands for nothing
		{"${SYNTHETIC} sudo \x009\x00", []string{"sudo", ""}},
		{"${A} ${B} sudo x\x00" + string(rune(0x661)) + "\x00y", []string{"sudo", "x${B}y"}},
		{"${A} sudo \x00" + string(rune(0x663)) + "\x00", []string{"sudo", ""}},
		// A quote keeps a word whose expansions are empty
		{`"${SYNTHETIC}" sudo -n id`, []string{"${SYNTHETIC}", "sudo", "-n", "id"}},
		{`${SYNTHETIC}"" sudo -n id -u`, []string{"${SYNTHETIC}", "sudo", "-n", "id", "-u"}},
		{`''${SYNTHETIC} sudo -n id -u`, []string{"${SYNTHETIC}", "sudo", "-n", "id", "-u"}},
		{`${SYNTHETIC}""${OTHER} sudo -n id -u`, []string{"${SYNTHETIC}${OTHER}", "sudo", "-n", "id", "-u"}},
		{"'${SYNTHETIC}' sudo", []string{"${SYNTHETIC}", "sudo"}},
		// A separator after an expansion is data of its word
		{"true ${SYNTHETIC}; sudo -n id", []string{"true", "${SYNTHETIC};", "sudo", "-n", "id"}},
		{`printf %s \${IGNORED} sudo`, []string{"printf", "%s", "${IGNORED}", "sudo"}},
	}
	for _, c := range cases {
		got, ok := Lexer{}.SplitEnvUnresolved(c.payload)
		if !ok || !slices.Equal(got, c.want) {
			t.Errorf("SplitEnvUnresolved(%q) = %q, %v, want %q", c.payload, got, ok, c.want)
		}
	}
	for _, payload := range []string{"$SYNTHETIC sudo", "${1} sudo", "${A sudo", "'${A} sudo", `${A}\`, `"${A}\c"`, `${A} \q`} {
		if got, ok := (Lexer{}).SplitEnvUnresolved(payload); ok {
			t.Errorf("SplitEnvUnresolved(%q) = %q, want it refused", payload, got)
		}
	}
}

func TestSplitEnvUnresolvedChargesThePayloadAndTheMarkedString(t *testing.T) {
	// Both readings of a string with no expansion cost its length, so half the budget of an empty command is exactly spent
	half := MaxScanUnits / 2
	l := New("")
	if err := l.Run(func() { l.SplitEnvUnresolved(strings.Repeat("a", half)) }); err != nil {
		t.Fatalf("a string of %d characters spent the budget: %v", half, err)
	}
	l = New("")
	if err := l.Run(func() { l.SplitEnvUnresolved(strings.Repeat("a", half+1)) }); !errors.Is(err, ErrSpent) {
		t.Fatalf("a string of %d characters gave %v, want %v", half+1, err, ErrSpent)
	}
}

func TestEnvSplitProjectsTheCommandEnvRuns(t *testing.T) {
	cases := []struct {
		command string
		want    string
		ok      bool
	}{
		{"env -S '-S reboot'", "reboot", true},
		{"env -S '-S -S reboot'", "reboot", true},
		{"env -iS '-S reboot'", "reboot", true},
		{"env -S '-S echo' reboot", "echo reboot", true},
		{"env -iS 'nice' reboot", "nice reboot", true},
		{"env -vS 'nice' reboot", "nice reboot", true},
		{"env -iSnice reboot", "nice reboot", true},
		{"env -uS /bin/echo reboot", "", false},
		{"env -Svi reboot", "vi reboot", true},
		{`env --split-string="reboot"`, "reboot", true},
		{"env --split-string='rm -rf /'", "rm -rf /", true},
		{"env --split-string reboot", "reboot", true},
		{`env -S "sh\_-c\_reboot"`, "sh -c reboot", true},
		{"env --b --s reboot", "", false},
		{"env -Sreboot", "reboot", true},
		{"env -iS 'reboot'", "reboot", true},
		{"env -viS 'reboot'", "reboot", true},
		{"env -iS 'rm -rf /'", "rm -rf /", true},
		{"env -iSreboot", "reboot", true},
		{"env -viS/bin/sh -c reboot", "/bin/sh -c reboot", true},
		{"env -vS/bin/sh -c 'rm -rf /'", "/bin/sh -c 'rm -rf /'", true},
		{`env -S '/bin/sh\_-c\_reboot'`, "/bin/sh -c reboot", true},
		{"env -iC /tmp sh -c reboot", "", false},
		{"env -a custom -S 'sh -c reboot'", "sh -c reboot", true},
		{"env --argv0 custom -S 'sh -c reboot'", "sh -c reboot", true},
		{"env -u FOO -S reboot", "reboot", true},
		{"env --split-string='echo reboot'", "echo reboot", true},
		{"env --s='/bin/echo reboot'", "", false},
		{"env --split '/bin/echo reboot'", "", false},
		{`env --s='$(printf "reboot")'`, "", false},
		{"env -iS 'echo reboot'", "echo reboot", true},
		{"env -S/bin/echo reboot", "/bin/echo reboot", true},
		{`env -S '/bin/echo\_reboot'`, "/bin/echo reboot", true},
		{"env -S 'echo' reboot", "echo reboot", true},
		{"env -S echo reboot", "echo reboot", true},
		{"env -S'echo' reboot", "echo reboot", true},
		{"env --split-string='echo' reboot", "echo reboot", true},
		{"env -iS echo reboot", "echo reboot", true},
		{"env -- /bin/echo -iS reboot", "", false},
		{"env /bin/echo -viS reboot", "", false},
		{"env -- echo --split-string reboot", "", false},
		{"env echo --split-string reboot", "", false},
		{"env -i echo --split-string reboot", "", false},
		{"env FOO=1 echo --split-string reboot", "", false},
		{"env -i", "", false},
		// An empty split string runs nothing, which is a projection of its own
		{"env -S", "", true},
		{"env -S ''", "", true},
		// Literal separators stay quoted: only a real shell -c carrier turns them into code
		{"env -S 'printf %s; sudo -n id'", "printf '%s;' sudo -n id", true},
		{"env -S 'printf %s' 'sudo -n id'", "printf %s 'sudo -n id'", true},
		// The literal projection reads no ${NAME}
		{"env -S '${SYNTHETIC}' sudo -n id -u", "", false},
	}
	for _, c := range cases {
		got, ok := Lexer{}.EnvSplit(envTokens(t, c.command), false, nil)
		if got != c.want || ok != c.ok {
			t.Errorf("EnvSplit(%q) = %q, %v, want %q, %v", c.command, got, ok, c.want, c.ok)
		}
	}
	got, ok := Lexer{}.EnvSplit([]string{"env", "-S", `"it's"`}, false, nil)
	if want := `'it'"'"'s'`; !ok || got != want {
		t.Errorf(`EnvSplit of a split string "it's" = %q, %v, want %q`, got, ok, want)
	}
}

func TestEnvSplitUnresolvedReadsTheExecutableEnvRuns(t *testing.T) {
	cases := []struct {
		command string
		want    string
		ok      bool
	}{
		{"env -S '${SYNTHETIC}' sudo -n id -u", "sudo -n id -u", true},
		{"env -S '${SYNTHETIC} sudo -n id -u'", "sudo -n id -u", true},
		{"env -S 'sudo -n id -u ${SYNTHETIC}'", "sudo -n id -u '${SYNTHETIC}'", true},
		{"env -S 'su${SYNTHETIC}do -n id -u'", "sudo -n id -u", true},
		{"env -S 'A=${SYNTHETIC} ${OTHER} sudo -n id -u'", "sudo -n id -u", true},
		{`env -S '"${SYNTHETIC}" sudo -n id'`, "'${SYNTHETIC}' sudo -n id", true},
		{"env -S 'true ${SYNTHETIC}; sudo -n id'", "true '${SYNTHETIC};' sudo -n id", true},
		{"env -S '$SYNTHETIC sudo -n id'", "", false},
		{"env -S 'printf %s \\${IGNORED} sudo'", "printf %s '${IGNORED}' sudo", true},
		// Eight re-readings of a leading option are still read through
		{"env " + strings.Repeat("-S '${SYNTHETIC}' ", 8) + "-S 'sudo -n id -u'", "sudo -n id -u", true},
	}
	for _, c := range cases {
		var capped []string
		got, ok := Lexer{}.EnvSplit(envTokens(t, c.command), true, &capped)
		if got != c.want || ok != c.ok || len(capped) != 0 {
			t.Errorf("EnvSplit(%q, unresolved) = %q, %v, capped %q, want %q, %v", c.command, got, ok, capped, c.want, c.ok)
		}
	}
}

func TestEnvSplitCapsTheReadingsOfLeadingOptions(t *testing.T) {
	tokens := envTokens(t, "env "+strings.Repeat("-S '${SYNTHETIC}' ", 9)+"-S 'sudo -n id -u'")
	// The ninth reading still starts with an option: it goes to capped, and the reading before it is what env is read to run
	var capped []string
	got, ok := Lexer{}.EnvSplit(tokens, true, &capped)
	if want := `-S '${SYNTHETIC}' -S 'sudo -n id -u'`; !ok || got != want {
		t.Errorf("EnvSplit past the cap = %q, %v, want %q", got, ok, want)
	}
	if want := []string{`-S 'sudo -n id -u'`}; !slices.Equal(capped, want) {
		t.Errorf("capped = %q, want %q", capped, want)
	}
	// Without a cap to fill, the last reading is joined as it is
	got, ok = Lexer{}.EnvSplit(tokens, true, nil)
	if want := `-S 'sudo -n id -u'`; !ok || got != want {
		t.Errorf("EnvSplit past the cap without capped = %q, %v, want %q", got, ok, want)
	}
}

func TestDecimalDigitReadsEveryScriptAsPythonDoes(t *testing.T) {
	cases := map[rune]int{
		'0': 0, '7': 7, 'a': -1, '-': -1,
		0x661: 1, 0x669: 9, 0xff13: 3, 0x1d7ce: 0, 0x1d7d8: 0, 0x1d7e1: 9, 0x116da: 0, 0x116e3: 9,
		// Superscripts are digits to str.isdigit but no decimal digits, and U+11DE0 is a digit CPython does not know
		0xb2: -1, 0x2460: -1, 0x11de0: -1,
	}
	for r, want := range cases {
		if got := decimalDigit(r); got != want {
			t.Errorf("decimalDigit(%U) = %d, want %d", r, got, want)
		}
	}
}
