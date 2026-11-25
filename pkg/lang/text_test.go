package lang

import (
	"fmt"
	"slices"
	"testing"

	"golang.org/x/text/feature/plural"
)

// A key reads back as the text it was made of, whatever lines its English holds: only the plural mark makes a plural and only the marks of
// a context at its end make a context, and a catalog of such keys says each text in its language
func TestAKeyReadsBackAsItWasMade(t *testing.T) {
	cases := []struct {
		name                  string
		english, one, context string
		plural                bool
		key                   string
	}{
		{name: "a text of two lines", english: "First line.\nSecond line.", key: "First line.\nSecond line."},
		{name: "a plural", english: "%d files", one: "%d file", plural: true, key: "%d file ⟨plural⟩ %d files"},
		{name: "a plural whose forms hold line breaks", english: "Removed %d files.\nThey are in the trash.",
			one: "Removed %d file.\nIt is in the trash.", plural: true,
			key: "Removed %d file.\nIt is in the trash. ⟨plural⟩ Removed %d files.\nThey are in the trash."},
		{name: "a text with a context and a line break", english: "Off\nfor now", context: "state", key: "Off\nfor now ⟨state⟩"},
		{name: "a text with the word of the mark as its context", english: "Off", context: "plural", key: "Off ⟨plural⟩"},
	}
	for _, c := range cases {
		key := Key(c.english, c.one, c.context, c.plural, false)
		if key != c.key {
			t.Errorf("%s: the key is %q, want %q", c.name, key, c.key)
		}
		english, one, context, plural := Parts(key)
		if english != c.english || one != c.one || context != c.context || plural != c.plural {
			t.Errorf("%s: %q reads back as %q, %q, %q, plural %v", c.name, key, english, one, context, plural)
		}
		if Marked(c.english) || Marked(c.one) || Marked(c.context) {
			t.Errorf("%s: its English holds a mark of a key", c.name)
		}
	}
	if !Marked("a ⟨b⟩") || !Marked("⟩") || Marked("a\nb") {
		t.Error("Marked does not tell the characters the marks are made of")
	}

	catalog, err := Parse([]byte(`"First line.\nSecond line.": "Erste Zeile.\nZweite Zeile."
"%d file ⟨plural⟩ %d files":
  one: "%d Datei"
  other: "%d Dateien"
"Removed %d file.\nIt is in the trash. ⟨plural⟩ Removed %d files.\nThey are in the trash.":
  one: "%d Datei entfernt.\nSie ist im Papierkorb."
  other: "%d Dateien entfernt.\nSie sind im Papierkorb."
"Off\nfor now ⟨state⟩": "Aus\nvorerst"
`))
	if err != nil {
		t.Fatal(err)
	}
	german := New(Known{ID: "de", Endonym: "Deutsch", English: "German"}, catalog)
	for _, said := range []struct{ got, want string }{
		{german.T("First line.\nSecond line."), "Erste Zeile.\nZweite Zeile."},
		{german.N(1, "%d file", "%d files", 1), "1 Datei"},
		{german.N(3, "%d file", "%d files", 3), "3 Dateien"},
		{german.N(1, "Removed %d file.\nIt is in the trash.", "Removed %d files.\nThey are in the trash.", 1),
			"1 Datei entfernt.\nSie ist im Papierkorb."},
		{german.N(2, "Removed %d file.\nIt is in the trash.", "Removed %d files.\nThey are in the trash.", 2),
			"2 Dateien entfernt.\nSie sind im Papierkorb."},
		{german.As("state", "Off\nfor now"), "Aus\nvorerst"},
		{English.N(1, "%d file", "%d files", 1), "1 file"},
		{English.T("First line.\nSecond line."), "First line.\nSecond line."},
	} {
		if said.got != said.want {
			t.Errorf("said %q, want %q", said.got, said.want)
		}
	}
}

