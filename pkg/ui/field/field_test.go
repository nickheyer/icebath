package field

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// hostile is text a clipboard or a store could hand a field: a color and a window title escape sequence, a carriage return, a
// bidirectional override and isolate, a hidden Unicode TAG character and a bell
const hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\u202e\u2066\U000E0041 now\x07"

// A field holds only what it shows, however the text reaches it: opened on it, set, typed in one message or pasted. An escape sequence
// goes whole, a carriage return is a line break, which a field of one line folds into a space, and no control character, bidirectional
// control or TAG character stays
func TestFieldHoldsOnlyWhatItShows(t *testing.T) {
	for _, c := range []struct {
		name      string
		multiline bool
		want      string
	}{
		{"a field of one line", false, "Plan the release now"},
		{"a field of several lines", true, "Plan the\nrelease now"},
	} {
		set := New("")
		set.Multiline = c.multiline
		set.SetValue(hostile)
		typed := New("")
		typed.Multiline = c.multiline
		if !typed.Insert(hostile) {
			t.Errorf("%s took nothing of the typed text", c.name)
		}
		pasted := New("")
		pasted.Multiline = c.multiline
		if !pasted.Take(tea.PasteMsg{Content: hostile}) {
			t.Errorf("%s took nothing of the pasted text", c.name)
		}
		for how, f := range map[string]*Field{"set": set, "typed": typed, "pasted": pasted} {
			if got := f.Value(); got != c.want {
				t.Errorf("%s holds %q for the %s text, want %q", c.name, got, how, c.want)
			}
			if f.Cursor() != len([]rune(c.want)) {
				t.Errorf("%s has its caret at %d after the %s text, want it at the end of %q", c.name, f.Cursor(), how, c.want)
			}
		}
	}
	if got := New(hostile).Value(); got != "Plan the release now" {
		t.Errorf("a field opened on the text holds %q", got)
	}
}

// What a person can read stays: a tab is four spaces, a line break made of a carriage return and a line feed is one break, an emoji
// joined by zero width joiners and a flag written in TAG characters stay whole, and text of only hidden characters inserts nothing
func TestFieldKeepsWhatAPersonReads(t *testing.T) {
	family := "\U0001F468\u200d\U0001F469\u200d\U0001F467"
	flag := "\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F"
	f := New("")
	f.Multiline = true
	f.SetValue("a\tb\r\nc " + family + " " + flag + " \u05e9\u05dc\u05d5\u05dd")
	if got, want := f.Value(), "a    b\nc "+family+" "+flag+" \u05e9\u05dc\u05d5\u05dd"; got != want {
		t.Errorf("the field holds %q, want %q", got, want)
	}
	hidden := New("kept")
	if hidden.Insert("\x1b[0m\u202e\U000E0041\x07") {
		t.Error("text of only hidden characters counted as typed")
	}
	if got := hidden.Value(); got != "kept" {
		t.Errorf("text of only hidden characters changed the field to %q", got)
	}
}
