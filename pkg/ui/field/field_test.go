package field

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// hostile contains ANSI escapes, CR, bidi overrides, Unicode TAG characters, and a bell.
const hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\u202e\u2066\U000E0041 now\x07"

// Verify Field strips escapes, control chars, bidi overrides, and TAGs across New, SetValue, Insert, and PasteMsg.
func TestFieldHoldsOnlyWhatItShows(t *testing.T) {
	for _, c := range []struct {
		name      string
		multiline bool
		want      string
	}{
		{"single-line field", false, "Plan the release now"},
		{"multiline field", true, "Plan the\nrelease now"},
	} {
		set := New("")
		set.Multiline = c.multiline
		set.SetValue(hostile)
		typed := New("")
		typed.Multiline = c.multiline
		if !typed.Insert(hostile) {
			t.Errorf("%s: Insert returned false", c.name)
		}
		pasted := New("")
		pasted.Multiline = c.multiline
		if !pasted.Take(tea.PasteMsg{Content: hostile}) {
			t.Errorf("%s: Take(PasteMsg) returned false", c.name)
		}
		for how, f := range map[string]*Field{"set": set, "typed": typed, "pasted": pasted} {
			if got := f.Value(); got != c.want {
				t.Errorf("%s (%s): value = %q, want %q", c.name, how, got, c.want)
			}
			if f.Cursor() != len([]rune(c.want)) {
				t.Errorf("%s (%s): cursor = %d, want %d", c.name, how, f.Cursor(), len([]rune(c.want)))
			}
		}
	}
	if got := New(hostile).Value(); got != "Plan the release now" {
		t.Errorf("New(hostile) = %q, want %q", got, "Plan the release now")
	}
}

// Verify tabs expand to spaces, CRLF normalizes, valid emoji ZWJ/flag TAG sequences stay, and hidden-only input is ignored.
func TestFieldKeepsWhatAPersonReads(t *testing.T) {
	family := "\U0001F468\u200d\U0001F469\u200d\U0001F467"
	flag := "\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F"
	f := New("")
	f.Multiline = true
	f.SetValue("a\tb\r\nc " + family + " " + flag + " \u05e9\u05dc\u05d5\u05dd")
	if got, want := f.Value(), "a    b\nc "+family+" "+flag+" \u05e9\u05dc\u05d5\u05dd"; got != want {
		t.Errorf("value = %q, want %q", got, want)
	}
	hidden := New("kept")
	if hidden.Insert("\x1b[0m\u202e\U000E0041\x07") {
		t.Error("hidden-only input returned true from Insert")
	}
	if got := hidden.Value(); got != "kept" {
		t.Errorf("hidden-only input mutated value to %q", got)
	}
}
