package lang

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// bundledForms builds the bundled language id from its formatting catalog, the lang.yaml the server bundles and LanguageService.Catalog
// serves.
func bundledForms(t *testing.T, id string) *Language {
	t.Helper()
	known, ok := Describe(id)
	if !ok {
		t.Fatalf("unknown language: %s", id)
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "languages", "locales", id, "lang.yaml"))
	if err != nil {
		t.Fatalf("failed to read the lang catalog of %s: %v", id, err)
	}
	catalog, err := Parse(data)
	if err != nil {
		t.Fatalf("invalid lang catalog for %s: %v", id, err)
	}
	return New(known, catalog)
}

// TestEachLanguageSaysDatesSizesListsAndPlurals verifies the day and month, month and year, size, list and the few, many and dual
// plural forms against the bundled catalogs, and that every bundled language says a date in its own words.
func TestEachLanguageSaysDatesSizesListsAndPlurals(t *testing.T) {
	may, march := time.Date(2026, time.May, 2, 9, 30, 0, 0, time.UTC), time.Date(2026, time.March, 14, 0, 0, 0, 0, time.UTC)
	hours := func(n int) func(*Language) string {
		return func(l *Language) string { return l.N(n, "%s hour", "%s hours", l.Number(n)) }
	}
	exact := map[string][]struct {
		what string
		say  func(*Language) string
		want string
	}{
		"de": {
			{"day and month", func(l *Language) string { return l.DayMonth(may) }, "2. Mai"},
			{"month and year", func(l *Language) string { return l.MonthYear(march) }, "Mär 2026"},
			{"byte size", func(l *Language) string { return l.Size(1536) }, "1,5 KB"},
			{"list", func(l *Language) string { return l.List("a", "b", "c") }, "a, b und c"},
		},
		"ru": {
			{"day and month", func(l *Language) string { return l.DayMonth(may) }, "2 мая"},
			{"month and year", func(l *Language) string { return l.MonthYear(may) }, "май 2026 г."},
			{"few plural", hours(2), "2 часа"},
			{"many plural", hours(5), "5 часов"},
		},
		"ar": {
			{"dual plural", hours(2), "ساعتان"},
		},
		"ga": {
			{"few plural", hours(3), "3 huaire an chloig"},
			{"many plural", hours(7), "7 n-uaire an chloig"},
		},
		"hu": {
			{"day and month", func(l *Language) string { return l.DayMonth(may) }, "máj. 2."},
			{"month and year", func(l *Language) string { return l.MonthYear(may) }, "2026. máj."},
		},
		"ja": {
			{"day and month", func(l *Language) string { return l.DayMonth(may) }, "5月2日"},
			{"month and year", func(l *Language) string { return l.MonthYear(may) }, "2026年5月"},
		},
	}
	for _, known := range Bundled() {
		if known.ID == "en" {
			continue
		}
		l := bundledForms(t, known.ID)
		if said := l.Date(may); said == "" || said == English().Date(may) {
			t.Errorf("language %s says the date %q as %q", known.ID, English().Date(may), said)
		}
		for _, said := range exact[known.ID] {
			if got := said.say(l); got != said.want {
				t.Errorf("language %s formatted %s as %q, want %q", known.ID, said.what, got, said.want)
			}
		}
	}
	if English().DayMonth(may) != "2 May" || English().MonthYear(march) != "Mar 2026" {
		t.Errorf("English day and month %q and month and year %q", English().DayMonth(may), English().MonthYear(march))
	}
}

// TestRightToLeftFollowsTheScript verifies a language written in a right-to-left script says so, whether bundled or described by its
// tag, and a left-to-right one does not.
func TestRightToLeftFollowsTheScript(t *testing.T) {
	for id, want := range map[string]bool{"ar": true, "he": true, "fa": true, "de": false, "ja": false, "en": false} {
		known, ok := Describe(id)
		if !ok {
			t.Fatalf("unknown language: %s", id)
		}
		if got := New(known).RightToLeft(); got != want {
			t.Errorf("%s RightToLeft = %v, want %v", id, got, want)
		}
	}
	if English().RightToLeft() {
		t.Error("English reads right to left")
	}
}

// TestCasingFollowsTheLanguage verifies Upper and Capital use the casing rules of the language, such as the dotted capital I of
// Turkish, and leave text with no first letter as it is.
func TestCasingFollowsTheLanguage(t *testing.T) {
	turkish := bundledForms(t, "tr")
	for _, c := range []struct {
		l          *Language
		text, want string
		capital    bool
	}{
		{English(), "istanbul", "ISTANBUL", false},
		{turkish, "istanbul", "İSTANBUL", false},
		{English(), "istanbul is big", "Istanbul is big", true},
		{turkish, "istanbul büyük", "İstanbul büyük", true},
		{turkish, "", "", true},
		{English(), "", "", false},
	} {
		got := c.l.Upper(c.text)
		if c.capital {
			got = c.l.Capital(c.text)
		}
		if got != c.want {
			t.Errorf("%s casing of %q = %q, want %q", c.l.ID(), c.text, got, c.want)
		}
	}
}

// TestTypedArgumentsAreSaidInTheLanguageOfTheText verifies every kind of Arg in English and German, and that a Text that carries them
// is said the same after a JSON round trip.
func TestTypedArgumentsAreSaidInTheLanguageOfTheText(t *testing.T) {
	may := time.Date(2026, time.May, 2, 9, 30, 0, 0, time.UTC)
	for _, c := range []struct {
		arg  Arg
		want string
	}{
		{Number(1234.5), "1,234.5"},
		{Span(90 * time.Minute), "90 minutes"},
		{Ago(3*time.Minute + 20*time.Second), "3 minutes ago"},
		{Size(1536), "1.5 KB"},
		{Size(2048), "2 KB"},
		{Size(512), "512 bytes"},
		{When(may), "May 2, 2026, 9:30 AM"},
		{Date(may), "May 2, 2026"},
		{Clock(may), "9:30 AM"},
		{Day(may), "Saturday"},
		{List("a", "b", "c"), "a, b and c"},
		{Either("a", "b"), "a or b"},
		{ListMore(2, "a", "b", "c"), "a and 2 more"},
		{OnOff(true), "On"},
		{Ordinal(2), "2nd"},
		{Ordinal(11), "11th"},
		{Copy("", "Nothing matches."), "Nothing matches."},
	} {
		if got := c.arg.String(); got != c.want {
			t.Errorf("%+v in English = %q, want %q", c.arg, got, c.want)
		}
	}
	german := bundledForms(t, "de")
	if got, want := german.T("%s, %s, %s, %s, %s", Date(may), Clock(may), Day(may), OnOff(true), Ordinal(2)),
		"2. Mai 2026, 09:30, Samstag, An, 2."; got != want {
		t.Errorf("German arguments = %q, want %q", got, want)
	}
	said := T("%s left, %s, %s", Size(1536), N(2, "%s file", "%s files", Number(2)), Date(may))
	data, err := json.Marshal(said)
	if err != nil {
		t.Fatal(err)
	}
	var back Text
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	for _, l := range []*Language{English(), german} {
		if got, want := l.Say(back), l.Say(said); got != want || got == "" {
			t.Errorf("%s says the kept text as %q, want %q", l.ID(), got, want)
		}
	}
	if got, want := german.Say(back), "1,5 KB left, 2 files, 2. Mai 2026"; got != want {
		t.Errorf("German says the kept text as %q, want %q", got, want)
	}
}
