package app

import (
	"slices"
	"testing"
)

// TestTextRowsAreSafeToDraw checks the rows every tool view and the kept full output draw. Escape sequences go, each line keeps the
// text after its last carriage return, and the control characters that ansi.Strip keeps go too: the bell, a backspace, DEL and C1
// controls. A byte that is not UTF-8 becomes U+FFFD, tabs become spaces, trailing spaces go, and rows that are blank at both ends are
// dropped. Bidi embedding, override and isolate controls and hidden TAG characters go, and a flag written as an emoji tag sequence stays.
func TestTextRowsAreSafeToDraw(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"\x07\n\x08\n", nil},
		{"\nplain\n\nrows\n\n", []string{"plain", "", "rows"}},
		{"bell\x07 and back\x08space", []string{"bell and backspace"}},
		{"\x1b]0;pwned\x07\x1b[2Jtitle", []string{"title"}},
		{"10%\r50%\r100% done\r\n", []string{"100% done"}},
		{"c1\u009b31m red\u0085 next", []string{"c1 red next"}},
		{"\x7fdel", []string{"del"}},
		{"bad \xff byte", []string{"bad � byte"}},
		{"a\tb", []string{"a   b"}},
		{"trailing  \x07", []string{"trailing"}},
		{"evil\u202egnp.exe \u2066isolated\u2069", []string{"evilgnp.exe isolated"}},
		{"hidden\U000E0041\U000E0042 tags", []string{"hidden tags"}},
		{"Plan\x1b[31m\x1b]0;x\x07 the\rrelease\u202e\U000E0041", []string{"release"}},
		{"flag \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F", []string{"flag \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F"}},
	} {
		if got := Text(c.in); !slices.Equal(got, c.want) {
			t.Errorf("%q gives the rows %q, want %q", c.in, got, c.want)
		}
	}
}