// A percent sign starts a placeholder only where fmt reads a verb of an argument after it with no space among its flags, read as fmt's own
// doPrintf reads a format: flags first, an argument in brackets, a width, a precision, one rune. Every other percent sign is a percent
// sign, so a percentage is written as each language writes it and said as written
func TestAPercentSignIsAPlaceholderOnlyWhereFmtFormatsAnArgument(t *testing.T) {
	for _, c := range []struct {
		format string
		want   []Verb
		takes  int
	}{
		{"%d files in %s", []Verb{{1, "d"}, {2, "s"}}, 2},
		{"%-5d", []Verb{{1, "-5d"}}, 1},
		{"%5-d", nil, 0},
		{"%+08.3f", []Verb{{1, "0+8.3f"}}, 1},
		{"%.f and %.0f", []Verb{{1, ".0f"}, {2, ".0f"}}, 2},
		{"%[2]*[1]d", []Verb{{1, "*[2]d"}}, 2},
		{"%*d", []Verb{{2, "*[1]d"}}, 2},
		{"%.*f of %s", []Verb{{2, ".*[1]f"}, {3, "s"}}, 3},
		{"%[2]s then %s then %[1]q", []Verb{{2, "s"}, {3, "s"}, {1, "q"}}, 3},
		{"%.", nil, 0},
		{"%»", nil, 0},
		{"%", nil, 0},
		{"100%", nil, 0},
		{"%%", nil, 0},
		{"%d%% done", []Verb{{1, "d"}}, 1},
		{"70% of the memory", nil, 0},
		{"80%: below it", nil, 0},
		{"% i", nil, 0},
		{"% d", nil, 0},
		{"%[0]d", nil, 0},
		{"%[x]d", nil, 0},
		{"%[2]5d", nil, 0},
		{"%[", nil, 0},
		{"Below %s% of the limit", []Verb{{1, "s"}}, 1},
		{"failed: %w", []Verb{{1, "w"}}, 1},
	} {
		if got := Verbs(c.format); !slices.Equal(got, c.want) {
			t.Errorf("%q holds the placeholders %v, want %v", c.format, got, c.want)
		}
		if got := Takes(c.format); got != c.takes {
			t.Errorf("%q takes %d arguments, want %d", c.format, got, c.takes)
		}
	}
	// What fmt itself writes for each format with the arguments it takes, a percent sign that starts no placeholder as it is written
	for _, c := range []struct {
		format string
		args   []any
		want   string
	}{
		{"%d%% done", []any{40}, "40% done"},
		{"Caches go at 70% of the memory. At 88% icebath ends itself.", nil, "Caches go at 70% of the memory. At 88% icebath ends itself."},
		{"Such as 80%: below it the work waits.", nil, "Such as 80%: below it the work waits."},
		{"%d of them, 100%", []any{3}, "3 of them, 100%"},
		{"%-5d|%5-d|", []any{7}, "7    |%5-d|"},
		{"%[2]*[1]d|", []any{7, 4}, "   7|"},
		{"%s: %w", []any{"read", fmt.Errorf("gone")}, "read: gone"},
		{"%d files", []any{3, "left over"}, "3 files"},
		{"no placeholder", []any{"left over"}, "no placeholder"},
	} {
		if got := T(c.format, c.args...).String(); got != c.want {
			t.Errorf("%q says %q, want %q", c.format, got, c.want)
		}
	}

	catalog, err := Parse([]byte(`"Caches go and a dump is written at 70% of the memory icebath may use. At 88% icebath writes a dump and ends itself cleanly.": "Bei 70 % des Speichers, den icebath nutzen darf, werden die Caches geleert und ein Abbild geschrieben. Bei 88 % schreibt icebath ein Abbild und beendet sich sauber."
"The agent is warned when 80% of the time has passed.": "Der Agent wird gewarnt, wenn 80 % der Zeit vergangen sind."
"Such as 80%: below it the work waits for the wall, above it the work runs.": "Etwa 80 %: darunter wartet die Arbeit auf die Wand, darüber läuft sie."
"Below %s% of the limit": "Unter %s % des Limits"
"%d%% done": "%d %% erledigt"
"%s took %d of %d": "%[3]d, davon %[2]d: %[1]s"
`))
	if err != nil {
		t.Fatal(err)
	}
	for key, entry := range catalog {
		if !Agree(key, entry.Text, plural.Other, false) {
			t.Errorf("the German words of %q are said to take other placeholders: %q", key, entry.Text)
		}
	}
	for _, c := range []struct {
		english, translation string
		form                 plural.Form
		plural, want         bool
	}{
		{"%d files", "%d Dateien", plural.Other, true, true},
		{"%d files", "eine Datei", plural.One, true, true},
		{"%d files", "Dateien", plural.Other, true, false},
		{"%d files", "%s Dateien", plural.Other, true, false},
		{"70% of %s", "70 % von %s", plural.Other, false, true},
		{"70% of %s", "70 %d von %s", plural.Other, false, false},
		{"%5d rows", "%05d Zeilen", plural.Other, false, false},
		{"%*d rows", "%[1]*[2]d Zeilen", plural.Other, false, true},
		{"%.f", "%.0f", plural.Other, false, true},
	} {
		if got := Agree(c.english, c.translation, c.form, c.plural); got != c.want {
			t.Errorf("%q agrees with %q: %v, want %v", c.translation, c.english, got, c.want)
		}
	}
	german := New(Known{ID: "de", Endonym: "Deutsch", English: "German"}, catalog)
	for _, said := range []struct{ got, want string }{
		{german.Copy("", "The agent is warned when 80% of the time has passed."), "Der Agent wird gewarnt, wenn 80 % der Zeit vergangen sind."},
		{german.Copy("", "Such as 80%: below it the work waits for the wall, above it the work runs."),
			"Etwa 80 %: darunter wartet die Arbeit auf die Wand, darüber läuft sie."},
		{german.Copy("", "Below 70% of the limit"), "Unter 70 % des Limits"},
		{german.Copy("", "Below a third% of the limit"), "Unter a third % des Limits"},
		{german.Copy("", "Nothing holds 90% of this"), "Nothing holds 90% of this"},
		{german.T("%d%% done", 40), "40 % erledigt"},
		{german.T("%s took %d of %d", "The run", 3, 9), "9, davon 3: The run"},
		{german.T("The agent is warned when 80% of the time has passed."), "Der Agent wird gewarnt, wenn 80 % der Zeit vergangen sind."},
	} {
		if said.got != said.want {
			t.Errorf("said %q, want %q", said.got, said.want)
		}
	}
}
